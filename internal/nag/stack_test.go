package nag

import (
	"strings"
	"testing"
	"time"
)

// stackPlanner: in acme/catalog xavier has reviewed xDone merged PRs, yara and zane 3 each, with 4 more units needing
// review elsewhere. With xDone 6 the target is 16/3 = 5.3: xavier is over target (owes -0.7, under the 1.5× guard)
// and the ranking alone picks yara, then zane. Layer 1 of alice's stack (catalog#60) merged after xavier approved it on
// Monday 11/2; layer 2 (catalog#61) is open. The server works out EarlierReviews and the stack from pr_refs and
// stats_reviews; here they're given.
func stackPlanner(xDone int) *Planner {
	now := tuesday2pm
	h := guardHistory("acme/catalog", "bob", "xavier", xDone, 1)
	h = append(h, guardHistory("acme/catalog", "bob", "yara", 3, 100)...)
	h = append(h, guardHistory("acme/catalog", "bob", "zane", 3, 200)...)
	h = append(h, waitingDemand(4)...)
	return &Planner{Now: now, Router: NewRouter(now, h), People: people("xavier", "yara", "zane", "alice", "bob"), Shadow: true,
		RoleDays: map[string][]string{}, Listings: map[string][]string{},
		StackOf:   map[string]string{"acme/catalog#60": "stack:acme/catalog#60", "acme/catalog#61": "stack:acme/catalog#60", "acme/catalog#62": "stack:acme/catalog#60"},
		StackKeys: map[string][]string{"stack:acme/catalog#60": {"acme/catalog#60", "acme/catalog#61", "acme/catalog#62"}},
		EarlierReviews: map[string][]Earlier{"acme/catalog#61": {
			{Login: "xavier", PR: "acme/catalog#60", State: "APPROVED", At: time.Date(2026, 11, 2, 15, 0, 0, 0, time.UTC), Via: "stack"}}},
	}
}

func layer(n int) PlanPR { return oldPRn(n) }

// The policy: layer 2 goes to xavier, who approved layer 1, ahead of the fair-share
// band, and /nag and the DM say which earlier PR. Without the earlier review it goes to yara.
func TestStackGoesToEarlierReviewer(t *testing.T) {
	p := stackPlanner(6)
	if p.Router.Reviewed["xavier"] != 6 || p.Router.OverTarget("xavier") || p.Router.Target("xavier") > 6 {
		t.Fatalf("fixture: target %.1f, done %v", p.Router.Target("xavier"), p.Router.Reviewed)
	}
	es := p.Plan([]PlanPR{layer(61)})
	if got := recipients(es); got != "xavier/routed" {
		t.Fatalf("layer 2 went to %s, want xavier (approved layer 1)", got)
	}
	if !strings.HasPrefix(es[0].Why, "earlier reviewer: approved catalog#60 Mon Nov 2 (same stack); owes ") || es[0].Earlier != "you reviewed catalog#60 in this stack" {
		t.Fatalf("why %q, note %q", es[0].Why, es[0].Earlier)
	}
	msg := dmFor(p, es, "xavier", Links{BaseURL: "https://r", Now: tuesday2pm})
	if !strings.Contains(msg, "<u|catalog#61> (S) x (open 8.4 days) (you reviewed catalog#60 in this stack) · tier standard") ||
		strings.Contains(msg, "owes") || strings.Contains(msg, "yara") {
		t.Fatalf("DM:\n%s", msg)
	}
	p = stackPlanner(6)
	p.EarlierReviews = nil
	if got := recipients(p.Plan([]PlanPR{layer(61)})); got != "yara/routed" {
		t.Fatalf("without the earlier review: %s, want yara", got)
	}
}

// The over-target guard doesn't apply to an earlier reviewer: xavier, at 12 done against a target of 7.3, still
// gets layer 2.
func TestStackEarlierReviewerOverTarget(t *testing.T) {
	p := stackPlanner(12)
	if !p.Router.OverTarget("xavier") {
		t.Fatalf("fixture: xavier done %d, target %.1f", p.Router.Reviewed["xavier"], p.Router.Target("xavier"))
	}
	es := p.Plan([]PlanPR{layer(61)})
	if got := recipients(es); got != "xavier/routed" || strings.Contains(es[0].Why, "over target") {
		t.Fatalf("got %s %q: want xavier, over target or not", got, es[0].Why)
	}
}

