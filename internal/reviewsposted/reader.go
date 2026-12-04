// Package reviewsposted reads the review channel (#reviews) with the bot's own token and records every GitHub PR
// linked there, with when it was first posted: the nag's #reviews gate. It reads, never writes, to Slack.
package reviewsposted

import (
	"errors"
	"fmt"
	"log"
	"regexp"
	"sort"
	"strconv"
	"strings"
	gosync "sync"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/slack"
)

// TimeFormat is first_posted_at's fixed-width UTC form, so text order is time order.
const TimeFormat = "2006-01-02T15:04:05.000000Z"

const (
	pageSize   = 200                     // conversations.history's own recommended maximum
	pagePause  = 1200 * time.Millisecond // Tier 3 allows about 50 calls a minute
	maxRetries = 5                       // 429s in a row on one page before the read gives up until the next run
	maxPages   = 1000                    // a cursor that never ends is an error, not a hang
	// Lookback is how far before the newest message already read each run starts again, so a link added by
	// editing a recent message is still seen. Re-reading is harmless: the earliest post wins.
	Lookback = 24 * time.Hour
	// MaxAge is how old the reader's last success may be before the gate closes.
	MaxAge = 30 * time.Minute
)

// History is the one Slack call the reader makes (*slack.Client.History).
type History interface {
	History(channel, oldest, cursor string, limit int) (slack.HistoryPage, error)
}

// Ref is one GitHub PR: Repo is "owner/repo" in lower case.
type Ref struct {
	Repo   string
	Number int
}

func (r Ref) Key() string { return fmt.Sprintf("%s#%d", r.Repo, r.Number) }

var (
	labelRE = regexp.MustCompile(`<([^<>|]*)\|[^<>]*>`)
	prRE    = regexp.MustCompile(`https?://(?:www\.)?github\.com/([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+)/pull/([0-9]+)`)
)

// ParseLinks finds the GitHub PR links in one message's raw mrkdwn, in orgs only (case-insensitive), each once.
// Slack wraps a link as <url> or <url|label>; only the url counts, so a label can't add a PR of its own. Extra path
// after the number (/files, /changes#top, a trailing slash) is the same PR.
func ParseLinks(text string, orgs []string) []Ref {
	text = labelRE.ReplaceAllString(text, "<$1>")
	allowed := map[string]bool{}
	for _, o := range orgs {
		allowed[strings.ToLower(o)] = true
	}
	var out []Ref
	seen := map[string]bool{}
	for _, m := range prRE.FindAllStringSubmatch(text, -1) {
		owner := strings.ToLower(m[1])
		if !allowed[owner] {
			continue
		}
		n, err := strconv.Atoi(m[3])
		if err != nil || n <= 0 {
			continue
		}
		r := Ref{Repo: owner + "/" + strings.ToLower(strings.TrimSuffix(m[2], ".git")), Number: n}
		if !seen[r.Key()] {
			seen[r.Key()] = true
			out = append(out, r)
		}
	}
	return out
}

// TSTime reads a Slack ts ("1794320242.336789") as a time.
func TSTime(ts string) (time.Time, error) {
	sec, frac, _ := strings.Cut(ts, ".")
	s, err := strconv.ParseInt(sec, 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("slack ts %q: %w", ts, err)
	}
	var us int64
	if frac != "" {
		frac = (frac + "000000")[:6]
		if us, err = strconv.ParseInt(frac, 10, 64); err != nil {
			return time.Time{}, fmt.Errorf("slack ts %q: %w", ts, err)
		}
	}
	return time.Unix(s, us*1000).UTC(), nil
}

// SlackTS is t as a Slack ts, for oldest.
func SlackTS(t time.Time) string { return fmt.Sprintf("%d.%06d", t.Unix(), t.Nanosecond()/1000) }

// Counts is a message the reader keeps: top-level, a thread parent, or a reply broadcast to the channel. Replies
// inside a thread aren't asks for review in the channel (history doesn't return them anyway, but a reply that
// somehow arrives is still skipped).
func Counts(m slack.Message) bool {
	return m.ThreadTS == "" || m.ThreadTS == m.TS || m.Subtype == "thread_broadcast"
}

