package server

import (
	"errors"
	"html/template"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/nag"
	"github.com/ehrlich-b/reviews/internal/reviewsposted"
	"github.com/ehrlich-b/reviews/internal/slack"
	"github.com/ehrlich-b/reviews/internal/slack/slacktest"
)

var readerSince = time.Date(2026, 11, 2, 5, 0, 0, 0, time.UTC) // midnight New York, 11/2

// readerServer is bootedServer with the #reviews gate fed by the reader: in the channel, alice's acme/catalog#10 was
// posted after the start date and bob's #11 before it.
func readerServer(t *testing.T) (*Server, *slacktest.History, *time.Time) {
	t.Helper()
	s, _ := bootedServer(t, nag.Settings{Mode: nag.Shadow, AdminLogin: "admin-login"})
	h := &slacktest.History{Channel: "C10000002"}
	h.Set([]slack.Message{
		{TS: reviewsposted.SlackTS(time.Date(2026, 11, 2, 15, 0, 0, 0, time.UTC)), Text: "please <https://github.com/acme/catalog/pull/10|catalog#10>"},
		{TS: reviewsposted.SlackTS(time.Date(2026, 10, 30, 15, 0, 0, 0, time.UTC)), Text: "<https://github.com/acme/catalog/pull/11>"},
	})
	now := tuesday2pm
	r := &reviewsposted.Reader{Client: slacktest.Start(t, h), Store: s.store, Channel: h.Channel, Since: readerSince,
		Orgs: []string{"acme"}, Sleep: func(time.Duration) {}, Now: func() time.Time { return now }}
	s.posted = &postedGate{since: readerSince, reader: r, store: s.store}
	s.reviewsReader = r
	s.fullSyncOK = tuesday2pm // the sync gate is open, so only the #reviews gate decides
	return s, h, &now
}

func plannedAuthors(t *testing.T, s *Server, at time.Time) (map[string]bool, error) {
	t.Helper()
	people, err := s.nagPeople()
	if err != nil {
		t.Fatal(err)
	}
	_, prs, err := s.planner(at, nag.Shadow, false, people)
	out := map[string]bool{}
	for _, pr := range prs {
		out[pr.Facts.Author] = true
	}
	return out, err
}

// nagPageText renders /nag as of at (the handler's own clock is the wall clock).
func nagPageText(t *testing.T, s *Server, at time.Time) string {
	t.Helper()
	s.tmpl = template.Must(template.New("").Funcs(template.FuncMap{"join": strings.Join}).ParseFS(templatesFS, "templates/nag.html"))
	b, err := s.renderNagPage(at)
	if err != nil {
		t.Fatalf("/nag as of %s: %v", at, err)
	}
	return string(b)
}

// The planner's gate is reviews_posted: after a read, only the PR posted since the start date is planned, and
// /nag shows the reader's last read and count.
func TestGateReadsReviewsPosted(t *testing.T) {
	s, _, _ := readerServer(t)
	if err := s.reviewsReader.Run(); err != nil {
		t.Fatal(err)
	}
	got, err := plannedAuthors(t, s, tuesday2pm)
	if err != nil || !got["alice"] || got["bob"] {
		t.Fatalf("planned %v (%v), want only alice's #10", got, err)
	}
	page := nagPageText(t, s, tuesday2pm)
	for _, want := range []string{"#reviews reader", "last read 2026-11-03 19:00 UTC", "1 PR in reviews_posted, 1 since the start date", "open, from 2026-11-02 00:00 EST"} {
		if !strings.Contains(page, want) {
			t.Fatalf("/nag lacks %q", want)
		}
	}
}

// missing_scope or not_in_channel before any good read: nothing is planned (a tick too), /nag still renders and says
// why, with the code.
func TestGateFailsClosedOnSlackError(t *testing.T) {
	for _, code := range []string{"missing_scope", "not_in_channel"} {
		s, h, _ := readerServer(t)
		h.Fail = code
		s.reviewsReader.Run()
		got, err := plannedAuthors(t, s, tuesday2pm)
		var closed *gateClosed
		if !errors.As(err, &closed) || len(got) != 0 || !strings.Contains(err.Error(), code) {
			t.Fatalf("%s: planned %v, err %v; want nothing, closed, naming the code", code, got, err)
		}
		if res := s.nagTick(tuesday2pm); res.Rows != 0 {
			t.Fatalf("%s: a tick planned %d rows", code, res.Rows)
		}
		page := nagPageText(t, s, tuesday2pm)
		for _, want := range []string{"plans nothing", "hasn&#39;t read the channel since the service started", "last error <b>" + code + "</b>", "none since start"} {
			if !strings.Contains(page, want) {
				t.Fatalf("%s: /nag lacks %q", code, want)
			}
		}
	}
}

// A read over 30 minutes old closes the gate, even with rows in the table; a fresh read opens it again.
func TestGateFailsClosedWhenStale(t *testing.T) {
	s, h, now := readerServer(t)
	if err := s.reviewsReader.Run(); err != nil {
		t.Fatal(err)
	}
	h.Fail = "not_in_channel"
	*now = tuesday2pm.Add(31 * time.Minute)
	s.reviewsReader.Run()
	got, err := plannedAuthors(t, s, *now)
	if err == nil || len(got) != 0 || !strings.Contains(err.Error(), "31 minutes ago, over 30") {
		t.Fatalf("stale: planned %v, err %v", got, err)
	}
	if page := nagPageText(t, s, *now); !strings.Contains(page, "31 minutes ago, over 30") || !strings.Contains(page, "not_in_channel") {
		t.Fatal("/nag doesn't say the reader is stale and why")
	}
	h.Fail = ""
	s.reviewsReader.Run()
	if got, err := plannedAuthors(t, s, *now); err != nil || !got["alice"] {
		t.Fatalf("fresh again: planned %v (%v)", got, err)
	}
}

