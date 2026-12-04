package server

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/nag"
	"github.com/ehrlich-b/reviews/internal/stats"
)

func tAt(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

// sentFixture is two of alice's live DMs (Mon 11/16 and Tue 11/17, 1 PM in New York) and rows that must never count:
// a shadow row flagged sent (MarkNagSent flags a day's would-send rows whatever their mode), a redirect DM, a live
// would-send row whose DM never went (not allowlisted), a line past the DM's five, a moved-on line and an escalation.
func sentFixture() []db.NagPlanRow {
	row := func(at, day, mode, who, repo string, n int, court, role string, would, sent bool, sup string) db.NagPlanRow {
		return db.NagPlanRow{RunID: at, At: at, Day: day, Mode: mode, Recipient: who, Repo: repo, Number: n, Court: court, Role: role,
			Reason: "x", WouldSend: would, Sent: sent, SuppressedBy: sup}
	}
	mon, tue := "2026-11-16T18:00:00Z", "2026-11-17T18:00:00Z"
	return []db.NagPlanRow{
		row(mon, "2026-11-16", "live", "alice", "acme/catalog", 1, "reviewer", "routed", true, true, ""),
		row(mon, "2026-11-16", "live", "alice", "acme/catalog", 4, "reviewer", "routed", true, true, ""),
		row(mon, "2026-11-16", "live", "alice", "acme/catalog", 5, "reviewer", "routed", true, true, ""),
		row(mon, "2026-11-16", "live", "alice", "acme/catalog", 3, "asked", "asked", true, true, ""),
		row(mon, "2026-11-16", "live", "alice", "acme/catalog", 9, "author", "open-too-long", true, true, ""),
		row(mon, "2026-11-16", "live", "alice", "acme/catalog", 8, "reviewer", "routed", false, false, "over-5"),
		row(mon, "2026-11-16", "live", "alice", "acme/catalog", 7, "moved", "moved-on", true, true, ""),
		row(mon, "2026-11-16", "live", "admin", "acme/catalog", 7, "escalation", "escalation", true, true, ""),
		row(tue, "2026-11-17", "live", "alice", "acme/catalog", 1, "reviewer", "routed", true, true, ""),
		row(tue, "2026-11-17", "live", "alice", "acme/catalog", 2, "reviewer", "routed", true, true, ""),
		// Never a live DM:
		row("2026-11-16T14:00:00Z", "2026-11-16", "shadow", "carol", "acme/catalog", 1, "reviewer", "routed", true, true, ""),
		row("2026-11-16T14:00:00Z", "2026-11-16", "redirect", "dave", "acme/catalog", 2, "reviewer", "routed", true, true, ""),
		row("2026-11-16T14:00:00Z", "2026-11-16", "redirect", "dave", "acme/catalog", 9, "author", "open-too-long", true, true, ""),
		row(mon, "2026-11-16", "live", "erin", "acme/catalog", 2, "reviewer", "routed", true, false, ""),
	}
}

func sentFates() map[string]nag.PRFate {
	return map[string]nag.PRFate{
		// alice approves #1 after Tuesday's DM: Monday's line is missed, Tuesday's acted.
		"acme/catalog#1": {Author: "zed", Reviews: []nag.Review{{Login: "alice", State: "APPROVED", At: tAt("2026-11-17T20:00:00Z")}}},
		// alice acks #2 on Tuesday.
		"acme/catalog#2": {Author: "zed", Acked: map[string]time.Time{"alice": tAt("2026-11-17T19:00:00Z")}},
		// alice declines the ask on #3 on Monday.
		"acme/catalog#3": {Author: "zed", Declined: map[string]time.Time{"alice": tAt("2026-11-16T20:00:00Z")}},
		// #4: nobody does anything; it's still open on Tuesday, so it's on Tuesday's previous-days list with no row.
		"acme/catalog#4": {Author: "zed"},
		// #5: bob approves it first, Tuesday morning: it left alice's lists before Tuesday's DM.
		"acme/catalog#5": {Author: "zed", Reviews: []nag.Review{{Login: "bob", State: "APPROVED", At: tAt("2026-11-17T12:00:00Z")}}},
		"acme/catalog#9": {Author: "alice"},
	}
}

func TestNagSentRolesAndOutcomes(t *testing.T) {
	now := tAt("2026-11-17T23:00:00Z") // still Tuesday in New York
	r := buildNagSent(sentFixture(), func(pk string) string { return pk }, sentFates(), now, nil)
	var b strings.Builder
	writeNagSentMetrics(&b, r, now)
	m := parseSeries(t, b.String())
	want := map[string]float64{
		// Only alice's two live DMs: not shadow's flagged row, the redirect DM, erin's unsent row or the escalation.
		`reviews_nag_sent_dms{days="1"}`: 1, `reviews_nag_sent_dms{days="7"}`: 2, `reviews_nag_sent_dms{days="30"}`: 2,
		`reviews_nag_sent_people{days="1"}`: 1, `reviews_nag_sent_people{days="30"}`: 1,
		// Monday: #1, #4, #5 assigned; Tuesday: #2 assigned, #1 previous (listed Monday, no review since), #4 previous
		// from history (no row Tuesday; open, approved by nobody), #5 not (bob approved it first).
		`reviews_nag_sent_prs{role="assigned",days="30"}`: 4, `reviews_nag_sent_prs{role="assigned",days="1"}`: 1,
		`reviews_nag_sent_prs{role="previous",days="30"}`: 2, `reviews_nag_sent_prs{role="previous",days="1"}`: 2,
		`reviews_nag_sent_prs{role="asked",days="30"}`: 1, `reviews_nag_sent_prs{role="asked",days="1"}`: 0,
		`reviews_nag_sent_prs{role="author",days="30"}`: 1, `reviews_nag_sent_prs{role="author",days="1"}`: 0,
		// Monday's lines: #1 missed, #4 missed, #5 left, #3 (asked) declined. Tuesday's: #1 acted, #2 acked, #4 open.
		`reviews_nag_sent_outcome_prs{outcome="acted",days="30"}`: 1, `reviews_nag_sent_outcome_prs{outcome="acked",days="30"}`: 1,
		`reviews_nag_sent_outcome_prs{outcome="declined",days="30"}`: 1, `reviews_nag_sent_outcome_prs{outcome="missed",days="30"}`: 2,
		`reviews_nag_sent_outcome_prs{outcome="left",days="30"}`: 1, `reviews_nag_sent_outcome_prs{outcome="open",days="30"}`: 1,
		`reviews_nag_sent_outcome_prs{outcome="acted",days="1"}`: 1, `reviews_nag_sent_outcome_prs{outcome="acked",days="1"}`: 1,
		`reviews_nag_sent_outcome_prs{outcome="missed",days="1"}`: 0, `reviews_nag_sent_outcome_prs{outcome="open",days="1"}`: 1,
	}
	for k, v := range want {
		if got, ok := m[k]; !ok || got != v {
			t.Errorf("%s = %v (present %v), want %v", k, got, ok, v)
		}
	}
	if t.Failed() {
		t.Log("\n" + b.String())
	}
}

// Shadow and redirect sends never count, whatever their sent flag; nor does a live row no DM carried.
func TestNagSentNeverShadowOrRedirect(t *testing.T) {
	now := tAt("2026-11-17T23:00:00Z")
	var rows []db.NagPlanRow
	for _, r := range sentFixture() {
		if r.Mode != "live" || !r.Sent {
			rows = append(rows, r)
		}
	}
	r := buildNagSent(rows, func(pk string) string { return pk }, sentFates(), now, nil)
	if len(r.DMs) != 0 || len(r.Lines) != 0 {
		t.Fatalf("counted %d DMs and %d lines from shadow, redirect and unsent rows: %+v", len(r.DMs), len(r.Lines), r)
	}
}

// The previous-days list stops at the DM's five lines: the rest is "and N more on your page".
func TestNagSentPreviousCappedAtFive(t *testing.T) {
	var rows []db.NagPlanRow
	fate := map[string]nag.PRFate{}
	for n := 1; n <= 7; n++ {
		rows = append(rows, db.NagPlanRow{At: "2026-11-16T18:00:00Z", Day: "2026-11-16", Mode: "live", Recipient: "alice",
			Repo: "acme/catalog", Number: n, Court: "reviewer", Role: "routed", WouldSend: true, Sent: true})
		fate["acme/catalog#"+string(rune('0'+n))] = nag.PRFate{Author: "zed"}
	}
	rows = append(rows, db.NagPlanRow{At: "2026-11-17T18:00:00Z", Day: "2026-11-17", Mode: "live", Recipient: "alice",
		Repo: "acme/catalog", Number: 9, Court: "author", Role: "open-too-long", WouldSend: true, Sent: true})
	now := tAt("2026-11-17T23:00:00Z")
	r := buildNagSent(rows, func(pk string) string { return pk }, fate, now, nil)
	var tue *sentDM
	for i := range r.DMs {
		if r.DMs[i].Day == "2026-11-17" {
			tue = &r.DMs[i]
		}
	}
	if tue == nil || len(tue.PRs[sentPrevious]) != nag.MaxPRsPerDM {
		t.Fatalf("Tuesday's DM %+v: want %d previous-days lines", tue, nag.MaxPRsPerDM)
	}
}

// slaFixture is scoutServerReviewed's seven ABC-6202 PRs (all in scout-dev's live DM at 18:55Z Mon 11/16) plus one PR of each kind
// the nag leaves alone, and the waiting set over all of them.
func slaFixture(t *testing.T) (*Server, []stats.Waiting) {
	t.Helper()
	s := scoutServerReviewed(t, false)
	s.dm = &fakeSlack{}
	s.fullSyncOK = scoutAt.Add(-4 * time.Minute)
	ready := tAt("2026-10-28T15:00:00Z")
	var w []stats.Waiting
	for _, n := range []int{820, 821} {
		w = append(w, stats.Waiting{Repo: "acme/agora", Number: n, Ready: ready})
	}
	for _, n := range []int{2116, 2117} {
		w = append(w, stats.Waiting{Repo: "acme/connect", Number: n, Ready: ready})
	}
	for _, n := range []int{2326, 2327, 2328} {
		w = append(w, stats.Waiting{Repo: "acme/catalog", Number: n, Ready: ready})
	}
	put := func(n int, f *nag.Facts, draft bool) {
		var facts *string
		if f != nil {
			b, _ := json.Marshal(f)
			v := string(b)
			facts = &v
		}
		if err := s.store.UpsertPR(&db.PullRequest{Repo: "acme/catalog", Number: n, Title: "x", Author: "stan-hale",
			URL: fmt.Sprintf("https://github.com/acme/catalog/pull/%d", n), TriageBucket: "needs_review", CreatedAt: "2026-10-28T15:00:00Z",
			UpdatedAt: "2026-10-28T15:00:00Z", SyncedAt: "2026-11-16T20:31:00Z", Facts: facts, Draft: draft}); err != nil {
			t.Fatal(err)
		}
		w = append(w, stats.Waiting{Repo: "acme/catalog", Number: n, Ready: ready})
	}
	base := nag.Facts{Author: "stan-hale", AuthorKind: "human", CreatedAt: ready, LastCommitAt: ready}
	put(3001, nil, false)  // open, no facts
	put(3002, &base, true) // a draft, as the nag's facts have it
	cr := base
	cr.Reviews = []nag.Review{{Login: "nico", State: "CHANGES_REQUESTED", At: ready.Add(time.Hour)}}
	put(3003, &cr, false)                                                    // changes requested, no push since: the author's move
	w = append(w, stats.Waiting{Repo: "acme/bolt", Number: 1, Ready: ready}, // not a policy repo
		stats.Waiting{Repo: "acme/catalog", Number: 9999, Ready: ready}) // not in the sync's open list
	return s, w
}

func slaSplit(t *testing.T, s *Server, w []stats.Waiting) map[string]float64 {
	t.Helper()
	s.slaPlan = nil
	plan, err := s.store.ListNagPlan(scoutAt.Add(-nagSentLookback).UTC().Format(time.RFC3339))
	if err != nil {
		t.Fatal(err)
	}
	split, err := s.slaNagSplit(scoutAt, w, plan)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	writeSLANagMetrics(&b, split)
	m := parseSeries(t, b.String())
	if got := sumOf(m, "reviews_sla_waiting_nag_prs"); got != float64(len(w)) {
		t.Fatalf("split sums to %v, want %d\n%s", got, len(w), b.String())
	}
	return m
}

func TestSLASplitStatuses(t *testing.T) {
	s, w := slaFixture(t)
	m := slaSplit(t, s, w)
	want := map[string]float64{
		`reviews_sla_waiting_nag_prs{status="nagged"}`:                           7,
		`reviews_sla_waiting_nag_prs{status="outside",reason="not-policy-repo"}`: 1,
		`reviews_sla_waiting_nag_prs{status="outside",reason="not-open"}`:        1,
		`reviews_sla_waiting_nag_prs{status="outside",reason="no-facts"}`:        1,
		`reviews_sla_waiting_nag_prs{status="outside",reason="draft"}`:           1,
		`reviews_sla_waiting_nag_prs{status="author-court"}`:                     1,
		`reviews_sla_waiting_nag_prs{status="due-today"}`:                        0,
		`reviews_sla_waiting_nag_prs{status="due-next"}`:                         0,
	}
	for k, v := range want {
		if got, ok := m[k]; !ok || got != v {
			t.Errorf("%s = %v (present %v), want %v", k, got, ok, v)
		}
	}
}

// A shadow or redirect send is never "nagged", even flagged sent.
func TestSLASplitNeverShadowOrRedirect(t *testing.T) {
	for _, mode := range []string{"shadow", "redirect"} {
		s, w := slaFixture(t)
		if _, err := s.store.DB().Exec(`UPDATE nag_plan SET mode = ?`, mode); err != nil {
			t.Fatal(err)
		}
		m := slaSplit(t, s, w)
		if n := m[`reviews_sla_waiting_nag_prs{status="nagged"}`]; n != 0 {
			t.Errorf("%s: %v nagged", mode, n)
		}
	}
}

// Under the #reviews gate: never posted, or first posted before NAG_REVIEWS_SINCE, is outside.
func TestSLASplitPostedGate(t *testing.T) {
	s, w := slaFixture(t)
	if _, err := s.store.DB().Exec(`DELETE FROM nag_plan`); err != nil {
		t.Fatal(err)
	}
	pf := filepath.Join(t.TempDir(), "posted.txt")
	if err := os.WriteFile(pf, []byte("acme/catalog#2328 2026-11-01T15:00:00Z\nacme/catalog#2327 2026-11-10T15:00:00Z\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s.posted = &postedGate{path: pf, since: time.Date(2026, 11, 3, 0, 0, 0, 0, nag.Location("")), store: s.store}
	m := slaSplit(t, s, w)
	want := map[string]float64{
		`reviews_sla_waiting_nag_prs{status="nagged"}`:                               0,
		`reviews_sla_waiting_nag_prs{status="outside",reason="posted-before-since"}`: 1, // catalog#2328
		`reviews_sla_waiting_nag_prs{status="outside",reason="not-posted"}`:          7, // the five others, 3002 and 3003 (3001 has no facts: outside, no-facts, first)
	}
	for k, v := range want {
		if got, ok := m[k]; !ok || got != v {
			t.Errorf("%s = %v (present %v), want %v", k, got, ok, v)
		}
	}
	// catalog#2327 is posted and in the reviewer's court: the planner decides; whatever it says, it is one PR.
	if t.Failed() {
		var b strings.Builder
		for k, v := range m {
			fmt.Fprintf(&b, "%s %v\n", k, v)
		}
		t.Log("\n" + b.String())
	}
}

// Under prompt cadence a digest's or queue DM's lines past the five are flagged sent too (MarkNagSentRun marks the
// "and N more" rows, kind digest/queue): they were never in the DM's text, so they are neither listed nor nagged.
func TestNagSentNeverOverFive(t *testing.T) {
	at := "2026-11-17T15:10:00Z"
	rows := []db.NagPlanRow{
		{RunID: at, At: at, Day: "2026-11-17", Mode: "live", Recipient: "alice", Repo: "acme/catalog", Number: 1, Court: "reviewer",
			Role: "routed", WouldSend: true, Sent: true, Kind: "digest"},
		{RunID: at, At: at, Day: "2026-11-17", Mode: "live", Recipient: "alice", Repo: "acme/catalog", Number: 8, Court: "reviewer",
			Role: "routed", WouldSend: false, Sent: true, SuppressedBy: "over-5", Kind: "digest"},
	}
	r := buildNagSent(rows, func(pk string) string { return pk }, map[string]nag.PRFate{"acme/catalog#1": {Author: "zed"},
		"acme/catalog#8": {Author: "zed"}}, tAt("2026-11-17T23:00:00Z"), nil)
	if len(r.DMs) != 1 || len(r.DMs[0].PRs[sentAssigned]) != 1 || len(r.Lines) != 1 {
		t.Fatalf("an over-5 row counted: %+v", r)
	}
	for _, row := range rows {
		if row.SuppressedBy == "over-5" && liveSent(row) {
			t.Fatalf("liveSent(over-5 row) = true: it would read nagged in the SLA split")
		}
	}
}
