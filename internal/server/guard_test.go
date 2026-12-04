package server

import (
	"fmt"
	"html/template"
	"strings"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/nag"
)

// The over-target guard on /nag and in the admin's digest. In acme/catalog carol has reviewed 20 of
// the last 28 days' 23 units (target 11.5, so over 1.5×) and dave 3, and dave is at today's cap: nobody can take
// catalog#10 or catalog#11. /nag holds them back as "nobody has room today" with both causes (not "everyone
// qualified is over target", which only one of two is), the admin's digest lists them with the same reason, and
// nobody else is told.
func TestOverTargetOnNagAndAdminDigest(t *testing.T) {
	st := liveSettings()
	st.Mode, st.AdminLogin = nag.Digest, "elm-b"
	s, _ := bootedServer(t, st)
	ts := &textSlack{}
	s.dm, s.publicURL = ts, "https://reviews.example.com"
	for _, l := range []string{"elm-b", "carol", "dave"} {
		s.store.SetSlackMapping(l, "U-"+l, "America/New_York")
	}
	var hist []db.StatsPR
	for i := 0; i < 23; i++ {
		who := "carol"
		if i >= 20 {
			who = "dave"
		}
		hist = append(hist, db.StatsPR{Repo: "acme/catalog", Number: 100 + i, Author: "alice", AuthorKind: "human", CreatedAt: "2026-10-19T12:00:00Z",
			ReadyAt: "2026-10-19T12:00:00Z", MergedAt: "2026-10-20T12:00:00Z", MergeKnown: true, Lines: 50, SizeLines: 50, Source: "seed",
			Reviews: []db.StatsReview{{Key: fmt.Sprintf("r%d", i), Reviewer: who, ReviewerKind: "human", State: "APPROVED", SubmittedAt: "2026-10-20T10:00:00Z"}}})
	}
	if err := s.store.UpsertStatsPRs(hist); err != nil {
		t.Fatal(err)
	}
	var rows []db.NagPlanRow
	for _, mode := range []string{"shadow", "digest"} {
		for i := 0; i < nag.RoutedCap; i++ {
			rows = append(rows, db.NagPlanRow{RunID: "r", At: "2026-11-03T14:00:00Z", Day: "2026-11-03", Mode: mode, Recipient: "dave",
				Repo: "acme/catalog", Number: 900 + i, Court: "reviewer", Role: "routed", WouldSend: true})
		}
	}
	if err := s.store.InsertNagPlan(rows); err != nil {
		t.Fatal(err)
	}

	d, html := nagPageAt(t, s, tuesday2pm)
	held := map[string]string{}
	for _, h := range d.HeldBack {
		held[h.PR] = h.Status + ": " + h.Why
	}
	// The honest reason: dave is at today's cap and carol over target, so nobody has room today, not
	// "everyone qualified is over target".
	for _, pr := range []string{"catalog#10", "catalog#11"} {
		if held[pr] != "nobody has room today: at today's cap: dave; over target: carol" {
			t.Fatalf("%s held back as %q (all: %v)", pr, held[pr], held)
		}
	}
	if !strings.Contains(html, `id="held-back"`) || !strings.Contains(html, "<td>nobody has room today</td>") ||
		strings.Contains(html, "everyone qualified is over target") {
		t.Fatal("/nag doesn't show the held-back batches honestly")
	}
	for _, n := range d.Nags {
		if n.Login == "carol" || n.Login == "dave" {
			t.Fatalf("%s would be DMed: %s", n.Login, n.Text)
		}
	}

	s.tmpl = template.Must(template.New("").ParseFS(templatesFS, "templates/me.html"))
	ny, _ := time.LoadLocation("America/New_York")
	at := time.Date(2026, 11, 3, 17, 10, 0, 0, ny) // the admin digest's hour
	s.fullSyncOK = at
	s.store.SetSyncState("acme/catalog", at.UTC().Format(time.RFC3339))
	s.nagTick(at)
	if len(ts.to) != 1 || ts.to[0] != "U-elm-b" ||
		!strings.Contains(ts.text[0], "\nHeld back: 2 batches · https://reviews.example.com/nag#held-back\n• catalog#10, waiting ") ||
		!strings.Contains(ts.text[0], ": nobody has room today (at today's cap: dave; over target: carol)\n") ||
		strings.Contains(ts.text[0], "everyone qualified is over target") {
		t.Fatalf("admin digest to %v:\n%v", ts.to, ts.text)
	}
}

// The "open too long" line is a neutral fact with no ask, word for word in the DM and on /nag, and
// it still covers every PR open more than the threshold.
func TestOpenTooLongLineIsNeutral(t *testing.T) {
	const line = "These PRs have been open for more than 7 days."
	s, _ := bootedServer(t, liveSettings())
	d, html := nagPageAt(t, s, tuesday2pm)
	told := 0
	for _, n := range d.Nags {
		if strings.Contains(n.Text, "*"+line+"*\n") {
			told++
		}
	}
	if told != 2 || !strings.Contains(html, line) || strings.Contains(html, "lease close") {
		t.Fatalf("/nag: %d DMs with the line\n%s", told, html)
	}
	st := liveSettings()
	s2, _ := bootedServer(t, st)
	ts := &textSlack{}
	s2.dm, s2.adminToken, s2.publicURL = ts, "secret", "https://reviews.example.com"
	s2.fullSyncOK = tuesday2pm
	s2.store.SetSyncState("acme/catalog", "2026-11-03T21:59:00Z")
	afternoon(s2)
	if len(ts.text) != 2 {
		t.Fatalf("live DMs: %v", ts.text)
	}
	for _, text := range ts.text {
		if !strings.Contains(text, "*"+line+"*\n• ") || strings.Contains(text, "lease close") {
			t.Fatalf("live DM:\n%s", text)
		}
	}
}
