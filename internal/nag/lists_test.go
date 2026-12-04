package nag

import (
	"strings"
	"testing"
	"time"
)

// dmFor is login's DM as the tick sends it from this plan: their unsuppressed entries, split at each list's limit.
func dmFor(p *Planner, es []Entry, login string, l Links) string {
	var mine []Entry
	for _, e := range es {
		if e.Recipient == login && (e.Suppressed == "" || e.Suppressed == "window") { // as in their slot
			mine = append(mine, e)
		}
	}
	idx := make([]int, len(mine))
	for i := range idx {
		idx[i] = i
	}
	orderDM(mine, idx)
	over := map[int]bool{}
	for _, i := range overLimit(mine, idx) {
		over[i] = true
	}
	var shown, more []Entry
	for _, i := range idx {
		if over[i] {
			more = append(more, mine[i])
		} else {
			shown = append(shown, mine[i])
		}
	}
	return l.RenderDM(login, p.DMView(login, es, shown, more))
}

// the review part of the DM is two counted lists. erin was assigned ABC-1234 yesterday and let it
// pass, so today it's carol's: carol has it under "today", erin under "from previous days", marked moved on to
// carol, with no separate moved-on line. Every DM ends with the signed link to the person's page.
func TestDMListsTodayAndPreviousDays(t *testing.T) {
	l := map[string][]string{}
	for _, pr := range groupPRs() {
		l[pr.key()+"|erin"] = []string{"2026-11-02"}
	}
	p := groupPlanner(l)
	es := p.Plan(groupPRs())
	links := Links{BaseURL: "https://r", Secret: "s", Now: tuesday2pm}
	carol := dmFor(p, es, "carol", links)
	for _, want := range []string{
		"*Reviews assigned to you today: 1*\n• ABC-1234 (S): <u|cms#2036>, <u|catalog#2037>, <u|connect#2038> (open 8.4 days) · tier standard\n",
		"\nManage your reviews: <https://r/me?user=carol&sig=2026-12-03.",
	} {
		if !strings.Contains(carol, want) {
			t.Fatalf("carol's DM lacks %q:\n%s", want, carol)
		}
	}
	if strings.Contains(carol, "previous days") || strings.Contains(carol, "Reviews waiting on you") || strings.Contains(carol, "unit") ||
		strings.Contains(carol, "waiting") {
		t.Fatalf("carol's DM:\n%s", carol)
	}
	erin := dmFor(p, es, "erin", links)
	if !strings.Contains(erin, "*Reviews assigned to you from previous days: 1*\n• ABC-1234 (S): <u|cms#2036>, <u|catalog#2037>, <u|connect#2038> (open 8.4 days) · tier standard") ||
		!strings.Contains(erin, " · moved on to carol\n") || strings.Contains(erin, "assigned to you today") ||
		strings.Contains(erin, "I assigned this review to you and it moved on") || strings.Contains(erin, "Mute") ||
		!strings.Contains(erin, "Manage your reviews: <https://r/me?user=erin&sig=") {
		t.Fatalf("erin's DM:\n%s", erin)
	}
	// The link signs the login: carol's link doesn't open erin's page with buttons.
	sig := erin[strings.Index(erin, "user=erin&sig=")+len("user=erin&sig=") : len(erin)-1]
	if _, ok := links.ValidMe("erin", sig, tuesday2pm); !ok {
		t.Fatalf("erin's own link %q doesn't validate", sig)
	}
	if _, ok := links.ValidMe("carol", sig, tuesday2pm); ok {
		t.Fatal("erin's link validates for carol")
	}
}