// The cap applies (it is new work): xavier at today's cap, layer 2 goes on to the next person in the ranking.
func TestStackEarlierReviewerAtCap(t *testing.T) {
	p := stackPlanner(6)
	atCap(p, "xavier")
	es := p.Plan([]PlanPR{layer(61)})
	if got := recipients(es); got != "yara/routed" || !strings.Contains(es[0].Why, "skipped at today's cap: xavier") || es[0].Earlier != "" {
		t.Fatalf("got %s %q note %q: want yara, xavier skipped at the cap", got, es[0].Why, es[0].Earlier)
	}
}

// Away, "not me" and the author exclusion apply: xavier away or having declined layer 2 means the normal ranking.
func TestStackEarlierReviewerAwayOrDeclined(t *testing.T) {
	p := stackPlanner(6)
	p.Away = func(l string) bool { return l == "xavier" }
	if got := recipients(p.Plan([]PlanPR{layer(61)})); got != "yara/routed" {
		t.Fatalf("xavier away: %s, want yara", got)
	}
	p = stackPlanner(6)
	p.NotMe = map[string]bool{"acme/catalog#61|xavier": true}
	es := p.Plan([]PlanPR{layer(61)})
	if got := recipients(es); got != "yara/routed" || strings.Contains(es[0].Why, "earlier reviewer") {
		t.Fatalf("xavier declined: %s %q, want yara", got, es[0].Why)
	}
	// The author of layer 2 reviewed layer 1 (someone else's): never theirs.
	p = stackPlanner(6)
	p.EarlierReviews["acme/catalog#61"] = append(p.EarlierReviews["acme/catalog#61"],
		Earlier{Login: "alice", PR: "acme/catalog#60", State: "APPROVED", At: tuesday2pm.Add(-time.Hour), Via: "stack"})
	if got := recipients(p.Plan([]PlanPR{layer(61)})); got != "xavier/routed" {
		t.Fatalf("author as earlier reviewer: %s", got)
	}
}

// An explicit GitHub review request on layer 2 still wins: zane was asked, so zane, not xavier.
func TestStackGitHubRequestWins(t *testing.T) {
	p := stackPlanner(6)
	pr := layer(61)
	pr.Facts.Requested = []string{"zane"}
	es := p.Plan([]PlanPR{pr})
	if got := recipients(es); got != "zane/requested" {
		t.Fatalf("requested zane: %s", got)
	}
}

// Several earlier reviewers: the most recent review first. zane's comment review on layer 1 on Tuesday morning is
// more recent than xavier's Monday approval.
func TestStackMostRecentReviewFirst(t *testing.T) {
	p := stackPlanner(6)
	p.EarlierReviews["acme/catalog#61"] = append(p.EarlierReviews["acme/catalog#61"],
		Earlier{Login: "zane", PR: "acme/catalog#60", State: "COMMENTED", At: tuesday2pm.Add(-4 * time.Hour), Via: "stack"})
	es := p.Plan([]PlanPR{layer(61)})
	if got := recipients(es); got != "zane/routed" || !strings.HasPrefix(es[0].Why, "earlier reviewer: left a comment review on catalog#60") {
		t.Fatalf("got %s %q: want zane, the most recent review", got, es[0].Why)
	}
}

// A stack routed the same day goes to one person: with nobody's review on the stack, layer 2 goes to yara by the
// ranking, and layer 3, which the ranking would now give zane (yara owes less after layer 2), follows her. A digest
// that listed layer 2 to yara on an earlier day counts the same way.
func TestStackRoutedSameDayGoesToOnePerson(t *testing.T) {
	p := stackPlanner(6)
	p.EarlierReviews = nil
	es := p.Plan([]PlanPR{layer(61), layer(62)})
	if got := recipients(es); got != "yara/routed,yara/routed" {
		t.Fatalf("same day: %s, want both to yara", got)
	}
	if !strings.HasPrefix(es[1].Why, "earlier reviewer: listed catalog#61 Tue Nov 3 (same stack)") || es[1].Earlier != "catalog#61 in this stack is yours too" {
		t.Fatalf("layer 3 why %q note %q", es[1].Why, es[1].Earlier)
	}
	p = stackPlanner(6)
	p.EarlierReviews = nil
	p.StackOf = nil
	if got := recipients(p.Plan([]PlanPR{layer(61), layer(62)})); got != "yara/routed,zane/routed" {
		t.Fatalf("no stack: %s, want yara then zane", got)
	}
	// Listed layer 2 by an earlier tick's digest today: layer 3 goes to zane too.
	p = stackPlanner(6)
	p.EarlierReviews = nil
	p.Listings = map[string][]string{"acme/catalog#61|zane": {"2026-11-03"}}
	if got := recipients(p.Plan([]PlanPR{layer(62)})); got != "zane/routed" {
		t.Fatalf("listed earlier today: %s, want zane", got)
	}
	// Listed layer 2 by Monday's digest and let it pass (a miss): no reason to send zane layer 3; the ranking's yara.
	// Acked it, though, it is still theirs: zane.
	p = stackPlanner(6)
	p.EarlierReviews = nil
	p.Listings = map[string][]string{"acme/catalog#61|zane": {"2026-11-02"}}
	if got := recipients(p.Plan([]PlanPR{layer(62)})); got != "yara/routed" {
		t.Fatalf("missed layer 2 on Monday: %s, want yara by the ranking", got)
	}
	p = stackPlanner(6)
	p.EarlierReviews = nil
	p.Listings = map[string][]string{"acme/catalog#61|zane": {"2026-11-02"}}
	p.Acked = map[string]time.Time{"acme/catalog#61|zane": time.Date(2026, 11, 2, 20, 0, 0, 0, time.UTC)}
	if got := recipients(p.Plan([]PlanPR{layer(62)})); got != "zane/routed" {
		t.Fatalf("acked layer 2 on Monday: %s, want zane", got)
	}
}