// Status is what /nag shows about the reader.
type Status struct {
	LastOK     time.Time // last complete read since the service started; zero: none yet
	LastErr    string    // the last failed read's reason (missing_scope, not_in_channel, ratelimited, ...)
	LastErrAt  time.Time
	PRs        int // PRs in reviews_posted
	SinceStart int // of them, first posted at or after the start date
	Messages   int // messages kept by the last complete read
}

// Store is where a Reader records its reads: *db.Store for #reviews (reviews_posted), db.TeamPostedStore for a team
// channel (team_posted, NAG_TEAM_CHANNELS). Every channel is read the same way; only where it lands differs.
type Store interface {
	ReviewsReaderMark() (string, error)
	RecordReviewsPosted(rows []db.ReviewsPosted, mark string, reset bool) error
	ListReviewsPosted() ([]db.ReviewsPosted, error)
}

// Reader reads Channel from Since with Client and records into Store.
type Reader struct {
	Client History // nil: no SLACK_BOT_TOKEN, and every read fails
	Store  Store
	// Name is how messages name the channel ("#team-platform"); "" is #reviews.
	Name    string
	Channel string
	Since   time.Time
	Orgs    []string // GITHUB_ORGS
	Sleep   func(time.Duration)
	Now     func() time.Time
	// PageSize is conversations.history's limit (0: 200, its recommended maximum).
	PageSize int

	mu     gosync.Mutex
	status Status
}

// Status is a copy of the reader's state.
func (r *Reader) Status() Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.status
}

// Fresh reports whether the gate may trust reviews_posted at now: a complete read since the service started, no
// older than MaxAge. Otherwise it says why not.
func (r *Reader) Fresh(now time.Time) (bool, string) {
	st := r.Status()
	why := ""
	if st.LastErr != "" {
		why = fmt.Sprintf("; last error %s at %s", st.LastErr, st.LastErrAt.UTC().Format("15:04 UTC"))
	}
	if st.LastOK.IsZero() {
		return false, "the " + r.name() + " reader hasn't read the channel since the service started" + why
	}
	if age := now.Sub(st.LastOK); age > MaxAge {
		return false, fmt.Sprintf("the %s reader's last read was %d minutes ago, over %d", r.name(), int(age.Minutes()), int(MaxAge.Minutes())) + why
	}
	return true, ""
}

// Loop reads now and then every interval. A failed read, or a panic in one, is logged and recorded; it never stops
// the loop or the service.
func (r *Reader) Loop(interval time.Duration) {
	r.safeRun()
	t := time.NewTicker(interval)
	defer t.Stop()
	for range t.C {
		r.safeRun()
	}
}

func (r *Reader) name() string {
	if r.Name != "" {
		return r.Name
	}
	return "#reviews"
}

func (r *Reader) safeRun() {
	defer func() {
		if p := recover(); p != nil {
			log.Printf("%s reader: %v", r.name(), r.fail(fmt.Errorf("panic: %v", p)))
		}
	}()
	if err := r.Run(); err != nil {
		log.Printf("%s reader: %v", r.name(), err)
	}
}

func (r *Reader) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Reader) sleep(d time.Duration) {
	if r.Sleep != nil {
		r.Sleep(d)
		return
	}
	time.Sleep(d)
}

func (r *Reader) fail(err error) error {
	code := err.Error()
	var api *slack.APIError
	var rl *slack.RateLimited
	if errors.As(err, &api) {
		code = api.Code
	} else if errors.As(err, &rl) {
		code = "ratelimited"
	}
	r.mu.Lock()
	r.status.LastErr, r.status.LastErrAt = code, r.now()
	r.mu.Unlock()
	return err
}