// The previous-days list keeps a batch while any of its PRs is open, wherever it has moved, until they approve or
// request changes on any of its PRs (a comment isn't enough), any approval takes a PR out, or they
// decline it. A later move shows who has it now.
func TestPreviousDaysListGrowsUntilReviewedOrDeclined(t *testing.T) {
	l := map[string][]string{}
	for _, pr := range groupPRs() {
		l[pr.key()+"|erin"] = []string{"2026-10-29"}
		l[pr.key()+"|carol"] = []string{"2026-10-30"}
	}
	p := groupPlanner(l)
	es := p.Plan(groupPRs())
	got := p.Lists("erin", es)
	if len(got.Previous) != 1 || got.Previous[0].Status != "moved on to bob" || got.Previous[0].Day != "2026-10-29" || len(got.Today) != 0 {
		t.Fatalf("erin, two moves later: %+v", got)
	}
	if got := p.Lists("carol", es); len(got.Previous) != 1 || got.Previous[0].Status != "moved on to bob" {
		t.Fatalf("carol: %+v", got)
	}
	if got := p.Lists("bob", es); len(got.Today) != 1 || !got.Today[0].Pending || len(got.Previous) != 0 {
		t.Fatalf("bob, planned for today: %+v", got)
	}
	// One of its PRs merged: the batch is still open, with the rest.
	open := groupPRs()[1:]
	p = groupPlanner(l)
	es = p.Plan(open)
	if got := p.Lists("erin", es); len(got.Previous) != 1 || len(got.Previous[0].PRs) != 2 {
		t.Fatalf("after one merged: %+v", got)
	}
	// All merged or closed: gone.
	p = groupPlanner(l)
	if got := p.Lists("erin", p.Plan(nil)); len(got.Previous)+len(got.Today)+len(got.Passed) != 0 {
		t.Fatalf("after all closed: %+v", got)
	}
	// erin left a comment review on one of its PRs: that PR is its author's now, and the batch
	// stays with the other two (it lists only the PRs still hers).
	prs := groupPRs()
	prs[2].Facts.Reviews = []Review{rv("erin", "COMMENTED", at(31, 15))}
	p = groupPlanner(l)
	if got := p.Lists("erin", p.Plan(prs)); len(got.Previous) != 1 || len(got.Previous[0].PRs) != 2 {
		t.Fatalf("after erin commented: %+v", got)
	}
	// A plain conversation comment isn't a review: all three stay.
	prs[2].Facts.Reviews = nil
	prs[2].Facts.Comments = []Activity{act("erin", at(31, 15))}
	p = groupPlanner(l)
	if got := p.Lists("erin", p.Plan(prs)); len(got.Previous) != 1 || len(got.Previous[0].PRs) != 3 {
		t.Fatalf("after erin's conversation comment: %+v", got)
	}
	// erin requested changes on one (after she was assigned it): that PR is with its author, the rest stays hers.
	prs[2].Facts.Reviews = []Review{rv("erin", "CHANGES_REQUESTED", at(31, 15))}
	p = groupPlanner(l)
	if got := p.Lists("erin", p.Plan(prs)); len(got.Previous) != 1 || len(got.Previous[0].PRs) != 2 {
		t.Fatalf("after erin requested changes: %+v", got)
	}
	// Every PR reviewed: gone.
	for i := range prs {
		prs[i].Facts.Reviews = []Review{rv("erin", "COMMENTED", at(31, 15))}
	}
	p = groupPlanner(l)
	if got := p.Lists("erin", p.Plan(prs)); len(got.Previous)+len(got.Today) != 0 {
		t.Fatalf("after erin reviewed every PR: %+v", got)
	}
	for i := range prs {
		prs[i].Facts.Reviews = nil
	}
	// Someone else approved one of its PRs: the batch stays only for the other two, everywhere.
	prs[2].Facts.Reviews = []Review{rv("dana", "APPROVED", at(31, 15))}
	p = groupPlanner(l)
	es = p.Plan(prs)
	if got := p.Lists("erin", es); len(got.Previous) != 1 || len(got.Previous[0].PRs) != 2 {
		t.Fatalf("after dana approved one: %+v", got)
	}
	for _, e := range es {
		if e.PRKey() == prs[2].key() && e.Court == "reviewer" {
			t.Fatalf("the approved PR is still routed: %+v", e)
		}
	}
	// All of them approved: out of everyone's lists.
	prs = groupPRs()
	for i := range prs {
		prs[i].Facts.Reviews = []Review{rv("dana", "APPROVED", at(31, 15))}
	}
	p = groupPlanner(l)
	es = p.Plan(prs)
	for _, who := range []string{"erin", "carol", "bob"} {
		if got := p.Lists(who, es); len(got.Previous)+len(got.Today) != 0 {
			t.Fatalf("%s after all approved: %+v", who, got)
		}
	}
	// erin declined the whole batch: out of her lists, onto "passed on".
	p = groupPlanner(l)
	p.NotMe = map[string]bool{}
	for _, pr := range groupPRs() {
		p.NotMe[pr.key()+"|erin"] = true
	}
	if got := p.Lists("erin", p.Plan(groupPRs())); len(got.Previous) != 0 || len(got.Passed) != 1 || len(got.Passed[0].PRs) != 3 {
		t.Fatalf("after erin declined: %+v", got)
	}
	// erin declined one PR of it: that PR is passed on, she keeps the other two.
	p = groupPlanner(l)
	p.NotMe = map[string]bool{"acme/catalog#2037|erin": true}
	got = p.Lists("erin", p.Plan(groupPRs()))
	if len(got.Previous) != 1 || len(got.Previous[0].PRs) != 2 || len(got.Passed) != 1 || len(got.Passed[0].PRs) != 1 ||
		got.Passed[0].PRs[0].Key != "acme/catalog#2037" {
		t.Fatalf("after erin declined one PR: %+v", got)
	}
}

