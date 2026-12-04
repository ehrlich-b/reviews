package nag

import (
	"strings"
	"testing"
	"time"
)

// Reviewer feedback on splitting batches, comment reviews and explicit asks.

// sizedGroup is groupPRs with sizes: cms#2036 500 lines, catalog#2037 100, connect#2038 300 (900 in all: L).
func sizedGroup() []PlanPR {
	prs := groupPRs()
	for i, n := range []int{500, 100, 300} {
		prs[i].Lines = n
	}
	return prs
}

func byRecipient(es []Entry) map[string][]string {
	out := map[string][]string{}
	for _, e := range es {
		if e.Court == "reviewer" {
			out[e.Recipient] = append(out[e.Recipient], e.PRKey())
		}
	}
	return out
}

// Declining one PR writes "not me" for that PR only. erin keeps the rest; the declined PR is its own unit,
// sized by its own lines, routed through the usual walk (never back to her), and one line in the next person's DM.
func TestPerPRDeclineSplitsTheBatch(t *testing.T) {
	p := groupPlanner(nil)
	p.NotMe = map[string]bool{"acme/catalog#2037|erin": true}
	es := p.Plan(sizedGroup())
	got := byRecipient(es)
	if strings.Join(got["erin"], " ") != "acme/cms#2036 acme/connect#2038" {
		t.Fatalf("erin keeps the rest: %v", got)
	}
	var split Entry
	for _, e := range es {
		if e.PRKey() == "acme/catalog#2037" && e.Court == "reviewer" {
			split = e
		}
	}
	if split.Recipient == "" || split.Recipient == "erin" || split.Recipient == "nobody" {
		t.Fatalf("the declined PR: %+v", split)
	}
	if split.Lines != 100 || split.Units != 1 || split.Size != "S" || split.Batch != "group:ABC-1234" || split.GroupLabel != "ABC-1234" {
		t.Fatalf("the declined PR is sized on its own and keeps its batch: %+v", split)
	}
	for _, e := range es {
		if e.Recipient == "erin" && e.Court == "reviewer" && (e.Lines != 800 || e.Units != 2) {
			t.Fatalf("erin's part is sized by its own lines: %+v", e)
		}
	}
	msg := dmFor(p, es, split.Recipient, Links{BaseURL: "https://r", Now: tuesday2pm})
	if strings.Count(msg, "ABC-1234") != 1 || !strings.Contains(msg, "ABC-1234 (S): <u|catalog#2037>") || strings.Contains(msg, "cms#2036") {
		t.Fatalf("%s's DM:\n%s", split.Recipient, msg)
	}
	msg = dmFor(p, es, "erin", Links{BaseURL: "https://r", Now: tuesday2pm})
	if !strings.Contains(msg, "ABC-1234 (M): <u|cms#2036>, <u|connect#2038>") || strings.Contains(msg, "catalog#2037") {
		t.Fatalf("erin's DM:\n%s", msg)
	}
	l := p.Lists("erin", es)
	if len(l.Today) != 1 || len(l.Today[0].PRs) != 2 || len(l.Passed) != 1 || l.Passed[0].PRs[0].Key != "acme/catalog#2037" ||
		l.Passed[0].Status != "moved on to "+split.Recipient {
		t.Fatalf("erin's lists: %+v", l)
	}
	// A whole-batch decline behaves as it does today: the batch routes on together.
	p = groupPlanner(nil)
	p.NotMe = map[string]bool{}
	for _, pr := range groupPRs() {
		p.NotMe[pr.key()+"|erin"] = true
	}
	got = byRecipient(p.Plan(sizedGroup()))
	if len(got) != 1 || len(got["erin"]) != 0 {
		t.Fatalf("whole-batch decline: %v", got)
	}
}

