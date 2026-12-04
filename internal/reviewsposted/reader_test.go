package reviewsposted

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/slack"
	"github.com/ehrlich-b/reviews/internal/slack/slacktest"
)

// The fixture is made-up #reviews history: top-level messages (testdata/history.json, newest first) and thread
// replies (replies.json), written by testdata/genfixture.py. expected.json is the generator's ground truth (which PRs
// each message links, recorded as it builds them), not this parser's output.

const channel = "C10000002"

var nov1 = time.Date(2026, 11, 1, 4, 0, 0, 0, time.UTC) // midnight New York

type expected struct {
	TopLevel          int               `json:"top_level"`
	TopLevelSinceNov1 int               `json:"top_level_since_nov1"`
	PRsTopLevel       int               `json:"prs_top_level"`
	PRsSinceNov1      int               `json:"prs_since_nov1"`
	ReplyOnly         []string          `json:"reply_only_prs"`
	FirstPosted       map[string]string `json:"first_posted"`
	NewestTS          string            `json:"newest_ts"` // the newest top-level message
	MayOnly           string            `json:"may_only"`  // a PR posted only in May
	Exists            string            `json:"exists"`    // a PR posted once, before the start date
	Broadcast         string            `json:"broadcast"` // a reply-only PR the test broadcasts
	Repost            struct {
		Key       string `json:"key"`        // a PR posted in October and again after the start date
		First     string `json:"first"`      // its October post
		SinceNov1 string `json:"since_nov1"` // its repost
	} `json:"repost"`
}

func loadExpected(t *testing.T) expected {
	t.Helper()
	raw, err := os.ReadFile("testdata/expected.json")
	if err != nil {
		t.Fatal(err)
	}
	var e expected
	if err := json.Unmarshal(raw, &e); err != nil {
		t.Fatal(err)
	}
	return e
}