// The file stays as an extra source: a hand-added PR is planned too, and a PR in both keeps the earlier time.
func TestGateUnionWithFile(t *testing.T) {
	s, _, _ := readerServer(t)
	if err := s.reviewsReader.Run(); err != nil {
		t.Fatal(err)
	}
	list := filepath.Join(t.TempDir(), "reviews-posted.txt")
	s.posted.path = list
	mtime := time.Now()
	write := func(body string) {
		os.WriteFile(list, []byte(body), 0o644)
		mtime = mtime.Add(time.Hour) // the gate re-reads the file when its mtime changes
		os.Chtimes(list, mtime, mtime)
	}
	// Hand-added: bob's #11 (its October post is before the start date, so the reader never recorded it).
	write("ACME/catalog#11 2026-11-02T16:00:00Z\n")
	if got, err := plannedAuthors(t, s, tuesday2pm); err != nil || !got["alice"] || !got["bob"] {
		t.Fatalf("hand-added #11: planned %v (%v), want both", got, err)
	}
	// #10 in both: the file's later time doesn't move it, its earlier time (before the start date) wins.
	write("acme/catalog#10 2026-11-03T10:00:00Z\n")
	if got, err := plannedAuthors(t, s, tuesday2pm); err != nil || !got["alice"] || got["bob"] {
		t.Fatalf("file's later #10: planned %v (%v), want alice only", got, err)
	}
	write("acme/catalog#10 2026-10-01T00:00:00Z\n")
	if got, err := plannedAuthors(t, s, tuesday2pm); err != nil || len(got) != 0 {
		t.Fatalf("file's earlier #10: planned %v (%v), want nothing (earliest wins, before the start date)", got, err)
	}
	// The table's earlier time wins over the file's later one too: #11 recorded at its October post (under an
	// earlier start date) stays out even though the file says 11/2.
	s.store.DB().Exec(`INSERT INTO reviews_posted VALUES ('acme/catalog', 11, '2026-10-30T15:00:00.000000Z', '1793372400.000000', 'C10000002')`)
	write("acme/catalog#11 2026-11-02T16:00:00Z\nacme/catalog#10 2026-11-02T16:00:00Z\n")
	if got, err := plannedAuthors(t, s, tuesday2pm); err != nil || !got["alice"] || got["bob"] {
		t.Fatalf("table's earlier #11: planned %v (%v), want alice only", got, err)
	}
	// A bad file closes the gate, as before.
	write("nonsense\n")
	if _, err := plannedAuthors(t, s, tuesday2pm); err == nil {
		t.Fatal("a bad file planned anyway")
	}
}

// An unreadable start date (main.go makes it the year 9999) plans nothing and says why, instead of "open".
func TestGateUnreadableSinceFailsClosed(t *testing.T) {
	s, _, _ := readerServer(t)
	if err := s.reviewsReader.Run(); err != nil {
		t.Fatal(err)
	}
	s.posted.since = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := plannedAuthors(t, s, tuesday2pm); err == nil || !strings.Contains(err.Error(), "NAG_REVIEWS_SINCE can't be read") {
		t.Fatalf("err %v", err)
	}
	if page := nagPageText(t, s, tuesday2pm); !strings.Contains(page, "plans nothing: NAG_REVIEWS_SINCE can") {
		t.Fatal("/nag doesn't say the start date can't be read")
	}
}

// A start date with neither the channel nor a file plans nothing and says so.
func TestGateWithoutSourceFailsClosed(t *testing.T) {
	s, _ := bootedServer(t, nag.Settings{Mode: nag.Shadow, AdminLogin: "admin-login"})
	s.posted = &postedGate{since: readerSince, store: s.store}
	if _, err := plannedAuthors(t, s, tuesday2pm); err == nil || !strings.Contains(err.Error(), "neither NAG_REVIEWS_CHANNEL") {
		t.Fatalf("err %v", err)
	}
}

// server.New starts the reader when NAG_REVIEWS_CHANNEL is set. Without SLACK_BOT_TOKEN its client is nil (not a
// typed nil that would crash on the first read), every read fails with that reason, and the gate stays closed.
func TestNewStartsReaderWithoutToken(t *testing.T) {
	s, _ := bootedServer(t, nag.Settings{})
	srv := New(s.store, nil, []string{"acme"}, Config{ReviewsChannel: "C10000002", PostedSince: readerSince, PolicyRepos: []string{"acme/catalog"}})
	if srv.reviewsReader == nil || srv.posted == nil || srv.posted.reader != srv.reviewsReader {
		t.Fatal("NAG_REVIEWS_CHANNEL set, but no reader feeds the gate")
	}
	if srv.reviewsReader.Client != nil {
		t.Fatalf("client %#v without a token, want nil", srv.reviewsReader.Client)
	}
	deadline := time.Now().Add(5 * time.Second)
	for srv.reviewsReader.Status().LastErr == "" && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := srv.reviewsReader.Status().LastErr; got != "no SLACK_BOT_TOKEN" {
		t.Fatalf("last error %q", got)
	}
	if _, err := plannedAuthors(t, srv, time.Now()); err == nil {
		t.Fatal("planned without a token")
	}
}