// A split batch's misses, moved-on line and "from previous days" list: erin was listed the batch yesterday,
// declined one PR today and did nothing on the rest. Her part moves on (one moved-on line, naming the ticket); the
// declined PR routes on its own and never back to her; her page keeps the rest under previous days, the declined PR
// under passed on.
func TestSplitBatchMissesAndMovedOn(t *testing.T) {
	l := map[string][]string{}
	for _, pr := range groupPRs() {
		l[pr.key()+"|erin"] = []string{"2026-11-02"}
	}
	p := groupPlanner(l)
	p.History = l
	p.NotMe = map[string]bool{"acme/catalog#2037|erin": true}
	es := p.Plan(sizedGroup())
	got := byRecipient(es)
	if len(got["erin"]) != 0 || strings.Join(got["carol"], " ") != "acme/cms#2036 acme/connect#2038" {
		t.Fatalf("after erin missed the rest: %v", got)
	}
	moved := 0
	for _, e := range es {
		if e.Recipient == "erin" && e.Role == "moved-on" {
			moved++
			if e.Ask != "I assigned this review to you and it moved on: ABC-1234 (now with carol)" {
				t.Fatalf("moved-on line %q", e.Ask)
			}
		}
		if e.PRKey() == "acme/catalog#2037" && e.Recipient == "erin" {
			t.Fatalf("the declined PR went back to erin: %+v", e)
		}
	}
	if moved != 1 {
		t.Fatalf("%d moved-on lines for erin", moved)
	}
	lists := p.Lists("erin", es)
	if len(lists.Previous) != 1 || len(lists.Previous[0].PRs) != 2 || lists.Previous[0].Status != "moved on to carol" ||
		len(lists.Passed) != 1 || len(lists.Passed[0].PRs) != 1 {
		t.Fatalf("erin's lists: %+v", lists)
	}
}

// The cap: a split-off unit counts by its own size. carol already has 3 units new today: the whole L batch
// wouldn't fit her, its S part does.
func TestSplitUnitCountsItsOwnSizeTowardTheCap(t *testing.T) {
	p := groupPlanner(nil)
	p.People = people("bob", "carol", "admin-login") // erin, its first pick, is out of this test
	p.RoleDays = map[string][]string{"acme/x#1|carol|routed": {"2026-11-03"}, "acme/x#2|carol|routed": {"2026-11-03"},
		"acme/x#3|carol|routed": {"2026-11-03"}}
	prs := sizedGroup()
	prs[0].Lines, prs[1].Lines, prs[2].Lines = 100, 400, 400 // split part S; the rest 800: M
	p.NotMe = map[string]bool{"acme/cms#2036|bob": true}
	got := byRecipient(p.Plan(prs))
	if strings.Join(got["carol"], " ") != "acme/cms#2036" {
		t.Fatalf("carol at 3 units takes the S part only: %v (new today %v)", got, p.NewToday)
	}
}

// Acking one PR makes only that PR stick; the rest of the batch can still move on after a missed digest.
func TestPerPRAckSticksOnlyThatPR(t *testing.T) {
	l := map[string][]string{}
	for _, pr := range groupPRs() {
		l[pr.key()+"|erin"] = []string{"2026-11-02"}
	}
	p := groupPlanner(l)
	p.History = l
	p.Acked = map[string]time.Time{"acme/cms#2036|erin": time.Date(2026, 11, 3, 15, 0, 0, 0, time.UTC)}
	es := p.Plan(sizedGroup())
	got := byRecipient(es)
	if strings.Join(got["erin"], " ") != "acme/cms#2036" || strings.Join(got["carol"], " ") != "acme/catalog#2037 acme/connect#2038" {
		t.Fatalf("one PR acked, the rest missed: %v", got)
	}
	// Acking the whole batch keeps all of it, as before.
	p = groupPlanner(l)
	p.Acked = map[string]time.Time{}
	for _, pr := range groupPRs() {
		p.Acked[pr.key()+"|erin"] = time.Date(2026, 11, 3, 15, 0, 0, 0, time.UTC)
	}
	if got := byRecipient(p.Plan(sizedGroup())); len(got["erin"]) != 3 {
		t.Fatalf("whole batch acked: %v", got)
	}
}

