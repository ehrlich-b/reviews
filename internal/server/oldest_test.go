package server

import (
	"bytes"
	"fmt"
	"html/template"
	"strings"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/nag"
)

// In live the admin (never routed) gets the daily digest too: what went out, every held-back batch with
// its honest reason, and the 30-day line. The guard fixture: carol over 1.5× her target, dave at today's cap, so
// catalog#10 and catalog#11 wait because nobody has room today.
func TestLiveAdminDigestListsHeldBack(t *testing.T) {
	st := liveSettings()
	st.AdminLogin = "elm-b"
	st.Allowlist = map[string]bool{"carol": true, "dave": true}
	s, _ := bootedServer(t, st)
	ts := &textSlack{}
	s.dm, s.publicURL = ts, "https://reviews.example.com"
	s.nagReread = func([]nag.Entry) (map[string]bool, error) { return map[string]bool{}, nil }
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
	for i := 0; i < nag.RoutedCap; i++ {
		rows = append(rows, db.NagPlanRow{RunID: "r", At: "2026-11-03T14:00:00Z", Day: "2026-11-03", Mode: "live", Recipient: "dave",
			Repo: "acme/catalog", Number: 900 + i, Court: "reviewer", Role: "routed", WouldSend: true})
	}
	if err := s.store.InsertNagPlan(rows); err != nil {
		t.Fatal(err)
	}
	if err := s.store.MarkNagSent("2026-11-03", "dave"); err != nil {
		t.Fatal(err)
	}
	s.tmpl = template.Must(template.New("").ParseFS(templatesFS, "templates/me.html"))
	ny, _ := time.LoadLocation("America/New_York")
	at := time.Date(2026, 11, 3, 17, 10, 0, 0, ny)
	s.fullSyncOK = at
	s.store.SetSyncState("acme/catalog", at.UTC().Format(time.RFC3339))
	s.nagTick(at)
	var admin string
	for i, to := range ts.to {
		if to == "U-elm-b" {
			admin = ts.text[i]
		}
	}
	if !strings.HasPrefix(admin, "reviews nag (live): 1 people told in the last 24 hours.\n") || !strings.Contains(admin, "\ndave:\n") ||
		!strings.Contains(admin, "\nHeld back: 2 batches · https://reviews.example.com/nag#held-back\n• catalog#10, waiting ") ||
		!strings.Contains(admin, ": nobody has room today (at today's cap: dave; over target: carol)\n") ||
		!strings.Contains(admin, "\nOlder than 30 days: ") || strings.Contains(admin, "everyone qualified is over target") {
		t.Fatalf("live admin digest (sent to %v):\n%s", ts.to, admin)
	}
}

// /nag shows "held for older work: <batch>" for each person an older batch holds, and who is away until when.
func TestNagPageShowsHeldForOlderWork(t *testing.T) {
	tmpl := template.Must(template.New("").Funcs(template.FuncMap{"join": strings.Join}).ParseFS(templatesFS, "templates/nag.html"))
	d := &nagPageData{HeldFor: []nagHeldFor{{Login: "bea", Batch: "ABC-6234"}}, Away: []nagAway{{Login: "cy", From: "now", Until: "Fri Nov 20"}},
		HeldBack: []nagHeld{{PR: "agora#815", Status: "nobody has room today", Why: "at today's cap: 12; over target: chet, sela"}}}
	var b bytes.Buffer
	if err := tmpl.ExecuteTemplate(&b, "nag", d); err != nil {
		t.Fatal(err)
	}
	html := b.String()
	for _, want := range []string{`id="held-for-older"`, `<td class="mono">bea</td><td class="mono">held for older work: ABC-6234</td>`,
		`<td class="mono">cy</td><td>now</td><td>Fri Nov 20</td>`, `<td>nobody has room today</td><td>at today&#39;s cap: 12; over target: chet, sela</td>`} {
		if !strings.Contains(html, want) {
			t.Fatalf("/nag lacks %s", want)
		}
	}
	if s, d := heldStatus("nobody has room today (at today's cap: 12; over target: chet, sela)"); s != "nobody has room today" ||
		d != "at today's cap: 12; over target: chet, sela" {
		t.Fatalf("heldStatus %q %q", s, d)
	}
	if s, d := heldStatus("everyone qualified is over target: chet, sela"); s != "everyone qualified is over target" || d != "chet, sela" {
		t.Fatalf("heldStatus %q %q", s, d)
	}
}
