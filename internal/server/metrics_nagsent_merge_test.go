package server

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/nag"
	"github.com/ehrlich-b/reviews/internal/stats"
)

// The SLA split sees the router's picks: a PR the stack rule gives an earlier reviewer, or teammates
// first gives a teammate, is due-today before its recipient's slot and nagged once their live DM carried it. Neither
// is ever held or unplanned, and the "earlier reviewer: …" or "teammate (…)" text in the why changes no status (the
// split reads Suppressed, never the why).
func TestSLASplitSeesStackAndTeammatePicks(t *testing.T) {
	ny := nyLoc()
	morning := time.Date(2026, 11, 3, 9, 0, 0, 0, ny) // Tuesday, before every 13:00-17:00 slot
	status := func(t *testing.T, s *Server, now time.Time, pk string, ready time.Time) slaKey {
		t.Helper()
		s.slaPlan = nil
		plan, err := s.store.ListNagPlan(now.Add(-nagSentLookback).UTC().Format(time.RFC3339))
		if err != nil {
			t.Fatal(err)
		}
		repo, num, _ := strings.Cut(pk, "#")
		var n int
		fmt.Sscan(num, &n)
		by, err := s.slaNagStatus(now, []stats.Waiting{{Repo: repo, Number: n, Ready: ready}}, plan)
		if err != nil || len(by) != 1 {
			t.Fatalf("status: %v %v", by, err)
		}
		return by[0].slaKey
	}
	sentTo := func(t *testing.T, s *Server, pk string) string {
		t.Helper()
		rows, _ := s.store.ListNagPlan("")
		for _, r := range rows {
			if liveSent(r) && r.Court == "reviewer" && fmt.Sprintf("%s#%d", r.Repo, r.Number) == pk {
				return r.Recipient
			}
		}
		return ""
	}
	check := func(t *testing.T, s *Server, pk, want, whyHas string, ready time.Time) {
		t.Helper()
		people, _ := s.nagPeople()
		p, prs, err := s.planner(morning, nag.Live, false, people)
		if err != nil {
			t.Fatal(err)
		}
		var e nag.Entry
		for _, x := range p.Plan(prs) {
			if x.Court == "reviewer" && x.PRKey() == pk {
				e = x
			}
		}
		if e.Recipient != want || !strings.Contains(e.Why, whyHas) {
			t.Fatalf("%s planned to %q (why %q), want %s with %q", pk, e.Recipient, e.Why, want, whyHas)
		}
		s.fullSyncOK = morning
		if k := status(t, s, morning, pk, ready); k != (slaKey{slaDueToday, ""}) {
			t.Errorf("before %s's slot: %v, want due-today", want, k)
		}
		for m := 13 * 60; m < 17*60; m += 5 { // every send slot passes, the sync fresh throughout
			at := time.Date(2026, 11, 3, m/60, m%60, 0, 0, ny)
			s.fullSyncOK = at
			s.store.SetSyncState("acme/catalog", at.UTC().Format(time.RFC3339))
			s.nagTick(at)
		}
		if got := sentTo(t, s, pk); got != want {
			t.Fatalf("live DM carried %s to %q, want %s (last tick %+v)", pk, got, want, s.nagLast)
		}
		evening := time.Date(2026, 11, 3, 18, 0, 0, 0, ny)
		if k := status(t, s, evening, pk, ready); k != (slaKey{slaNagged, ""}) {
			t.Errorf("after %s's DM: %v, want nagged", want, k)
		}
	}

	t.Run("earlier stack reviewer", func(t *testing.T) {
		s := stackServer(t, "[ABC-7001]")
		s.dm = &fakeSlack{}
		s.nagSettings.Allowlist = map[string]bool{"xavier": true, "yara": true, "zane": true}
		s.nagReread = func([]nag.Entry) (map[string]bool, error) { return map[string]bool{}, nil }
		s.store.SetSyncState("acme/catalog", morning.UTC().Format(time.RFC3339))
		check(t, s, "acme/catalog#61", "xavier", "earlier reviewer: approved catalog#60", time.Date(2026, 10, 26, 9, 0, 0, 0, time.UTC))
	})

	t.Run("teammate", func(t *testing.T) {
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
		s.nagSettings.Allowlist = map[string]bool{"alice": true, "bob": true, "carol": true, "dave": true}
		check(t, s, "acme/catalog#10", "carol", "teammate (Red Team)", time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
	})
}