// Changes requested and pushed since goes back to the requester in the same lists, never called a re-review:
// "(updated after your requested changes)".
func TestChangesAddressedIsLabeled(t *testing.T) {
	pr := oldPRn(70)
	pr.Facts.Reviews = []Review{rv("bob", "CHANGES_REQUESTED", at(27, 9))}
	pr.Facts.LastCommitAt = at(28, 9)
	p := rulesPlanner(nil)
	es := p.Plan([]PlanPR{pr})
	if got := recipients(es); got != "bob/changes-addressed" {
		t.Fatalf("recipients %s", got)
	}
	msg := dmFor(p, es, "bob", Links{BaseURL: "https://r", Now: tuesday2pm})
	if !strings.Contains(msg, "*Reviews assigned to you today: 1*\n• <u|catalog#70> (S) x (updated after your requested changes) · tier standard\n") ||
		strings.Contains(msg, "re-review") {
		t.Fatalf("bob's DM:\n%s", msg)
	}
	if !strings.HasSuffix(msg, "Manage your reviews: <https://r/me?user=bob>") {
		t.Fatalf("no secret, no signature:\n%s", msg)
	}
}

// The DM's line limit applies to each list on its own, and the overflow points at the page. The tick holds the same
// lines back: seven batches new today show five and "and 2 more on your page"; the author section isn't squeezed.
func TestDMLimitPerList(t *testing.T) {
	store, slack := testStore(t), &fakeSlack{}
	var es []Entry
	for i := 0; i < 7; i++ {
		e := entriesFor("alice")[0]
		e.Number, e.Since = 500+i, e.Since.Add(time.Duration(i)*time.Minute)
		es = append(es, e)
	}
	for i := 0; i < 3; i++ {
		es = append(es, Entry{Recipient: "alice", Repo: "acme/catalog", Number: 600 + i, Court: "author", Role: "open-too-long",
			Ask: OpenTooLongAsk(7), Reason: "open 9 days", Since: es[0].Since})
	}
	st := settings(Live, "alice")
	tk := &Tick{Store: store, Sender: slack, Settings: st, Mode: Live, Now: tuesday2pm, RunID: "r1", People: people("alice"),
		Reread: noChange, RenderDM: func(login string, shown, over []Entry) string {
			var sh, ov []string
			for _, e := range shown {
				sh = append(sh, e.PRKey())
			}
			for _, e := range over {
				ov = append(ov, e.PRKey())
			}
			return strings.Join(sh, " ") + " | " + strings.Join(ov, " ")
		}}
	if _, err := tk.Run(es); err != nil {
		t.Fatal(err)
	}
	if len(slack.sent) != 1 || !strings.Contains(slack.sent[0], "acme/catalog#504 acme/catalog#600 acme/catalog#601 acme/catalog#602 | acme/catalog#505 acme/catalog#506") {
		t.Fatalf("dm = %q", slack.sent)
	}
	rows, _ := store.ListNagPlan("")
	held := 0
	for _, r := range rows {
		if r.SuppressedBy == "over-5" {
			held++
		}
	}
	if held != 2 {
		t.Fatalf("%d rows held over the limit, want 2", held)
	}
	// The rendered DM: five lines, then the overflow with the page link.
	p := rulesPlanner(nil)
	var prs []PlanPR
	for i := 0; i < 7; i++ {
		prs = append(prs, oldPRn(800+i))
	}
	p.Router = NewRouter(tuesday2pm, nil)
	plan := p.Plan(prs)
	var shown, over []Entry
	for i := range prs {
		e := Entry{Recipient: "carol", Repo: "acme/catalog", Number: 800 + i, Court: "reviewer"}
		if i < 5 {
			shown = append(shown, e)
		} else {
			over = append(over, e)
		}
	}
	msg := (Links{BaseURL: "https://r", Secret: "s", Now: tuesday2pm}).RenderDM("carol", p.DMView("carol", plan, shown, over))
	if !strings.Contains(msg, "*Reviews assigned to you today: 7*\n") || strings.Contains(msg, "unit") || strings.Count(msg, "\n• ") != 5 ||
		!strings.Contains(msg, "\nand 2 more on <https://r/me?user=carol&sig=") {
		t.Fatalf("DM:\n%s", msg)
	}
}

