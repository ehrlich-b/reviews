package nag

import (
	"fmt"
	"hash/fnv"
	"log"
	"sort"
	"strings"
	"time"
	_ "time/tzdata" // zone data in the binary: a host without zoneinfo can't make loc nil

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/offday"
)

const (
	MaxDMsPerTick = 10
	MaxDMsPerDay  = 40
	MaxPRsPerDM   = 5
	DefaultTZ     = "America/New_York"
	TrippedKey    = "nag_tripped"
	AdminOffKey   = "nag_admin_off"
)

// Entry is one planned nag: tell Recipient about a PR. Suppressed is set when the planner already knows it
// must not be sent (outside the window, muted, backed off); empty means it would be sent.
type Entry struct {
	Recipient  string
	Repo       string
	Number     int
	Title      string
	URL        string
	Court      string // reviewer, author or escalation
	Role       string
	Reason     string
	Since      time.Time
	Tier       string // threshold tier: standard, high or low
	Suppressed string
	Why        string    // the reason without the state, wait and tier: for the /nag page
	Ask        string    // what the DM asks, in its words: for the /nag page
	Says       string    // the DM line for a reviewer, without the router's scores or who else was passed over
	Due        time.Time // when the wait reaches the threshold; Since or Now when there is none
	Kind       string    // which DM carries it: "" the daily DM; "queue" or "digest" under NAG_CADENCE=prompt
	// Group is the review group the PR routes with ("" alone), GroupLabel its ticket (or "No ticket"), and
	// GroupPRs its PRs in this plan: a group is one line in a DM and one row on /nag.
	Group, GroupLabel string
	GroupPRs          []string
	// Batch is the display batch ("group:ABC-123") when the PR's ticket group has more than one PR in the plan:
	// one DM line however its PRs route. Group is its routing unit, which differs once part of it split off.
	Batch string
	// Lines is the changed lines, generated files left out, of the PR or, in a group, of the whole group; Units its
	// size in units (1-3) and Size its letter (S, M, L). Boost is the NAG_BOOSTS nudge that applied to the recipient.
	Lines, Units int
	Size, Boost  string
	// Held is the first local day (2006-01-02) the recipient was assigned this PR or group, when that is earlier than
	// today: it goes in the DM's "from previous days" list. "" is assigned today. ReReview: the recipient reviewed one
	// of its PRs before, and the author has pushed since.
	Held     string
	ReReview bool
	// Earlier is the DM's parenthetical when the stack rule put the recipient first: "you reviewed
	// worker#820 in this stack". Empty otherwise.
	Earlier string
	// Rotation is the team channel a rotation PR was posted in ("#team-platform"), "" for any other: the DM line's tag.
	Rotation string
}

func (e Entry) PRKey() string { return fmt.Sprintf("%s#%d", e.Repo, e.Number) }

// Sender delivers a Slack DM. *slack.Client satisfies it.
type Sender interface {
	SendDM(userID, text string) error
}

// Person is a GitHub login's Slack identity.
type Person struct {
	SlackID string
	TZ      string
}

// Tick applies the safety rules to a plan, records it in nag_plan, and sends only what the mode allows.
type Tick struct {
	Store    *db.Store
	Sender   Sender
	Settings Settings
	Mode     Mode // effective mode
	Now      time.Time
	RunID    string
	People   map[string]Person
	// Reread re-reads the PRs about to be told and returns the keys whose court changed or that closed.
	Reread func([]Entry) (map[string]bool, error)
	// Render builds the DM for one recipient. Nil uses a plain list.
	Render func(login string, entries []Entry, more int) string
	// RenderDM, when set, builds the DM instead of Render, from the entries shown and those past each list's limit.
	RenderDM func(login string, shown, over []Entry) string
	// AdminFYI is one more line for the admin's daily digest only: /nag's "Older than 30 days" count and link.
	// No one else's DM carries it.
	AdminFYI string
	// Recheck re-reads the effective mode just before sending (the off switch or a trip may have changed while
	// the re-read was out). Nil keeps Mode.
	Recheck func() Mode
}

type Result struct {
	Mode    Mode
	Rows    int
	WouldDM int
	Sent    int
	Tripped string
}

func (t *Tick) day(login string) string {
	return t.Now.In(t.location(login)).Format("2006-01-02")
}