// A miss moves it on as usual: xavier was listed layer 2 on Monday and did nothing; Tuesday it goes to yara and
// xavier hears it moved on.
func TestStackEarlierReviewerMissMovesOn(t *testing.T) {
	p := stackPlanner(6)
	p.Listings = map[string][]string{"acme/catalog#61|xavier": {"2026-11-02"}}
	es := p.Plan([]PlanPR{layer(61)})
	if got := recipients(es); got != "yara/backup,xavier/moved-on" {
		t.Fatalf("after xavier's miss: %s", got)
	}
}

// Someone who holds the batch from an earlier day keeps it ahead of an earlier reviewer, and an earlier reviewer
// who holds it gets no parenthetical: the line is theirs already.
func TestStackHolderKeepsIt(t *testing.T) {
	p := stackPlanner(6)
	p.Now = time.Date(2026, 11, 3, 15, 0, 0, 0, time.UTC) // 10 AM: yara's Tuesday digest hasn't passed
	p.Listings = map[string][]string{"acme/catalog#61|yara": {"2026-11-03"}}
	p.RoleDays = map[string][]string{"acme/catalog#61|yara|routed": {"2026-11-02"}}
	p.Listings["acme/catalog#61|yara"] = []string{"2026-11-02"}
	p.Acked = map[string]time.Time{"acme/catalog#61|yara": time.Date(2026, 11, 2, 20, 0, 0, 0, time.UTC)}
	es := p.Plan([]PlanPR{layer(61)})
	if got := recipients(es); got != "yara/routed" || es[0].Earlier != "" {
		t.Fatalf("yara holds and acked it: %s note %q", got, es[0].Earlier)
	}
}

// Same batch, not a stack: xavier's review on another PR of the ticket counts the same way, and says "batch".
func TestBatchEarlierReviewer(t *testing.T) {
	p := stackPlanner(6)
	p.StackOf, p.StackKeys = nil, nil
	p.EarlierReviews = map[string][]Earlier{"acme/catalog#61": {
		{Login: "xavier", PR: "acme/catalog#59", State: "CHANGES_REQUESTED", At: time.Date(2026, 11, 2, 15, 0, 0, 0, time.UTC), Via: "batch"}}}
	es := p.Plan([]PlanPR{layer(61)})
	if got := recipients(es); got != "xavier/routed" || es[0].Earlier != "you reviewed catalog#59 in this batch" ||
		!strings.HasPrefix(es[0].Why, "earlier reviewer: requested changes on catalog#59 Mon Nov 2 (same batch)") {
		t.Fatalf("got %s %q %q", got, es[0].Why, es[0].Earlier)
	}
}

// Later the same day, after the DM that listed it to them: an earlier reviewer over target still holds the batch.
// They hold it from today, not an earlier day, so it is still new work: the guard would apply but for the rule (without
// it, the batch would be held back for nobody at the next tick).
func TestStackEarlierReviewerOverTargetKeepsItAfterTheDM(t *testing.T) {
	p := stackPlanner(12)
	p.Listings = map[string][]string{"acme/catalog#61|xavier": {"2026-11-03"}}
	p.RoleDays = map[string][]string{"acme/catalog#61|xavier|routed": {"2026-11-03"}}
	es := p.Plan([]PlanPR{layer(61)})
	if got := recipients(es); got != "xavier/routed" || strings.Contains(es[0].Why, "over target") {
		t.Fatalf("after xavier's DM today: %s %q, want still xavier", got, es[0].Why)
	}
}