func openStore(t *testing.T) *db.Store {
	t.Helper()
	s, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// fixture serves the fixture's top-level messages and returns a reader on them that never really sleeps.
func fixture(t *testing.T, since time.Time) (*Reader, *slacktest.History, *[]time.Duration) {
	t.Helper()
	h := &slacktest.History{Channel: channel}
	h.Set(slacktest.Load(t, "testdata/history.json"))
	c := slacktest.Start(t, h)
	var slept []time.Duration
	now := time.Date(2026, 11, 10, 23, 0, 0, 0, time.UTC)
	r := &Reader{Client: c, Store: openStore(t), Channel: channel, Since: since, Orgs: []string{"acme"},
		Sleep: func(d time.Duration) { slept = append(slept, d) }, Now: func() time.Time { return now }}
	return r, h, &slept
}

func table(t *testing.T, s Store) map[string]string {
	t.Helper()
	rows, err := s.ListReviewsPosted()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, p := range rows {
		out[Ref{p.Repo, p.Number}.Key()] = p.TS
	}
	return out
}

// Every link form the reader must read, and the ones around it that must not count.
func TestParseLinksEveryForm(t *testing.T) {
	orgs := []string{"acme"}
	for _, c := range []struct{ text, want string }{
		{"<https://github.com/acme/connect/pull/101>", "acme/connect#101"},
		{"fix <https://github.com/acme/catalog/pull/102|catalog#102>", "acme/catalog#102"},
		{"<https://github.com/acme/agora/pull/103|github.com/acme/agora/pull/103>", "acme/agora#103"},
		{"<http://github.com/acme/cms/pull/104|cms>", "acme/cms#104"},
		{"<https://github.com/acme/deploy/pull/105/changes|deploy>", "acme/deploy#105"},
		{"<https://github.com/acme/catalog/pull/106/changes#top>", "acme/catalog#106"},
		{"<https://github.com/acme/agora/pull/107/>", "acme/agora#107"},
		{"<https://github.com/acme/bolt/pull/108/files|files>", "acme/bolt#108"},
		{"<https://github.com/acme/Sloth-Experiment/pull/3|exp>", "acme/sloth-experiment#3"},
		{"<https://github.com/Acme/catalog/pull/7>", "acme/catalog#7"},
		{"• <https://github.com/acme/catalog/pull/106>\n• <https://github.com/acme/connect/pull/109>", "acme/catalog#106 acme/connect#109"},
		{"<https://github.com/acme/catalog/pull/9> again <https://github.com/acme/catalog/pull/9|#9>", "acme/catalog#9"},
		{"in a code block: ```https://github.com/acme/bolt/pull/12```", "acme/bolt#12"},
		// Not PRs, or not ours:
		{"<https://github.com/acme/connect/actions/runs/1/job/2?pr=3|ci>", ""},
		{"<https://github.com/acme/dossier/blob/main/arch/pairing.md>", ""},
		{"<https://github.com/other/catalog/pull/5>", ""},
		{"<https://git.example.com/github/catalog/pulls/5>", ""},
		{"<https://example.slack.com/archives/C10000003/p1784000000000100|thread>", ""},
		{"<https://example.com/x|https://github.com/acme/catalog/pull/99>", ""}, // a label can't add a PR
		{"github.com/acme/catalog/pull/5", ""},                                  // no scheme: not a link
	} {
		var got []string
		for _, r := range ParseLinks(c.text, orgs) {
			got = append(got, r.Key())
		}
		if strings.Join(got, " ") != c.want {
			t.Errorf("ParseLinks(%q) = %q, want %q", c.text, strings.Join(got, " "), c.want)
		}
	}

	// The whole fixture: the parser finds exactly the PRs the independent count found in top-level messages.
	e := loadExpected(t)
	ms := slacktest.Load(t, "testdata/history.json")
	if len(ms) != e.TopLevel {
		t.Fatalf("fixture has %d top-level messages, expected.json %d", len(ms), e.TopLevel)
	}
	found := map[string]bool{}
	for _, m := range ms {
		for _, r := range ParseLinks(m.Text, orgs) {
			found[r.Key()] = true
		}
	}
	var missing, extra []string
	for k := range e.FirstPosted {
		if !found[k] {
			missing = append(missing, k)
		}
	}
	for k := range found {
		if _, ok := e.FirstPosted[k]; !ok {
			extra = append(extra, k)
		}
	}
	if len(found) != e.PRsTopLevel || len(missing)+len(extra) > 0 {
		t.Fatalf("parsed %d PRs, want %d; missing %v, extra %v", len(found), e.PRsTopLevel, missing, extra)
	}
}

// From the start date, every cursor page to the end, newest first: the 70 top-level messages since 11/1 in pages of
// 25 are 3 pages, and the table holds exactly the PRs posted since, each at its earliest post.
func TestReaderPagesFromStartDate(t *testing.T) {
	e := loadExpected(t)
	r, h, slept := fixture(t, nov1)
	r.PageSize = 25
	if err := r.Run(); err != nil {
		t.Fatal(err)
	}
	calls := h.Calls()
	if len(calls) != 3 {
		t.Fatalf("%d requests, want 3 pages: %+v", len(calls), calls)
	}
	for i, c := range calls {
		if c.Oldest != SlackTS(nov1) || c.Channel != channel || c.Limit != 25 {
			t.Fatalf("request %d = %+v, want oldest %s (the start date)", i, c, SlackTS(nov1))
		}
	}
	if calls[0].Cursor != "" || calls[1].Cursor == "" || calls[2].Cursor == calls[1].Cursor {
		t.Fatalf("cursors %q %q %q: want none, then each page's next_cursor", calls[0].Cursor, calls[1].Cursor, calls[2].Cursor)
	}
	if len(*slept) != 2 {
		t.Fatalf("paused %v between pages, want twice", *slept)
	}
	got := table(t, r.Store)
	if len(got) != e.PRsSinceNov1 {
		t.Fatalf("table has %d PRs, want %d (posted since 11/1)", len(got), e.PRsSinceNov1)
	}
	st := r.Status()
	if st.LastOK.IsZero() || st.PRs != e.PRsSinceNov1 || st.SinceStart != e.PRsSinceNov1 || st.Messages != e.TopLevelSinceNov1 {
		t.Fatalf("status %+v", st)
	}
	for k, ts := range got {
		at, _ := TSTime(ts)
		if at.Before(nov1) {
			t.Fatalf("%s recorded at %s, before the start date", k, ts)
		}
	}
}

// The whole file from May: earliest post wins for every PR (some were posted more than once).
func TestReaderEarliestWins(t *testing.T) {
	e := loadExpected(t)
	r, _, _ := fixture(t, time.Date(2026, 5, 1, 4, 0, 0, 0, time.UTC))
	if err := r.Run(); err != nil {
		t.Fatal(err)
	}
	if got := table(t, r.Store); !reflect.DeepEqual(got, e.FirstPosted) {
		n := 0
		for k, ts := range e.FirstPosted {
			if got[k] != ts && n < 5 {
				t.Errorf("%s: recorded %q, first posted %q", k, got[k], ts)
				n++
			}
		}
		t.Fatalf("table (%d) differs from the earliest posts (%d)", len(got), len(e.FirstPosted))
	}
	// A later read that sees a repost keeps the first post's time.
	if err := r.Store.RecordReviewsPosted([]db.ReviewsPosted{{Repo: "acme/catalog", Number: 5101, FirstPostedAt: "2026-11-10T20:00:00.000000Z", TS: "1794340800.000000", Channel: channel}}, "", false); err != nil {
		t.Fatal(err)
	}
	if got := table(t, r.Store)[e.Exists]; e.Exists != "acme/catalog#5101" || got != e.FirstPosted[e.Exists] {
		t.Fatalf("a repost moved %s to %s", e.Exists, got)
	}
}

// The start date: nothing posted before it is read. A PR first posted in October and posted again after the start
// date (10/28, then 11/9) counts from the repost, a new ask in the channel.
func TestReaderStartDate(t *testing.T) {
	e := loadExpected(t)
	r, _, _ := fixture(t, nov1)
	if err := r.Run(); err != nil {
		t.Fatal(err)
	}
	got := table(t, r.Store)
	if got[e.Repost.Key] != e.Repost.SinceNov1 {
		t.Fatalf("%s = %q, want its 11/9 repost", e.Repost.Key, got[e.Repost.Key])
	}
	if _, ok := got[e.MayOnly]; ok {
		t.Fatalf("%s (posted in May only) recorded with a November start date", e.MayOnly)
	}
	// Even if the server hands back older messages than asked for, nothing before the start date is recorded.
	r2, h2, _ := fixture(t, nov1)
	h2.IgnoreOldest = true
	if err := r2.Run(); err != nil {
		t.Fatal(err)
	}
	if got2 := table(t, r2.Store); !reflect.DeepEqual(got2, got) {
		t.Fatalf("with older messages served: %d PRs, want the same %d", len(got2), len(got))
	}
}

// After the first read, each run starts Lookback before the newest message read, so a new post and an edit that
// adds a link to a recent message are both seen; the edit counts from that message's ts.
func TestReaderIncrementalAndEdits(t *testing.T) {
	r, h, _ := fixture(t, nov1)
	if err := r.Run(); err != nil {
		t.Fatal(err)
	}
	newest := loadExpected(t).NewestTS
	at, _ := TSTime(newest)
	h.Add(slack.Message{TS: "1794330000.000100", User: "U1", Text: "new: <https://github.com/acme/bolt/pull/9042|bolt#9042>"})
	ms := slacktest.Load(t, "testdata/history.json")
	edited := ms[0] // the newest message, edited to add a link
	edited.Text += "\nalso <https://github.com/acme/galaxy/pull/9077>"
	h.Add(edited)
	before := len(h.Calls())
	if err := r.Run(); err != nil {
		t.Fatal(err)
	}
	c := h.Calls()[before]
	if want := SlackTS(at.Add(-Lookback)); c.Oldest != want {
		t.Fatalf("second read oldest %s, want %s (newest read minus %s)", c.Oldest, want, Lookback)
	}
	got := table(t, r.Store)
	if got["acme/bolt#9042"] != "1794330000.000100" {
		t.Fatalf("new post: bolt#9042 = %q", got["acme/bolt#9042"])
	}
	if ms[0].TS != newest || got["acme/galaxy#9077"] != newest {
		t.Fatalf("edit: galaxy#9077 = %q, want the edited message's ts %s", got["acme/galaxy#9077"], newest)
	}
	// A changed start date reads from the new start date again.
	r.Since = nov1.Add(-24 * time.Hour)
	before = len(h.Calls())
	if err := r.Run(); err != nil {
		t.Fatal(err)
	}
	if c := h.Calls()[before]; c.Oldest != SlackTS(r.Since) {
		t.Fatalf("after the start date changed, oldest %s, want %s", c.Oldest, SlackTS(r.Since))
	}
}

// Replies inside a thread aren't asks in the channel; a reply broadcast to the channel is. The fixture's replies are
// served as if history returned them: their reply-only PRs stay out, except the one whose reply is broadcast.
func TestReaderSkipsThreadReplies(t *testing.T) {
	e := loadExpected(t)
	r, h, _ := fixture(t, time.Date(2026, 5, 1, 4, 0, 0, 0, time.UTC))
	replies := slacktest.Load(t, "testdata/replies.json")
	broadcast := ""
	for i, m := range replies {
		if strings.Contains(m.Text, "acme/pubrest/pull/2101") {
			replies[i].Subtype = "thread_broadcast"
			broadcast = m.TS
		}
	}
	if broadcast == "" {
		t.Fatal("fixture: no reply links pubrest#2101")
	}
	h.Add(replies...)
	if err := r.Run(); err != nil {
		t.Fatal(err)
	}
	got := table(t, r.Store)
	for _, k := range e.ReplyOnly {
		_, ok := got[k]
		if k == e.Broadcast {
			if got[k] != broadcast {
				t.Fatalf("broadcast reply's %s = %q, want %s", k, got[k], broadcast)
			}
		} else if ok {
			t.Fatalf("%s, linked only in a thread reply, was recorded", k)
		}
	}
	if len(got) != e.PRsTopLevel+1 {
		t.Fatalf("table has %d PRs, want %d top-level + 1 broadcast", len(got), e.PRsTopLevel)
	}
}

// A 429 waits Retry-After and retries the same page; without the header it waits 30s; too many in a row fail the
// read as ratelimited, recording nothing.
func TestReaderRateLimit(t *testing.T) {
	r, h, slept := fixture(t, nov1)
	h.Limited, h.RetryAfter = 1, "7"
	if err := r.Run(); err != nil {
		t.Fatal(err)
	}
	if len(*slept) == 0 || (*slept)[0] != 7*time.Second {
		t.Fatalf("slept %v, want 7s first (Retry-After)", *slept)
	}
	if calls := h.Calls(); len(calls) != 2 || calls[1].Cursor != "" || calls[1].Oldest != calls[0].Oldest {
		t.Fatalf("calls %+v, want the same first page twice", calls)
	}

	r2, h2, slept2 := fixture(t, nov1)
	h2.Limited = 1
	if err := r2.Run(); err != nil || (*slept2)[0] != 30*time.Second {
		t.Fatalf("no Retry-After: err %v, slept %v, want 30s", err, *slept2)
	}

	r3, h3, _ := fixture(t, nov1)
	h3.Limited, h3.RetryAfter = 100, "1"
	err := r3.Run()
	var rl *slack.RateLimited
	if !errors.As(err, &rl) || r3.Status().LastErr != "ratelimited" || len(table(t, r3.Store)) != 0 {
		t.Fatalf("endless 429: err %v, status %+v", err, r3.Status())
	}
}

// Slack's refusals fail the read with their code, record nothing and leave the gate closed; so does a failure on a
// later page, and no token at all.
func TestReaderSlackErrorsFailClosed(t *testing.T) {
	for _, c := range []struct {
		code  string
		after int
	}{{"missing_scope", 0}, {"not_in_channel", 0}, {"missing_scope", 1}} {
		r, h, _ := fixture(t, nov1)
		r.PageSize = 25
		h.Fail, h.FailAfter = c.code, c.after
		if err := r.Run(); err == nil {
			t.Fatalf("%s after %d pages: no error", c.code, c.after)
		}
		st := r.Status()
		if st.LastErr != c.code || !st.LastOK.IsZero() {
			t.Fatalf("%s: status %+v", c.code, st)
		}
		if ok, why := r.Fresh(r.Now()); ok || !strings.Contains(why, c.code) {
			t.Fatalf("%s: fresh %v (%s), want closed naming the code", c.code, ok, why)
		}
		if n := len(table(t, r.Store)); n != 0 {
			t.Fatalf("%s after %d pages: %d PRs recorded from a partial read", c.code, c.after, n)
		}
		if m, _ := r.Store.ReviewsReaderMark(); m != "" {
			t.Fatalf("%s: mark moved to %q", c.code, m)
		}
	}
	r := &Reader{Store: openStore(t), Channel: channel, Since: nov1, Orgs: []string{"acme"}}
	if err := r.Run(); err == nil || r.Status().LastErr != "no SLACK_BOT_TOKEN" {
		t.Fatalf("no client: %v %+v", err, r.Status())
	}
}

// The gate trusts the table only within MaxAge of the last complete read; a failed read after a good one keeps the
// old success until it ages out.
func TestReaderStaleness(t *testing.T) {
	r, h, _ := fixture(t, nov1)
	if ok, _ := r.Fresh(r.Now()); ok {
		t.Fatal("fresh before any read")
	}
	if err := r.Run(); err != nil {
		t.Fatal(err)
	}
	ok0 := r.Now()
	if ok, why := r.Fresh(ok0.Add(29 * time.Minute)); !ok {
		t.Fatalf("29 minutes after a read: closed (%s)", why)
	}
	h.Fail = "not_in_channel"
	r.Run()
	if ok, _ := r.Fresh(ok0.Add(29 * time.Minute)); !ok {
		t.Fatal("one failed read closed the gate before the last success aged out")
	}
	if ok, why := r.Fresh(ok0.Add(31 * time.Minute)); ok || !strings.Contains(why, "31 minutes ago, over 30") || !strings.Contains(why, "not_in_channel") {
		t.Fatalf("31 minutes after the last success: fresh %v (%s)", ok, why)
	}
}

// Changing what is read (channel, start date, orgs) starts over from the start date and replaces the table: rows
// from another channel don't count, and a PR posted before a later start date and reposted after it counts from
// the repost.
func TestReaderSetupChangeStartsOver(t *testing.T) {
	r, h, _ := fixture(t, time.Date(2026, 10, 1, 4, 0, 0, 0, time.UTC))
	if err := r.Run(); err != nil {
		t.Fatal(err)
	}
	e := loadExpected(t)
	if got := table(t, r.Store)[e.Repost.Key]; got != e.Repost.First {
		t.Fatalf("from 10/1, %s = %q, want its 10/28 post", e.Repost.Key, got)
	}
	// The start date moves later: its October post no longer stands in for the 11/9 repost.
	r.Since = nov1
	before := len(h.Calls())
	if err := r.Run(); err != nil {
		t.Fatal(err)
	}
	if c := h.Calls()[before]; c.Oldest != SlackTS(nov1) {
		t.Fatalf("after the start date moved, oldest %s, want the new start date", c.Oldest)
	}
	got := table(t, r.Store)
	if got[e.Repost.Key] != e.Repost.SinceNov1 || len(got) != e.PRsSinceNov1 {
		t.Fatalf("after the start date moved: %s = %q, %d PRs", e.Repost.Key, got[e.Repost.Key], len(got))
	}
	// Another channel: the first channel's rows go, and it reads from the start date.
	other := &slacktest.History{Channel: "C0OTHER"}
	other.Set([]slack.Message{{TS: "1794000000.000001", Text: "<https://github.com/acme/bolt/pull/1>"}})
	r.Client, r.Channel = slacktest.Start(t, other), other.Channel
	if err := r.Run(); err != nil {
		t.Fatal(err)
	}
	if got := table(t, r.Store); len(got) != 1 || got["acme/bolt#1"] == "" || other.Calls()[0].Oldest != SlackTS(nov1) {
		t.Fatalf("after the channel changed: %v, first oldest %s", got, other.Calls()[0].Oldest)
	}
	// An org added: read again from the start date.
	r.Orgs = []string{"acme", "example"}
	n := len(other.Calls())
	if err := r.Run(); err != nil || other.Calls()[n].Oldest != SlackTS(nov1) {
		t.Fatalf("after an org was added: err %v, oldest %s", err, other.Calls()[n].Oldest)
	}
	// Nothing changed: incremental again, the table kept.
	n = len(other.Calls())
	if err := r.Run(); err != nil || other.Calls()[n].Oldest == SlackTS(nov1) || len(table(t, r.Store)) != 1 {
		t.Fatalf("same setup: err %v, oldest %s", err, other.Calls()[n].Oldest)
	}
}

type panicky struct{}

func (panicky) History(string, string, string, int) (slack.HistoryPage, error) { panic("boom") }

// A panic in a read is recorded as the last error; it never reaches the caller (the service).
func TestReaderPanicIsAnError(t *testing.T) {
	r := &Reader{Client: panicky{}, Store: openStore(t), Channel: channel, Since: nov1, Orgs: []string{"acme"}}
	r.safeRun()
	if st := r.Status(); !strings.Contains(st.LastErr, "panic: boom") {
		t.Fatalf("status %+v", st)
	}
}

func TestTSTime(t *testing.T) {
	at, err := TSTime("1794320000.123456")
	if err != nil || at.Format(TimeFormat) != "2026-11-10T14:13:20.123456Z" || SlackTS(at) != "1794320000.123456" {
		t.Fatalf("%v %v", at, err)
	}
	keys := []string{}
	for _, ts := range []string{"1794320000.123456", "1794320000.4", "999999999.9"} {
		a, _ := TSTime(ts)
		keys = append(keys, a.Format(TimeFormat))
	}
	if !sort.StringsAreSorted([]string{keys[2], keys[0], keys[1]}) {
		t.Fatalf("fixed-width times don't sort as times: %v", keys)
	}
}