// The page's signature covers the user and its expiry; an action's covers the action, the user and the batch.
func TestMeSignatures(t *testing.T) {
	l := Links{BaseURL: "https://r", Secret: "s", Now: tuesday2pm}
	u := l.MeURL("erin")
	sig := u[strings.Index(u, "&sig=")+5:]
	until, ok := l.ValidMe("erin", sig, tuesday2pm.Add(29*24*time.Hour))
	if !ok || until != "2026-12-03" {
		t.Fatalf("valid link refused: %q %v", until, ok)
	}
	for name, bad := range map[string]func() bool{
		"other user":   func() bool { _, ok := l.ValidMe("carol", sig, tuesday2pm); return ok },
		"expired":      func() bool { _, ok := l.ValidMe("erin", sig, tuesday2pm.Add(32*24*time.Hour)); return ok },
		"later expiry": func() bool { _, ok := l.ValidMe("erin", "2027-12-03"+sig[10:], tuesday2pm); return ok },
		"other secret": func() bool { _, ok := (Links{Secret: "t"}).ValidMe("erin", sig, tuesday2pm); return ok },
		"no secret":    func() bool { _, ok := (Links{}).ValidMe("erin", sig, tuesday2pm); return ok },
		"no expiry":    func() bool { _, ok := l.ValidMe("erin", sig[11:], tuesday2pm); return ok },
		"other batch": func() bool {
			return l.ValidBatch(l.BatchSig("decline", "erin", "group:ABC-1", until), "decline", "erin", "group:ABC-2", until)
		},
		"other action": func() bool {
			return l.ValidBatch(l.BatchSig("decline", "erin", "group:ABC-1", until), "undo", "erin", "group:ABC-1", until)
		},
		"other login": func() bool {
			return l.ValidBatch(l.BatchSig("decline", "erin", "group:ABC-1", until), "decline", "carol", "group:ABC-1", until)
		},
		"page sig as action": func() bool { return l.ValidBatch(sig[11:], "decline", "erin", "group:ABC-1", until) },
	} {
		if bad() {
			t.Errorf("%s: accepted", name)
		}
	}
	if !l.ValidBatch(l.BatchSig("decline", "erin", "group:ABC-1", until), "decline", "erin", "group:ABC-1", until) {
		t.Fatal("a good action signature is refused")
	}
}