// A comment review is a review, until a follow-up commit.
func TestCommentReviewCourt(t *testing.T) {
	base := Facts{Author: "alice", AuthorKind: "human", CreatedAt: at(1, 9), LastCommitAt: at(1, 9)}
	court := func(mod func(*Facts)) Court {
		f := base
		mod(&f)
		return NagCourtOf("ABC-1 x", false, f)
	}
	cases := []struct {
		name   string
		mod    func(*Facts)
		whose  string
		state  string
		people string
	}{
		{"comment review, no push", func(f *Facts) { f.Reviews = []Review{rv("bob", "COMMENTED", at(2, 9))} }, "author", "commented", ""},
		{"comment review, then a push", func(f *Facts) {
			f.Reviews = []Review{rv("bob", "COMMENTED", at(2, 9))}
			f.LastCommitAt = at(3, 9)
		}, "reviewer", "comment-addressed", "bob"},
		{"plain conversation comment", func(f *Facts) { f.Comments = []Activity{act("bob", at(2, 9))} }, "reviewer", "first-review", ""},
		{"an approval still wins at any commit", func(f *Facts) {
			f.Reviews = []Review{rv("bob", "COMMENTED", at(2, 9)), rv("carol", "APPROVED", at(2, 10))}
			f.LastCommitAt = at(3, 9)
		}, "author", "approved", ""},
		{"changes requested and a comment review, then a push: the requester first", func(f *Facts) {
			f.Reviews = []Review{rv("bob", "COMMENTED", at(2, 11)), rv("carol", "CHANGES_REQUESTED", at(2, 10))}
			f.LastCommitAt = at(3, 9)
		}, "reviewer", "changes-addressed", "carol,bob"},
		{"a pending request is theirs whatever comment reviews it has", func(f *Facts) {
			f.Reviews = []Review{rv("bob", "COMMENTED", at(2, 9))}
			f.Requested = []string{"dana"}
		}, "reviewer", "requested", "dana"},
		{"pushed between two comment reviews: back only to the earlier one", func(f *Facts) {
			f.Reviews = []Review{rv("bob", "COMMENTED", at(2, 9)), rv("erin", "COMMENTED", at(4, 9))}
			f.LastCommitAt = at(3, 9)
		}, "reviewer", "comment-addressed", "bob"},
	}
	for _, c := range cases {
		got := court(c.mod)
		if got.Whose != c.whose || got.State != c.state || strings.Join(got.People, ",") != c.people {
			t.Errorf("%s: %+v, want %s/%s %q", c.name, got, c.whose, c.state, c.people)
		}
	}
}

// A comment-addressed PR is exempt from the cap and the over-target guard, like changes-addressed.
func TestCommentAddressedIsExemptFromTheCap(t *testing.T) {
	pr := oldPR()
	pr.Facts.Reviews = []Review{rv("bob", "COMMENTED", at(27, 9))}
	pr.Facts.LastCommitAt = at(28, 9)
	p := backoffPlanner(nil)
	p.RoleDays = map[string][]string{"acme/x#1|bob|routed": {"2026-11-03"}, "acme/x#2|bob|routed": {"2026-11-03"},
		"acme/x#3|bob|routed": {"2026-11-03"}, "acme/x#4|bob|routed": {"2026-11-03"}}
	if got := recipients(p.Plan([]PlanPR{pr})); got != "bob/comment-addressed" {
		t.Fatalf("bob at the cap: %s", got)
	}
}