// Run is one read: from the start date on the first run (or after the start date changes), otherwise from Lookback
// before the newest message already read, every cursor page to the end. Only a complete read is recorded, in one
// transaction with the new mark; a failed one changes nothing.
func (r *Reader) Run() error {
	if r.Client == nil {
		return r.fail(errors.New("no SLACK_BOT_TOKEN"))
	}
	if r.Since.IsZero() {
		return r.fail(errors.New("no start date (NAG_REVIEWS_SINCE, or NAG_TEAM_CHANNELS_SINCE for a team channel)"))
	}
	if len(r.Orgs) == 0 {
		return r.fail(errors.New("no GITHUB_ORGS"))
	}
	mark, err := r.Store.ReviewsReaderMark()
	if err != nil {
		return r.fail(err)
	}
	// The mark is "<what was read>|<newest ts>". What was read is the start date, the channel and the orgs: change
	// any of them and the next read starts over from the start date and replaces the table, so rows from another
	// channel, an earlier start date or a narrower org list never stand in for this one.
	key := r.markKey()
	oldest, latest := r.Since, time.Time{}
	reset := true
	if i := strings.LastIndex(mark, "|"); i >= 0 && mark[:i] == key {
		reset = false
		if t, err := TSTime(mark[i+1:]); err == nil {
			latest = t
			if back := t.Add(-Lookback); back.After(oldest) {
				oldest = back
			}
		}
	}

	first := map[string]db.ReviewsPosted{}
	kept := 0
	cursor := ""
	for page := 0; ; page++ {
		if page >= maxPages {
			return r.fail(fmt.Errorf("more than %d pages", maxPages))
		}
		if page > 0 {
			r.sleep(pagePause)
		}
		var hp slack.HistoryPage
		for try := 0; ; try++ {
			limit := r.PageSize
			if limit <= 0 {
				limit = pageSize
			}
			hp, err = r.Client.History(r.Channel, SlackTS(oldest), cursor, limit)
			var rl *slack.RateLimited
			if !errors.As(err, &rl) || try >= maxRetries {
				break
			}
			wait := rl.RetryAfter
			if wait <= 0 {
				wait = 30 * time.Second
			}
			log.Printf("%s reader: rate limited; waiting %s (Retry-After)", r.name(), wait)
			r.sleep(wait)
		}
		if err != nil {
			return r.fail(err)
		}
		for _, m := range hp.Messages {
			if !Counts(m) {
				continue
			}
			at, err := TSTime(m.TS)
			if err != nil || at.Before(r.Since) {
				continue
			}
			kept++
			if at.After(latest) {
				latest = at
			}
			for _, ref := range ParseLinks(m.Text, r.Orgs) {
				row := db.ReviewsPosted{Repo: ref.Repo, Number: ref.Number, FirstPostedAt: at.Format(TimeFormat), TS: m.TS, Channel: r.Channel}
				if old, ok := first[ref.Key()]; !ok || row.FirstPostedAt < old.FirstPostedAt {
					first[ref.Key()] = row
				}
			}
		}
		if !hp.HasMore || hp.NextCursor == "" {
			break
		}
		cursor = hp.NextCursor
	}

	rows := make([]db.ReviewsPosted, 0, len(first))
	for _, row := range first {
		rows = append(rows, row)
	}
	newMark := ""
	if !latest.IsZero() {
		newMark = key + "|" + SlackTS(latest)
	} else if reset {
		newMark = key + "|" + SlackTS(r.Since) // nothing posted yet: still mark the table as this setup's
	}
	if err := r.Store.RecordReviewsPosted(rows, newMark, reset); err != nil {
		return r.fail(err)
	}
	all, err := r.Store.ListReviewsPosted()
	if err != nil {
		return r.fail(err)
	}
	since := r.Since.UTC().Format(TimeFormat)
	n := 0
	for _, p := range all {
		if p.FirstPostedAt >= since {
			n++
		}
	}
	r.mu.Lock()
	r.status.LastOK, r.status.PRs, r.status.SinceStart, r.status.Messages = r.now(), len(all), n, kept
	r.mu.Unlock()
	return nil
}

// markKey is what a read covers: the start date, the channel and the orgs (lower case, sorted).
func (r *Reader) markKey() string {
	orgs := make([]string, 0, len(r.Orgs))
	for _, o := range r.Orgs {
		orgs = append(orgs, strings.ToLower(strings.TrimSpace(o)))
	}
	sort.Strings(orgs)
	return SlackTS(r.Since) + "|" + r.Channel + "|" + strings.Join(orgs, ",")
}

// Posted is reviews_posted (or a team channel's rows) as the gate's map: "owner/repo#123" -> first posted.
func Posted(store Store) (map[string]time.Time, error) {
	rows, err := store.ListReviewsPosted()
	if err != nil {
		return nil, err
	}
	out := make(map[string]time.Time, len(rows))
	for _, p := range rows {
		at, err := time.Parse(TimeFormat, p.FirstPostedAt)
		if err != nil {
			return nil, fmt.Errorf("reviews_posted %s#%d: %w", p.Repo, p.Number, err)
		}
		out[fmt.Sprintf("%s#%d", p.Repo, p.Number)] = at
	}
	return out, nil
}