func (t *Tick) location(login string) *time.Location {
	tz := DefaultTZ
	if p, ok := t.People[login]; ok && p.TZ != "" {
		tz = p.TZ
	}
	return loadLocation(tz)
}

// Location is a zone by name, as the nag uses it: an empty or unknown zone is New York.
func Location(tz string) *time.Location {
	if tz == "" {
		tz = DefaultTZ
	}
	return loadLocation(tz)
}

// loadLocation never returns nil: an unknown zone falls back to New York, and missing zone data to UTC.
func loadLocation(tz string) *time.Location {
	if loc, err := time.LoadLocation(tz); err == nil {
		return loc
	}
	if loc, err := time.LoadLocation(DefaultTZ); err == nil {
		return loc
	}
	return time.UTC
}

// Run never sends in Off or Shadow. In Digest it sends only to the admin; in Live only to allowlisted recipients.
func (t *Tick) Run(entries []Entry) (Result, error) {
	res := Result{Mode: t.Mode}
	if t.Mode == Off {
		return res, nil
	}

	if t.Settings.Cadence == Prompt {
		if err := t.applyPrompt(entries); err != nil {
			return res, fmt.Errorf("nag tick: %w", err)
		}
	}

	// One DM per person per day (per kind under the prompt cadence; queue DMs aren't limited per day), at most
	// MaxPRsPerDM PRs in it. Each DM is keyed by recipient and kind.
	byRecipient := map[string][]int{}
	for i := range entries {
		if entries[i].Suppressed == "" {
			k := dmKey(entries[i].Recipient, entries[i].Kind)
			byRecipient[k] = append(byRecipient[k], i)
		}
	}
	var recipients []string
	for r := range byRecipient {
		recipients = append(recipients, r)
	}
	sort.Strings(recipients)
	for _, k := range recipients {
		idx := byRecipient[k]
		r, kind := splitDMKey(k)
		done := false
		if kind != "queue" {
			var err error
			args := []string{kind}
			if kind == "digest" {
				args = append(args, t.Mode.String())
			}
			if done, err = t.Store.NagPlannedDay(t.day(r), r, t.RunID, args...); err != nil {
				return res, fmt.Errorf("nag tick: %w", err)
			}
		}
		if done {
			for _, i := range idx {
				entries[i].Suppressed = "already-today"
			}
			delete(byRecipient, k)
			continue
		}
		orderDM(entries, idx)
		for _, i := range overLimit(entries, idx) {
			entries[i].Suppressed = "over-5"
		}
		byRecipient[k] = idx
	}

	// Caps: a burst means bad data. Abort the whole tick and trip to shadow. The tick cap counts everyone
	// planned (a burst of plans is bad data in any mode); the day cap counts DMs: those sent in the last 24h
	// plus the allowlisted recipients this live tick would send to.
	dms, sendable := len(byRecipient), 0
	switch t.Mode {
	case Live:
		for k := range byRecipient {
			if r, _ := splitDMKey(k); t.Settings.Allowlist[r] {
				sendable++
			}
		}
	case Redirect:
		sendable = dms // every DM goes to the one redirect recipient
	}
	daily, err := t.Store.NagDMsSince(t.Now.Add(-24*time.Hour).UTC().Format(time.RFC3339), t.Mode.String())
	if err != nil {
		return res, fmt.Errorf("nag tick: %w", err)
	}
	adminDue, adminSent := t.liveAdminDigest() // live's admin digest counts against the day cap like any DM
	daily, sendable = daily+adminSent, sendable+adminDue
	dayCap := MaxDMsPerDay
	if t.Settings.Cadence == Prompt {
		dayCap = MaxDMsPerDayPrompt
	}
	if dms > MaxDMsPerTick || daily+sendable > dayCap {
		res.Tripped = fmt.Sprintf("%s: tick planned %d DMs (cap %d), %d in the last 24h (cap %d)",
			t.Now.UTC().Format(time.RFC3339), dms, MaxDMsPerTick, daily, dayCap)
		for i := range entries {
			if entries[i].Suppressed == "" {
				entries[i].Suppressed = "cap-abort"
			}
		}
		if err := t.Store.SetConfig(TrippedKey, res.Tripped); err != nil {
			return res, fmt.Errorf("nag tick: trip: %w", err)
		}
		log.Printf("nag: circuit tripped: %s", res.Tripped)
	}

	// Re-read what would be told, and drop PRs whose court moved since the sync. Live never sends unread.
	if t.Reread == nil && (t.Mode == Live || t.Mode == Redirect) {
		for i := range entries {
			if entries[i].Suppressed == "" && entries[i].Court != "escalation" {
				entries[i].Suppressed = "no-reread"
			}
		}
	}
	if t.Reread != nil && res.Tripped == "" {
		var told []Entry
		for _, e := range entries {
			if e.Suppressed == "" && e.Court != "escalation" {
				told = append(told, e)
			}
		}
		if len(told) > 0 {
			changed, err := t.Reread(told)
			for i := range entries {
				if entries[i].Suppressed != "" || entries[i].Court == "escalation" {
					continue
				}
				if err != nil {
					entries[i].Suppressed = "reread-error"
				} else if changed[entries[i].PRKey()] {
					entries[i].Suppressed = "reread-court-changed"
				}
			}
			if err != nil {
				log.Printf("nag: reread: %v", err)
			}
		}
	}

	at := t.Now.UTC().Format(time.RFC3339)
	rows := make([]db.NagPlanRow, 0, len(entries))
	would := map[string][]Entry{}
	held := map[string][]string{} // the PRs behind each DM's "and N more"
	overE := map[string][]Entry{} // the same, as entries, for RenderDM
	more := map[string]int{}      // the lines behind it: a group is one line, however many PRs it has
	moreLines := map[string]map[string]bool{}
	for _, e := range entries {
		court := e.Court
		if e.Role == "asked" {
			court = "asked" // an ask is no listing for routing (stickiness, misses, cap): its own court in nag_plan
		}
		rows = append(rows, db.NagPlanRow{
			RunID: t.RunID, At: at, Day: t.day(e.Recipient), Mode: t.Mode.String(),
			Recipient: e.Recipient, Repo: e.Repo, Number: e.Number, Court: court, Role: e.Role,
			Reason: e.Reason, WouldSend: e.Suppressed == "", SuppressedBy: e.Suppressed, Kind: e.Kind,
		})
		switch e.Suppressed {
		case "":
			would[dmKey(e.Recipient, e.Kind)] = append(would[dmKey(e.Recipient, e.Kind)], e)
		case "over-5":
			k := dmKey(e.Recipient, e.Kind)
			if moreLines[k] == nil {
				moreLines[k] = map[string]bool{}
			}
			if lk := dmLine(e, len(rows)); !moreLines[k][lk] {
				moreLines[k][lk] = true
				more[k]++
			}
			held[k] = append(held[k], e.PRKey())
			overE[k] = append(overE[k], e)
		}
	}
	if err := t.Store.InsertNagPlan(rows); err != nil {
		return res, fmt.Errorf("nag tick: %w", err)
	}
	res.Rows = len(rows)
	res.WouldDM = len(would)

	planned := t.Mode
	if t.Recheck != nil {
		if m := t.Recheck(); m < t.Mode {
			log.Printf("nag: mode dropped to %s during the tick; not sending", m)
			t.Mode = m
		}
	}
	switch {
	case res.Tripped != "":
		// This tick's own trip reads back as shadow; only the off switch stops the admin's notice.
		if planned < Digest || t.Mode == Off {
			break
		}
		notice := "reviews nag tripped its cap and is now in shadow mode. " + res.Tripped +
			". Nothing was sent. Clear it in /admin once the plan looks right."
		if planned == Redirect {
			t.Mode = Redirect                                                              // this tick's own trip reads back as shadow; the notice still goes only to the redirect ID
			res.Sent += t.sendRedirect(t.Settings.AdminLogin, "trip:"+res.Tripped, notice) // only the redirect ID
			break
		}
		t.Mode = Digest
		res.Sent += t.sendOnce(t.Settings.AdminLogin, "trip:"+res.Tripped, notice)
	case t.Mode == Live || t.Mode == Redirect:
		var names []string
		for k := range would {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			r, kind := splitDMKey(k)
			if t.Mode == Live && !t.Settings.Allowlist[r] {
				continue
			}
			text := t.renderKind(r, kind, would[k], more[k])
			if t.RenderDM != nil && kind == "" {
				text = t.RenderDM(r, would[k], overE[k])
			}
			var n int
			if t.Mode == Redirect {
				n = t.sendRedirect(r, t.sendKey(r, kind), text)
			} else {
				n = t.sendOnce(r, t.sendKey(r, kind), text)
			}
			if n > 0 {
				var err error
				if kind == "" {
					err = t.Store.MarkNagSent(t.day(r), r)
				} else {
					err = t.Store.MarkNagSentRun(t.RunID, at, r, kind, t.day(r), t.Mode.String(), held[k])
				}
				if err != nil {
					log.Printf("nag: mark sent %s: %v", r, err)
				}
			}
			res.Sent += n
		}
		if t.Mode == Live {
			res.Sent += t.sendAdminDigest() // the admin hears about stuck work in live too
		}
	case t.Mode == Digest:
		res.Sent += t.sendAdminDigest()
	}
	return res, nil
}

