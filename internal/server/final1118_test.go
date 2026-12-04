package server

import (
	"fmt"
	reviewsync "github.com/ehrlich-b/reviews/internal/sync"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/stats"
)

// Team rotations combined with the general nag router. Each test here is named for the failure mode it pins.

// mergedStatsPR is a merged PR in stats_prs (open from created to merged), with approvals by who at reviewedAt.
func mergedStatsPR(repo string, n int, author, created, merged, reviewedAt string, who ...string) db.StatsPR {
	pr := db.StatsPR{Repo: repo, Number: n, Author: author, AuthorKind: "human", CreatedAt: created, ReadyAt: created,
		MergedAt: merged, MergeKnown: true, Lines: 50, SizeLines: 50, Source: "gitea"}
	for i, l := range who {
		pr.Reviews = append(pr.Reviews, db.StatsReview{Key: fmt.Sprintf("f%d-%d", n, i), Reviewer: l, ReviewerKind: "human",
			State: "APPROVED", SubmittedAt: reviewedAt})
	}
	return pr
}

// Stacks inside a rotation: the stack rule must see a stack in a repo outside NAG_POLICY_REPOS. mesh#71 is
// stacked on mesh#70 (merged, approved by delia-y); mesh#71 is posted in #team-sigma, so it goes to
// delia-y as the earlier layer's reviewer, with the DM's parenthetical, ahead of sven (least rotation
// work). Building stacks over the policy repos' refs only would send it to sven.
func TestRotationStackInANonPolicyRepoGoesToTheEarlierLayersReviewer(t *testing.T) {
	w := newSigmaWorld(t)
	if err := w.s.store.UpsertStatsPRs([]db.StatsPR{
		mergedStatsPR("acme/mesh", 70, "zed", "2026-10-28T12:00:00Z", "2026-11-02T20:00:00Z", "2026-11-02T18:00:00Z", "delia-y"),
		{Repo: "acme/mesh", Number: 71, Author: "zed", AuthorKind: "human", CreatedAt: "2026-10-29T12:00:00Z", ReadyAt: "2026-10-29T12:00:00Z", Lines: 50, SizeLines: 50, Source: "gitea"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.s.store.UpsertPRRefs([]db.PRRefs{
		{Repo: "acme/mesh", Number: 70, Head: "restore-1", Base: "main"},
		{Repo: "acme/mesh", Number: 71, Head: "restore-2", Base: "main", StackBase: "restore-1"}, // retargeted to main
	}); err != nil {
		t.Fatal(err)
	}
	w.pr("acme/mesh", 71, "zed", "Restore streams, layer two")
	w.post(teamPostAt, "acme/mesh", 71)
	_, es := w.plan()
	e := who(es)["acme/mesh#71"]
	if e.Recipient != "delia-y" || !strings.HasPrefix(e.Why, "earlier reviewer: approved mesh#70") ||
		e.Earlier != "you reviewed mesh#70 in this stack" || e.Rotation != "#team-sigma" {
		t.Fatalf("mesh#71 went to %q (%s; DM %q), want delia-y, who approved the layer below", e.Recipient, e.Why, e.Earlier)
	}
}

// A rotation batch's closed PRs: XYZ-77's mesh#80 merged (approved by mabel1); its echo#81 is posted in
// #team-sigma. mabel1 reviewed the batch before, so it's theirs ahead of the rotation's sven. The open batch
// is "XYZ-77@sigma" and the merged PR "XYZ-77"; the merged PR's reviews must still count.
func TestRotationBatchCountsItsMergedPRsReviewers(t *testing.T) {
	w := newSigmaWorld(t)
	pull := `{"number":12,"title":"[#80] XYZ-77: part a","body":"> Mirror of GitHub [acme/mesh#80](https://github.com/acme/mesh/pull/80) by @zed\n","user":{"login":"` + reviewsync.BridgeName + `"}}`
	if err := w.s.store.UpsertGiteaPR(db.GiteaPR{Repo: "acme/mesh", Idx: 12, Pull: pull, Files: `[{"filename":"a.go","additions":40,"deletions":0}]`}); err != nil {
		t.Fatal(err)
	}
	if err := w.s.store.UpsertStatsPRs([]db.StatsPR{
		mergedStatsPR("acme/mesh", 80, "zed", "2026-10-28T12:00:00Z", "2026-11-02T20:00:00Z", "2026-11-02T18:00:00Z", "mabel1"),
	}); err != nil {
		t.Fatal(err)
	}
	ticket := "XYZ-77"
	facts := `{"author":"zed","author_kind":"human","created_at":"2026-10-01T00:00:00Z"}`
	if err := w.s.store.UpsertPR(&db.PullRequest{Repo: "acme/echo", Number: 81, Title: "XYZ-77: part b", Author: "zed", URL: "https://github.com/acme/echo/pull/81",
		TicketKey: &ticket, TriageBucket: "needs_review", CreatedAt: "2026-10-01T00:00:00Z", UpdatedAt: "2026-10-28T00:00:00Z", SyncedAt: "2026-11-03T18:59:00Z", Facts: &facts}); err != nil {
		t.Fatal(err)
	}
	w.post(teamPostAt, "acme/echo", 81)
	p, es := w.plan()
	e := who(es)["acme/echo#81"]
	if e.Recipient != "mabel1" || !strings.HasPrefix(e.Why, "earlier reviewer: approved mesh#80") {
		t.Fatalf("echo#81 went to %q (%s), want mabel1, who approved XYZ-77's merged mesh#80", e.Recipient, e.Why)
	}
	if got := p.GroupReviews["group:XYZ-77@sigma"]; len(got) != 1 || got[0].Login != "mabel1" {
		t.Fatalf("GroupReviews for the rotation batch: %+v, want mabel1's approval of mesh#80", got)
	}
}

// An earlier reviewer outside the team: carol approved the layer below catalog#91 (a policy repo, so the stack is
// seen either way), but catalog#91 is posted only in #team-sigma: the rotation never picks her, and nobody outside the
// five gets it. Pins the eligibility test on earlierFor.
func TestRotationEarlierReviewerOutsideTheTeamIsNotPicked(t *testing.T) {
	w := newSigmaWorld(t)
	if err := w.s.store.UpsertStatsPRs([]db.StatsPR{
		mergedStatsPR("acme/catalog", 90, "zed", "2026-10-28T12:00:00Z", "2026-11-02T20:00:00Z", "2026-11-02T18:00:00Z", "carol"),
		{Repo: "acme/catalog", Number: 91, Author: "zed", AuthorKind: "human", CreatedAt: "2026-10-29T12:00:00Z", ReadyAt: "2026-10-29T12:00:00Z", Lines: 50, SizeLines: 50, Source: "gitea"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.s.store.UpsertPRRefs([]db.PRRefs{
		{Repo: "acme/catalog", Number: 90, Head: "bill-1", Base: "main"},
		{Repo: "acme/catalog", Number: 91, Head: "bill-2", Base: "bill-1", StackBase: "bill-1"},
	}); err != nil {
		t.Fatal(err)
	}
	w.pr("acme/catalog", 91, "zed", "Billing, layer two")
	w.post(teamPostAt, "acme/catalog", 91)
	_, es := w.plan()
	e := who(es)["acme/catalog#91"]
	if e.Recipient != "sven" || e.Rotation != "#team-sigma" || e.Earlier != "" {
		t.Fatalf("catalog#91 went to %q (%s; DM %q), want sven by the rotation: carol isn't on sigma", e.Recipient, e.Why, e.Earlier)
	}
}

// Never outside the five: carol (outside sigma) acked mesh#95 ("I'll review this"). An acker comes first for
// any routed batch, but a rotation batch only goes to a member: it stays in the rotation. ackersFirst must not
// put carol first and route it to her.
func TestRotationAckerOutsideTheTeamDoesntTakeIt(t *testing.T) {
	w := newSigmaWorld(t)
	w.pr("acme/mesh", 95, "zed", "Acked from outside")
	w.post(teamPostAt, "acme/mesh", 95)
	if err := w.s.store.SetNagOptOut(db.NagOptOut{Login: "carol", PR: "acme/mesh#95", Kind: "ack", Until: "2099-01-01T00:00:00Z", At: "2026-11-03T12:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	_, es := w.plan()
	e := who(es)["acme/mesh#95"]
	if e.Recipient != "sven" {
		t.Fatalf("mesh#95 went to %q (%s), want sven: the rotation never routes outside sigma", e.Recipient, e.Why)
	}
	for _, x := range es {
		if x.Recipient == "carol" && x.PRKey() == "acme/mesh#95" {
			t.Fatalf("carol was given mesh#95: %+v", x)
		}
	}
}

// The same with a member who acked: still first (an ack keeps a batch with its acker).
func TestRotationAckerOnTheTeamKeepsIt(t *testing.T) {
	w := newSigmaWorld(t)
	w.pr("acme/mesh", 96, "zed", "Acked by a member")
	w.post(teamPostAt, "acme/mesh", 96)
	if err := w.s.store.SetNagOptOut(db.NagOptOut{Login: "beck-m-lane", PR: "acme/mesh#96", Kind: "ack", Until: "2099-01-01T00:00:00Z", At: "2026-11-03T12:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	_, es := w.plan()
	if e := who(es)["acme/mesh#96"]; e.Recipient != "beck-m-lane" {
		t.Fatalf("mesh#96 went to %q (%s), want beck-m-lane, who acked it", e.Recipient, e.Why)
	}
}

// Metrics: a rotation PR past the SLA is the nag's. mesh#97 (not a policy repo) and catalog#98 (a policy repo,
// posted only in #team-sigma) are routed in the rotation: neither is outside{not-policy-repo} or outside{not-posted};
// each is due-today/due-next as the plan routes it, and a held one (all five away) is held, never outside. mesh#99,
// posted nowhere, stays outside{not-policy-repo}. Neither rotation PR may read outside.
func TestSLASplitCountsRotationPRsAsTheNags(t *testing.T) {
	w := newSigmaWorld(t)
	w.pr("acme/mesh", 97, "zed", "Rotation, mesh")
	w.post(teamPostAt, "acme/mesh", 97)
	w.pr("acme/catalog", 98, "zed", "Rotation, catalog")
	w.post(teamPostAt.Add(time.Minute), "acme/catalog", 98)
	w.pr("acme/mesh", 99, "zed", "Posted nowhere")
	_, es := w.plan()
	got := who(es)
	for _, pk := range []string{"acme/mesh#97", "acme/catalog#98"} {
		if e := got[pk]; e.Rotation != "#team-sigma" || e.Recipient == "nobody" || e.Recipient == "" {
			t.Fatalf("%s: %+v, want routed in the rotation", pk, e)
		}
	}
	ready := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	waiting := []stats.Waiting{{Repo: "acme/mesh", Number: 97, Ready: ready}, {Repo: "acme/catalog", Number: 98, Ready: ready},
		{Repo: "acme/mesh", Number: 99, Ready: ready}}
	status := func() map[string]slaKey {
		w.s.slaPlan = nil
		by, err := w.s.slaNagStatus(tuesday2pm, waiting, nil)
		if err != nil || len(by) != len(waiting) {
			t.Fatalf("status: %v %v", by, err)
		}
		out := map[string]slaKey{}
		for _, ps := range by {
			out[ps.PR] = ps.slaKey
		}
		return out
	}
	st := status()
	for _, pk := range []string{"acme/mesh#97", "acme/catalog#98"} {
		if k := st[pk]; k.Status != slaDueToday && k.Status != slaDueNext {
			t.Errorf("%s: %+v, want due-today or due-next (routed in the rotation)", pk, k)
		}
	}
	if k := st["acme/mesh#99"]; k != (slaKey{slaOutside, "not-policy-repo"}) {
		t.Errorf("mesh#99: %+v, want outside{not-policy-repo}", k)
	}
	// All five away: held in the rotation, never outside.
	for _, l := range sigma {
		if err := w.s.store.SetNagOptOut(db.NagOptOut{Login: l, Kind: "away", Until: "2099-01-01T00:00:00Z", At: "2026-11-03T12:00:00Z"}); err != nil {
			t.Fatal(err)
		}
	}
	st = status()
	for _, pk := range []string{"acme/mesh#97", "acme/catalog#98"} {
		if k := st[pk]; k.Status != slaHeld {
			t.Errorf("all away, %s: %+v, want held", pk, k)
		}
	}
	// The team channel's reader is stale (its last read two hours ago): its PRs aren't planned, as under a closed
	// gate, so they read held{gate-closed}, never outside.
	w.s.slaPlan = nil
	by, err := w.s.slaNagStatus(tuesday2pm.Add(2*time.Hour), waiting[:2], nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, ps := range by {
		if ps.slaKey != (slaKey{slaHeld, "gate-closed"}) {
			t.Errorf("stale team reader, %s: %+v, want held{gate-closed}", ps.PR, ps.slaKey)
		}
	}
}

// The earlier stack reviewer inside a rotation (rotationChain): catalog#93 (a policy repo, posted
// only in #team-sigma) is stacked on catalog#92, which delia-y approved; the rotation puts them first, ahead of the
// fair share's sven, with the stack's DM parenthetical. rotationChain must know reviews of the stack, not only of
// the batch.
func TestRotationEarlierStackReviewerOnTheTeamComesFirst(t *testing.T) {
	w := newSigmaWorld(t)
	if err := w.s.store.UpsertStatsPRs([]db.StatsPR{
		mergedStatsPR("acme/catalog", 92, "zed", "2026-10-28T12:00:00Z", "2026-11-02T20:00:00Z", "2026-11-02T18:00:00Z", "delia-y"),
		{Repo: "acme/catalog", Number: 93, Author: "zed", AuthorKind: "human", CreatedAt: "2026-10-29T12:00:00Z", ReadyAt: "2026-10-29T12:00:00Z", Lines: 50, SizeLines: 50, Source: "gitea"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.s.store.UpsertPRRefs([]db.PRRefs{
		{Repo: "acme/catalog", Number: 92, Head: "plan-1", Base: "main"},
		{Repo: "acme/catalog", Number: 93, Head: "plan-2", Base: "plan-1", StackBase: "plan-1"},
	}); err != nil {
		t.Fatal(err)
	}
	w.pr("acme/catalog", 93, "zed", "Plans, layer two")
	w.post(teamPostAt, "acme/catalog", 93)
	_, es := w.plan()
	e := who(es)["acme/catalog#93"]
	if e.Recipient != "delia-y" || e.Rotation != "#team-sigma" || e.Earlier != "you reviewed catalog#92 in this stack" {
		t.Fatalf("catalog#93 went to %q (%s; DM %q), want delia-y, the earlier layer's reviewer on the team", e.Recipient, e.Why, e.Earlier)
	}
}

// Asks inside a rotation: mabel1 asks carol (outside sigma) to look at mesh#94 too. An ask is explicit and
// additive: carol hears "(asked by mabel1)", and the batch is still routed in the rotation to a sigma member, never
// to carol as its routed reviewer.
func TestRotationAskIsAdditiveAndTheRotationStillRoutes(t *testing.T) {
	w := newSigmaWorld(t)
	w.pr("acme/mesh", 94, "zed", "Asked about")
	w.post(teamPostAt, "acme/mesh", 94)
	if err := w.s.store.AddNagAsk(db.NagAsk{Asker: "mabel1", Askee: "carol", PR: "acme/mesh#94", At: "2026-11-03T15:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	_, es := w.plan()
	var routed, asked []string
	for _, e := range es {
		if e.PRKey() != "acme/mesh#94" || e.Recipient == "" || e.Recipient == "nobody" {
			continue
		}
		if e.Role == "asked" {
			asked = append(asked, e.Recipient)
		} else if e.Court == "reviewer" {
			routed = append(routed, e.Recipient+"/"+e.Role)
		}
	}
	if strings.Join(asked, ",") != "carol" {
		t.Fatalf("asked entries %v, want carol", asked)
	}
	if len(routed) != 1 || !slices.Contains(sigma, strings.Split(routed[0], "/")[0]) {
		t.Fatalf("routed %v, want it routed once in the rotation, to a sigma member", routed)
	}
}

// A member off NAG_LIVE_ALLOWLIST (delia-y) isn't DM-able until added. In a rotation they are never picked
// (TestTeamRotationSkipsMembersOffTheAllowlist). In the general router the allowlist is the live pilot's gate by
// design (anyone outside it stays shadow): sven's #reviews PR, sigma teammates first now that NAG_TEAMS_OFF is
// empty, is planned to delia-y but never sent, and the SLA split says so: held{not-allowlisted}. Once on the
// allowlist, the same PR is theirs and due.
func TestMemberOffTheAllowlistIsNeverDMed(t *testing.T) {
	w := newSigmaWorld(t)
	var hist []db.StatsPR
	for i := 0; i < 4; i++ {
		hist = append(hist, db.StatsPR{Repo: "acme/catalog", Number: 200 + i, Author: "zed", AuthorKind: "human", CreatedAt: "2026-10-19T12:00:00Z",
			ReadyAt: "2026-10-19T12:00:00Z", MergedAt: "2026-10-20T12:00:00Z", MergeKnown: true, Lines: 50, SizeLines: 50, Source: "seed",
			Reviews: []db.StatsReview{{Key: fmt.Sprintf("d%d", i), Reviewer: "delia-y", ReviewerKind: "human", State: "APPROVED", SubmittedAt: "2026-10-20T10:00:00Z"}}})
	}
	if err := w.s.store.UpsertStatsPRs(hist); err != nil {
		t.Fatal(err)
	}
	w.pr("acme/catalog", 12, "sven", "XYZ-609: Report file sizes")
	w.postReviews("acme/catalog", 12, teamPostAt)
	w.pr("acme/mesh", 13, "sven", "Rotation, sven's")
	w.post(teamPostAt, "acme/mesh", 13)
	waiting := []stats.Waiting{{Repo: "acme/catalog", Number: 12, Ready: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)}}
	split := func() slaKey {
		w.s.slaPlan = nil
		by, err := w.s.slaNagStatus(tuesday2pm, waiting, nil)
		if err != nil || len(by) != 1 {
			t.Fatalf("status: %v %v", by, err)
		}
		return by[0].slaKey
	}
	delete(w.s.nagSettings.Allowlist, "delia-y")
	_, es := w.plan()
	got := who(es)
	if e := got["acme/catalog#12"]; e.Recipient != "delia-y" || !strings.HasPrefix(e.Why, "teammate (sigma)") {
		t.Fatalf("fixture: catalog#12 goes to delia-y as a sigma teammate: %q (%s)", e.Recipient, e.Why)
	}
	if k := split(); k != (slaKey{slaHeld, "not-allowlisted"}) {
		t.Fatalf("off the allowlist, catalog#12: %+v, want held{not-allowlisted} (planned, never sent)", k)
	}
	if e := got["acme/mesh#13"]; e.Recipient == "delia-y" || e.Rotation != "#team-sigma" {
		t.Fatalf("off the allowlist, the rotation's mesh#13 went to %q (%s): want a member on it", e.Recipient, e.Why)
	}
	w.s.nagSettings.Allowlist["delia-y"] = true
	_, es = w.plan()
	if e := who(es)["acme/catalog#12"]; e.Recipient != "delia-y" {
		t.Fatalf("on the allowlist, catalog#12 went to %q", e.Recipient)
	}
	if k := split(); k.Status != slaDueToday && k.Status != slaDueNext {
		t.Fatalf("on the allowlist, catalog#12: %+v, want due", k)
	}
}