// A decline before the next digest is not a miss: it counts as declined.
func TestDeclineIsNotAMiss(t *testing.T) {
	now := time.Date(2026, 11, 6, 15, 0, 0, 0, time.UTC)
	listed := time.Date(2026, 11, 4, 19, 0, 0, 0, time.UTC)
	rows := []DigestRow{
		{Login: "erin", PR: "acme/catalog#1", Day: "2026-11-04", Role: "routed", Mode: "live", At: listed},
		{Login: "erin", PR: "acme/catalog#2", Day: "2026-11-04", Role: "routed", Mode: "live", At: listed},
	}
	fate := map[string]PRFate{"acme/catalog#1": {Author: "alice", Declined: map[string]time.Time{"erin": listed.Add(time.Hour)}}}
	rs := Routings(rows, fate, func(pr string) string { return pr }, now, func(string) *time.Location { return time.UTC })
	st := MissStats(rs, "2026-11-01")["erin"]
	if st.Declined != 1 || st.Missed != 1 || st.Routed != 2 || st.MissRate != 1 {
		t.Fatalf("stats %+v", st)
	}
	// Declined before the digest listed it: not a decline of that digest (it was a miss).
	fate["acme/catalog#2"] = PRFate{Author: "alice", Declined: map[string]time.Time{"erin": listed.Add(-time.Hour)}}
	rs = Routings(rows, fate, func(pr string) string { return pr }, now, func(string) *time.Location { return time.UTC })
	if st := MissStats(rs, "2026-11-01")["erin"]; st.Declined != 1 || st.Missed != 1 {
		t.Fatalf("stats %+v", st)
	}
}

// A DM line names the PRs of the batch the person was told about: a request for one PR of a ticket group names that
// PR, not the whole group, and never says "re-review".
func TestBatchLineNamesThePRsTold(t *testing.T) {
	p := groupPlanner(nil)
	plan := p.Plan(groupPRs())
	shown := []Entry{{Recipient: "erin", Repo: "acme/catalog", Number: 2037, Court: "reviewer", ReReview: true}}
	msg := (Links{BaseURL: "https://r", Now: tuesday2pm}).RenderDM("erin", p.DMView("erin", plan, shown, nil))
	if !strings.Contains(msg, "• ABC-1234 (S): <u|catalog#2037> (open 8.4 days) · tier standard\n") || strings.Contains(msg, "cms#2036") ||
		strings.Contains(msg, "re-review") {
		t.Fatalf("DM:\n%s", msg)
	}
}

// A batch someone has held since an earlier day (they acked it, so it didn't move on: a comment wouldn't have kept
// it) is under previous days, still theirs, not under today, and the tick's limit for it is the
// previous-days list's.
func TestHeldBatchIsStillYours(t *testing.T) {
	l := map[string][]string{}
	prs := groupPRs()
	acked := map[string]time.Time{}
	for i, pr := range prs {
		l[pr.key()+"|erin"] = []string{"2026-11-02"}
		prs[i].Facts.Comments = []Activity{act("erin", tuesday2pm.Add(-3*time.Hour))}
		acked[pr.key()+"|erin"] = tuesday2pm.Add(-26 * time.Hour)
	}
	p := groupPlanner(l)
	if got := recipients(p.Plan(prs)); !strings.HasPrefix(got, "carol/backup") {
		t.Fatalf("commented, not acked: %s, want it moved on", got)
	}
	p = groupPlanner(l)
	p.Acked = acked
	es := p.Plan(prs)
	if got := recipients(es); got != "erin/routed,erin/routed,erin/routed" || es[0].Held != "2026-11-02" || DMList(es[0]) != "previous" {
		t.Fatalf("recipients %s, held %q", got, es[0].Held)
	}
	msg := dmFor(p, es, "erin", Links{BaseURL: "https://r", Now: tuesday2pm})
	if !strings.Contains(msg, "*Reviews assigned to you from previous days: 1*\n• ABC-1234 (S): ") ||
		!strings.Contains(msg, " · still yours\n") || strings.Contains(msg, "assigned to you today") {
		t.Fatalf("erin's DM:\n%s", msg)
	}
}

