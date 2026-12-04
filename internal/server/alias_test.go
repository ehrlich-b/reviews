package server

import (
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/nag"
	"github.com/ehrlich-b/reviews/internal/stats"
)

// LOGIN_ALIASES makes one person of two logins in the nag too: the old login is never a separate reviewer in
// the router's history or pool, nor a separate author, and a review by the author's own alias doesn't count.
func TestNagCountsAliasesAsOnePerson(t *testing.T) {
	stats.SetAliases("old-login=new-login")
	t.Cleanup(func() { delete(stats.Aliases, "old-login") })
	at := time.Date(2026, 11, 2, 15, 0, 0, 0, time.UTC)

	f := nag.Facts{Author: "old-login", AuthorKind: "human",
		Reviews:   []nag.Review{{Login: "new-login", State: "COMMENTED", At: at}, {Login: "bob", State: "APPROVED", At: at}},
		Comments:  []nag.Activity{{Login: "old-login", At: at}},
		Requested: []string{"old-login", "bob", "bob"}}
	aliasFacts(&f)
	if f.Author != "new-login" || len(f.Reviews) != 1 || f.Reviews[0].Login != "bob" || len(f.Comments) != 0 ||
		len(f.Requested) != 1 || f.Requested[0] != "bob" {
		t.Fatalf("aliasFacts = %+v", f)
	}

	// A pool with the old login's history and the new login's: one person with the combined count.
	s, _ := bootedServer(t, nag.Settings{Mode: nag.Shadow, AdminLogin: "admin-login"})
	var open []nag.PlanPR
	for i, l := range []string{"old-login", "old-login", "new-login", "new-login", "new-login"} {
		open = append(open, nag.PlanPR{Repo: "acme/catalog", Number: 100 + i, Facts: nag.Facts{Author: "carol", AuthorKind: "human",
			CreatedAt: at, Reviews: []nag.Review{{Login: l, State: "APPROVED", At: at.Add(time.Hour)}}}})
	}
	now := at.Add(48 * time.Hour)
	history, err := s.routerHistory(now, open, nil)
	if err != nil {
		t.Fatal(err)
	}
	rt := nag.NewRouter(now, history)
	if rt.InPool("old-login") || !rt.InPool("new-login") || rt.Reviews["new-login"] != 5 {
		t.Fatalf("pool %v, reviews %v: want old-login's 2 and new-login's 3 reviews as new-login's 5", rt.Pool(), rt.Reviews)
	}

	// The old login's Slack mapping, away mark and listings are the person's; the old login is never a recipient.
	if err := s.store.SetSlackMapping("old-login", "U-old", "America/New_York"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.SetNagOptOut(db.NagOptOut{Login: "old-login", Kind: "away", Until: "2099-01-01T00:00:00Z", At: now.Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
	people, err := s.nagPeople()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := people["old-login"]; ok || people["new-login"].SlackID != "U-old" {
		t.Fatalf("people = %v: want old-login's mapping under new-login only", people)
	}
	p, _, err := s.planner(now, nag.Shadow, false, people)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Away("new-login") || p.Away("old-login") {
		t.Fatal("old-login's away mark should make new-login away")
	}
	got := aliasListings(map[string][]string{"acme/catalog#1|old-login": {"2026-11-03"}, "acme/catalog#1|new-login": {"2026-11-02", "2026-11-03"}})
	if len(got) != 1 || len(got["acme/catalog#1|new-login"]) != 2 {
		t.Fatalf("aliasListings = %v: want one key with days 11-02 and 11-03", got)
	}
}