// sendOnce records the key before sending: if Slack fails the DM is skipped, never repeated in a loop.
func (t *Tick) sendOnce(login, key, text string) int {
	if t.Mode < Digest || t.Sender == nil {
		return 0
	}
	if t.Mode == Digest && login != t.Settings.AdminLogin {
		return 0
	}
	if t.Mode == Live && login != t.Settings.AdminLogin && !t.Settings.Allowlist[login] {
		return 0
	}
	if t.Mode == Redirect && login != t.Settings.AdminLogin {
		return 0 // everyone else's DMs go through sendRedirect
	}
	p, ok := t.People[login]
	if !ok || p.SlackID == "" {
		log.Printf("nag: %s has no Slack mapping; not sent", login)
		return 0
	}
	if last, err := t.Store.GetLastNag(key); err != nil || last != "" {
		return 0
	}
	if err := t.Store.SetLastNag(key, t.Now.UTC().Format(time.RFC3339)); err != nil {
		log.Printf("nag: record %s: %v", key, err)
		return 0
	}
	if err := t.Sender.SendDM(p.SlackID, text); err != nil {
		log.Printf("nag: send to %s failed (not retried): %v", login, err)
		return 0
	}
	log.Printf("nag: sent %s", key)
	return 1
}

// sendAdminDigest DMs the admin, once a working day (never a holiday) between 17:00 and 18:00 their time
// (after the afternoon's send slots), what the nag would have told whom in the last 24 hours.
func (t *Tick) sendAdminDigest() int {
	admin := t.Settings.AdminLogin
	local := t.Now.In(t.location(admin))
	if offday.Is(local) || local.Hour() != 17 {
		return 0
	}
	rows, err := t.Store.ListNagPlan(t.Now.Add(-24 * time.Hour).UTC().Format(time.RFC3339))
	if err != nil {
		log.Printf("nag: admin digest: %v", err)
		return 0
	}
	text := t.adminDigestText(rows)
	if t.AdminFYI != "" {
		text += "\n" + t.AdminFYI + "\n"
	}
	return t.sendOnce(admin, "digest:"+local.Format("2006-01-02"), text)
}

