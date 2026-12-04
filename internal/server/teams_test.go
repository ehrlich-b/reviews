package server

import (
	"fmt"
	"testing"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/nag"
)

// Teammates first reads the admin roster each plan, from the database the admin keeps on /admin, and NAG_TEAMS_OFF
// leaves a team out. In acme/catalog dave has reviewed 3 and carol 4, so dave owes more; carol is on
// alice's team. catalog#10 (alice's) goes to carol, and bob's catalog#11 (no team) to dave; with the team off, catalog#10
// goes to dave, as before.
func TestTeammatesFirstReadsTheRoster(t *testing.T) {
	s, _ := bootedServer(t, liveSettings())
	var hist []db.StatsPR
	for i := 0; i < 7; i++ {
		who := "carol"
		if i >= 4 {
			who = "dave"
		}
		hist = append(hist, db.StatsPR{Repo: "acme/catalog", Number: 100 + i, Author: "zed", AuthorKind: "human", CreatedAt: "2026-10-19T12:00:00Z",
			ReadyAt: "2026-10-19T12:00:00Z", MergedAt: "2026-10-20T12:00:00Z", MergeKnown: true, Lines: 50, SizeLines: 50, Source: "seed",
			Reviews: []db.StatsReview{{Key: fmt.Sprintf("r%d", i), Reviewer: who, ReviewerKind: "human", State: "APPROVED", SubmittedAt: "2026-10-20T10:00:00Z"}}})
	}
	if err := s.store.UpsertStatsPRs(hist); err != nil {
		t.Fatal(err)
	}
	for _, l := range []string{"carol", "dave"} {
		s.store.SetSlackMapping(l, "U-"+l, "America/New_York")
	}
	s.store.CreateTeam("Red Team")
	s.store.AddTeamMembership("Red Team", "alice")
	s.store.AddTeamMembership("Red Team", "carol")
	route := func() map[int]string {
		people, _ := s.nagPeople()
		p, prs, err := s.planner(tuesday2pm, nag.Shadow, false, people)
		if err != nil {
			t.Fatal(err)
		}
		got := map[int]string{}
		for _, e := range p.Plan(prs) {
			if e.Court == "reviewer" {
				got[e.Number] = e.Recipient
			}
		}
		return got
	}
	if got := route(); got[10] != "carol" || got[11] != "dave" {
		t.Fatalf("roster on: %v, want catalog#10 to carol (alice's teammate), catalog#11 to dave", got)
	}
	s.nagSettings.TeamsOff = nag.ParseTeamsOff("red team")
	if got := route(); got[10] != "dave" {
		t.Fatalf("Red Team off: %v, want catalog#10 to dave, as before", got)
	}
}