// An ask is an explicit request: listed for the person asked with "(asked by <login>)", exempt from the cap,
// never re-routed for a miss, waiting while they're away, and over once they review, decline, or the PR closes. The
// asker keeps their own assignment.
func TestAskIsAnExplicitRequest(t *testing.T) {
	asked := time.Date(2026, 11, 3, 15, 0, 0, 0, time.UTC)
	ask := []Ask{{Asker: "bob", Askee: "carol", PR: "acme/catalog#50", At: asked}}
	p := backoffPlanner(nil)
	p.Asks = ask
	es := p.Plan([]PlanPR{oldPR()})
	if got := recipients(es); got != "bob/routed,carol/asked" {
		t.Fatalf("ask: %s", got)
	}
	msg := dmFor(p, es, "carol", Links{BaseURL: "https://r", Now: tuesday2pm})
	if !strings.Contains(msg, "*Reviews assigned to you today: 1*") || !strings.Contains(msg, "(asked by bob)") || strings.Contains(msg, "(open ") {
		t.Fatalf("carol's DM:\n%s", msg)
	}
	// On her page before the DM goes out: in her next digest. bob still holds the routing, so she isn't offered "I'll
	// review this" (that would take it from him).
	if l := p.Lists("carol", es); len(l.Today) != 1 || !l.Today[0].Pending || l.Today[0].Holder == "carol" || len(l.Today[0].Asked) != 1 {
		t.Fatalf("carol's lists: %+v", l)
	}
	// carol is at the cap and missed it yesterday: still hers.
	p = backoffPlanner(nil)
	p.Asks = []Ask{{Asker: "bob", Askee: "carol", PR: "acme/catalog#50", At: asked.AddDate(0, 0, -1)}}
	p.AskDays = map[string][]string{"acme/catalog#50|carol": {"2026-11-02"}}
	p.RoleDays = map[string][]string{"acme/x#1|carol|routed": {"2026-11-03"}, "acme/x#2|carol|routed": {"2026-11-03"},
		"acme/x#3|carol|routed": {"2026-11-03"}, "acme/x#4|carol|routed": {"2026-11-03"}}
	es = p.Plan([]PlanPR{oldPR()})
	var e Entry
	for _, x := range es {
		if x.Recipient == "carol" {
			e = x
		}
	}
	if e.Role != "asked" || e.Held != "2026-11-02" || e.Suppressed == "away" {
		t.Fatalf("at the cap, missed: %+v", e)
	}
	// From an earlier day, it's "still yours" on her page, though bob holds the routing.
	if l := p.Lists("carol", es); len(l.Previous) != 1 || l.Previous[0].Status != "still yours" {
		t.Fatalf("carol's lists, a day later: %+v", l)
	}
	// Away: it waits.
	p = backoffPlanner(nil)
	p.Asks, p.Away = ask, func(l string) bool { return l == "carol" }
	for _, x := range p.Plan([]PlanPR{oldPR()}) {
		if x.Recipient == "carol" && x.Suppressed != "away" {
			t.Fatalf("away: %+v", x)
		}
	}
	// It ends when carol reviews (a comment review too), declines, or the PR closes.
	reviewed := oldPR()
	reviewed.Facts.Reviews = []Review{rv("carol", "COMMENTED", asked.Add(time.Hour))}
	reviewed.Facts.LastCommitAt = asked.Add(2 * time.Hour)
	p = backoffPlanner(nil)
	p.Asks = ask
	for _, x := range p.Plan([]PlanPR{reviewed}) {
		if x.Role == "asked" {
			t.Fatalf("after carol reviewed: %+v", x)
		}
	}
	p = backoffPlanner(nil)
	p.Asks, p.NotMe = ask, map[string]bool{"acme/catalog#50|carol": true}
	if got := recipients(p.Plan([]PlanPR{oldPR()})); strings.Contains(got, "asked") {
		t.Fatalf("after carol declined: %s", got)
	}
	p = backoffPlanner(nil)
	p.Asks = ask
	if got := recipients(p.Plan(nil)); got != "" || len(p.LiveAsks()) != 0 {
		t.Fatalf("after it closed: %s", got)
	}
}