// A requested PR walks alone, but its batch lands in one DM list: erin, asked to review two PRs of ABC-1234, held
// one since yesterday, so the whole batch is under previous days, once.
func TestNamedBatchIsInOneList(t *testing.T) {
	prs := groupPRs()
	for i := range prs[:2] {
		prs[i].Facts.Requested = []string{"erin"}
	}
	prs[0].Facts.Comments = []Activity{act("erin", tuesday2pm.Add(-3*time.Hour))}
	p := groupPlanner(map[string][]string{prs[0].key() + "|erin": {"2026-11-02"}})
	es := p.Plan(prs)
	msg := dmFor(p, es, "erin", Links{BaseURL: "https://r", Now: tuesday2pm})
	// One list, never today and previous days both. A conversation comment isn't acting, so cms#2036 (held since
	// yesterday) moved on to carol: the DM says so on its own line rather than leaving it out.
	if !strings.Contains(msg, "from previous days: 2*") || strings.Contains(msg, "assigned to you today") ||
		!strings.Contains(msg, "<u|catalog#2037>, <u|connect#2038> (open 8.4 days) · tier standard · still yours") ||
		!strings.Contains(msg, "<u|cms#2036> (open 8.4 days) · tier standard · moved on to carol") {
		t.Fatalf("erin's DM:\n%s", msg)
	}
}

// A comment review is a review: a batch listed before her comment review that day lists only the PRs
// still hers. An approval on a PR of the batch that has since merged no longer takes the rest out of her lists: the
// batch lists the PRs still in her court.
func TestAssignedAfterSameDayReviewAndMergedReviews(t *testing.T) {
	prs := groupPRs()
	reviewAt := time.Date(2026, 11, 2, 15, 0, 0, 0, time.UTC) // 10:00 New York
	prs[1].Facts.Reviews = []Review{rv("erin", "COMMENTED", reviewAt)}
	h := map[string][]string{prs[1].key() + "|erin": {"2026-11-02"}, prs[0].key() + "|erin": {"2026-11-02"}}
	p := groupPlanner(nil)
	p.History, p.HistoryAt = h, map[string]time.Time{prs[1].key() + "|erin|2026-11-02": reviewAt.Add(-time.Hour)}
	plan := p.Plan(prs)
	got0 := p.Lists("erin", plan)
	if len(got0.Previous) != 1 || got0.Previous[0].Day != "2026-11-02" || got0.Previous[0].Updated {
		t.Fatalf("listed before her comment review that day: %+v", got0)
	}
	for _, pr := range got0.Previous[0].PRs {
		if pr.Key == prs[1].key() {
			t.Fatalf("the PR she reviewed is still listed: %+v", got0)
		}
	}
	if false {
	}
	// Assigned all three; she approved cms#2036, which merged: the other two stay in her lists.
	h = map[string][]string{}
	for _, pr := range groupPRs() {
		h[pr.key()+"|erin"] = []string{"2026-11-02"}
	}
	p = groupPlanner(nil)
	p.History = h
	p.GroupReviews = map[string][]Review{"group:ABC-1234": {rv("erin", "APPROVED", time.Date(2026, 11, 2, 20, 0, 0, 0, time.UTC))}}
	got := p.Lists("erin", p.Plan(groupPRs()[1:]))
	if len(got.Previous) != 1 || len(got.Previous[0].PRs) != 2 {
		t.Fatalf("after reviewing a PR that merged: %+v", got)
	}
}
