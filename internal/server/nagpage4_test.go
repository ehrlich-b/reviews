package server

import (
	"strings"
	"testing"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/nag"
)

const starterBoosts = `[{"login":"Remy7","paths":["catalog/billing/**","catalog/payments/**","catalog/checkout/**","connect/web/src/billing/**","connect/web/src/admin/pricing/**","cms/billing/**"],"weight":0.5}]`

// NAG_BOOSTS that can't be read sets the boosts aside, all of them: logged, shown on /nag, and routing goes on
// without them. Good boosts are listed on /nag and reach the router.
func TestNagBoostsFailClosed(t *testing.T) {
	s, _ := bootedServer(t, liveSettings())
	s.setBoosts(`[{"login":"Remy7","paths":["catalog/billing/**"],"weight":0.5},`)
	if s.nagBoosts != nil || s.nagBoostsErr == "" {
		t.Fatalf("boosts %+v err %q", s.nagBoosts, s.nagBoostsErr)
	}
	d, html := nagPageAt(t, s, tuesday2pm)
	if !strings.Contains(html, "NAG_BOOSTS can't be read, so routing uses no boosts") || len(d.Boosts) != 0 || len(d.Nags) == 0 {
		t.Fatalf("page with bad boosts: boosts %+v, %d nags", d.Boosts, len(d.Nags))
	}
	p, _, err := s.planner(tuesday2pm, nag.Shadow, false, nil)
	if err != nil || p.Router.Boosts != nil {
		t.Fatalf("router boosts %+v %v", p.Router.Boosts, err)
	}

	s.setBoosts(starterBoosts)
	d, html = nagPageAt(t, s, tuesday2pm)
	if s.nagBoostsErr != "" || len(d.Boosts) != 1 || d.Boosts[0].Login != "Remy7" || !strings.Contains(html, "catalog/payments/**") {
		t.Fatalf("page with the starter boosts: %+v", d.Boosts)
	}
	p, _, _ = s.planner(tuesday2pm, nag.Shadow, false, nil)
	if len(p.Router.Boosts) != 1 {
		t.Fatal("the router has no boosts")
	}
}

// "Thursday's first digest (clean start)": two days of shadow listings that nobody received make the shadow page
// re-route bob's review, but the first live tick counts misses only from sent rows, so the clean-start view tells
// bob, with no moved-on line.
func TestNagPageCleanStart(t *testing.T) {
	st := liveSettings()
	st.Mode = nag.Shadow
	s, _ := bootedServer(t, st)
	requestBob(t, s)
	s.fullSyncOK = tuesday2pm
	s.store.SetSyncState("acme/catalog", "2026-11-05T21:59:00Z")
	afternoonOn(s, 3)
	afternoonOn(s, 4)
	at := tuesday2pm.AddDate(0, 0, 2) // Thursday 11/05, 14:00 New York
	s.store.SetSyncState("acme/catalog", at.UTC().Format("2006-01-02T15:04:05Z"))
	d, html := nagPageAt(t, s, at)
	shadowTellsBob := false
	for _, n := range d.Nags {
		shadowTellsBob = shadowTellsBob || (n.Login == "bob" && strings.Contains(n.Text, "assigned to you today"))
	}
	if shadowTellsBob {
		t.Fatalf("the shadow plan still tells bob after two would-have digests: %+v", d.Nags)
	}
	var bob *nagDM
	for i, n := range d.Clean.DMs {
		if n.Login == "bob" {
			bob = &d.Clean.DMs[i]
		}
		if strings.Contains(n.Text, "moved on") || strings.Contains(n.Text, "re-routed") {
			t.Fatalf("clean start has a miss: %+v", n)
		}
	}
	if bob == nil || !strings.Contains(bob.Text, "*Reviews assigned to you today: 1*\n• catalog#10 (S) old PR (open ") ||
		strings.Contains(bob.Text, "previous days") || !strings.Contains(html, "Thursday's first digest (clean start)") {
		t.Fatalf("clean start %+v", d.Clean)
	}
}

// /nag's Groups table shows each group's size: lines without generated files, the bucket and its units.
func TestNagPageGroupSizes(t *testing.T) {
	s, _ := bootedServer(t, liveSettings())
	tk := "ABC-9"
	for i, n := range []int{10, 11} {
		facts := `{"author":"alice","author_kind":"human","created_at":"2026-10-01T00:00:00Z","requested":["bob"]}`
		if err := s.store.UpsertPR(&db.PullRequest{Repo: "acme/catalog", Number: n, Title: "[ABC-9] part", Author: "alice", URL: "http://x",
			TriageBucket: "needs_review", CreatedAt: "2026-10-01T00:00:00Z", UpdatedAt: "2026-10-28T00:00:00Z",
			SyncedAt: "2026-11-03T18:59:00Z", Facts: &facts, TicketKey: &tk}); err != nil {
			t.Fatal(err)
		}
		if err := s.store.UpsertStatsPRs([]db.StatsPR{{Repo: "acme/catalog", Number: n, Author: "alice", AuthorKind: "human",
			CreatedAt: "2026-10-01T00:00:00Z", ReadyAt: "2026-10-01T00:00:00Z", Lines: 5000, SizeLines: 150 * (i + 1), Source: "seed"}}); err != nil {
			t.Fatal(err)
		}
	}
	d, html := nagPageAt(t, s, tuesday2pm)
	if len(d.Groups) != 1 || d.Groups[0].Size != "M" || d.Groups[0].Lines != 450 || d.Groups[0].Units != 2 {
		t.Fatalf("groups %+v", d.Groups)
	}
	if !strings.Contains(html, "<td>M</td><td class=\"n\">450</td><td class=\"n\">2</td>") {
		t.Fatal("size not on the page")
	}
	for _, label := range []string{"done 28d (units)", "authored 28d (units)", "units</span></div>"} {
		if !strings.Contains(html, label) {
			t.Fatalf("/nag doesn't say %q", label)
		}
	}
	bob := ""
	for _, n := range d.Nags {
		if n.Login == "bob" {
			bob = n.Text
		}
	}
	if !strings.Contains(bob, "• ABC-9 (M): catalog#10, catalog#11") {
		t.Fatalf("bob's DM:\n%s", bob)
	}
}