func (t *Tick) render(login string, es []Entry, more int) string {
	if t.Render != nil {
		return t.Render(login, es, more)
	}
	var b strings.Builder
	for _, e := range es {
		fmt.Fprintf(&b, "- %s: %s (%s)\n", e.PRKey(), e.Reason, e.URL)
	}
	if more > 0 {
		fmt.Fprintf(&b, "and %d more\n", more)
	}
	return b.String()
}

// RenderAdminDigest lists the last 24h of would-send decisions by recipient, plus the suppression counts.
func RenderAdminDigest(rows []db.NagPlanRow) string {
	by := map[string][]db.NagPlanRow{}
	supp := map[string]int{}
	for _, r := range rows {
		if r.WouldSend {
			by[r.Recipient] = append(by[r.Recipient], r)
		} else {
			supp[r.SuppressedBy]++
		}
	}
	var names []string
	for n := range by {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	fmt.Fprintf(&b, "reviews nag dry run: %d people would be told today. Reply with what's wrong.\n", len(names))
	for _, n := range names {
		fmt.Fprintf(&b, "\n%s:\n", n)
		for _, r := range by[n] {
			fmt.Fprintf(&b, "  - %s#%d [%s/%s] %s\n", r.Repo, r.Number, r.Court, r.Role, r.Reason)
		}
	}
	if len(supp) > 0 {
		var keys []string
		for k := range supp {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteString("\nsuppressed:")
		for _, k := range keys {
			fmt.Fprintf(&b, " %s=%d", k, supp[k])
		}
		b.WriteString("\n")
	}
	return b.String()
}

// orderDM sorts one recipient's entries the way their DM lists them: reviews, then their own PRs, then
// escalations, oldest first in each.
func orderDM(entries []Entry, idx []int) {
	sort.SliceStable(idx, func(a, b int) bool {
		ea, eb := entries[idx[a]], entries[idx[b]]
		if courtRank(ea.Court) != courtRank(eb.Court) {
			return courtRank(ea.Court) < courtRank(eb.Court)
		}
		return ea.Since.Before(eb.Since)
	})
}

// dmLine is which line of a DM an entry is: a reviewer group's PRs share one line (the DM names the group once),
// every other entry is its own. n tells the others apart.
func dmLine(e Entry, n int) string {
	if e.Batch != "" && e.Court == "reviewer" {
		return "group|" + e.Batch
	}
	if e.Group != "" && e.Court == "reviewer" {
		return "group|" + e.Group
	}
	return fmt.Sprintf("entry|%d", n)
}

// DMList is which of a DM's lists an entry is in: "today" (reviews assigned today), "previous" (assigned on an
// earlier day and still theirs), "author" (their own PRs open too long), or "moved" (a review that moved on, shown
// in the previous-days list from its history, never its own line).
func DMList(e Entry) string {
	switch {
	case e.Court == "moved":
		return "moved"
	case e.Court != "reviewer":
		return "author"
	case e.Held != "":
		return "previous"
	}
	return "today"
}

// overLimit is, of one DM's entries in DM order, those past the first MaxPRsPerDM lines of their list: they go into
// "and N more". The limit counts lines, so a group of five PRs takes one line, not five, and applies to each list on
// its own. A moved-on entry takes no line.
func overLimit(es []Entry, idx []int) []int {
	lines := map[string]map[string]bool{}
	var over []int
	for _, i := range idx {
		l := DMList(es[i])
		if l == "moved" {
			continue
		}
		if lines[l] == nil {
			lines[l] = map[string]bool{}
		}
		lk := dmLine(es[i], i)
		if !lines[l][lk] && len(lines[l]) >= MaxPRsPerDM {
			over = append(over, i)
			continue
		}
		lines[l][lk] = true
	}
	return over
}

// DMLines is how many lines these entries take in a DM: a reviewer group's PRs share one.
func DMLines(es []Entry) int {
	seen := map[string]bool{}
	for i, e := range es {
		seen[dmLine(e, i)] = true
	}
	return len(seen)
}

// SplitDM is one recipient's DM as the tick builds it: the entries on its first MaxPRsPerDM lines in DM order, the
// rest, which go into "and N more", and how many lines those are.
func SplitDM(es []Entry) (shown, more []Entry, moreLines int) {
	idx := make([]int, len(es))
	for i := range idx {
		idx[i] = i
	}
	orderDM(es, idx)
	over := map[int]bool{}
	for _, i := range overLimit(es, idx) {
		over[i] = true
	}
	seen := map[string]bool{}
	for _, i := range idx {
		if !over[i] {
			shown = append(shown, es[i])
			continue
		}
		more = append(more, es[i])
		if lk := dmLine(es[i], i); !seen[lk] {
			seen[lk] = true
			moreLines++
		}
	}
	return shown, more, moreLines
}

func courtRank(c string) int {
	switch c {
	case "reviewer":
		return 0
	case "author":
		return 1
	}
	return 2
}

// SlotLength is how long a person's daily send slot stays open.
const SlotLength = 30 * time.Minute

// SlotStart is when login's daily slot opens, as minutes after local midnight: a stable spot inside 13:00-15:00 local,
// whatever the tier.
func SlotStart(login string) int {
	start, length := 13*60, 2*60
	h := fnv.New32a()
	h.Write([]byte(login))
	return start + int(h.Sum32()%uint32(length-int(SlotLength.Minutes())))
}

// NextSlot is the start of login's first working-day send slot, in local's zone, that hasn't ended at local: a
// company holiday is skipped like a Saturday, by login's local date.
func NextSlot(local time.Time, login string) time.Time {
	s := SlotStart(login)
	for day := local; ; day = day.AddDate(0, 0, 1) {
		if offday.Is(day) {
			continue
		}
		start := time.Date(day.Year(), day.Month(), day.Day(), s/60, s%60, 0, 0, local.Location())
		if local.Before(start.Add(SlotLength)) {
			return start
		}
	}
}

// InSlot is true on a working day during login's 30-minute slot.
func InSlot(local time.Time, login string) bool {
	return !NextSlot(local, login).After(local)
}
