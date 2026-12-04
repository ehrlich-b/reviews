package nag

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// A group's size is S (up to 200 lines) 1 unit, M (up to 800) 2, L 3.
func TestSizeBuckets(t *testing.T) {
	for _, c := range []struct {
		lines, units int
		label        string
	}{{0, 1, "S"}, {200, 1, "S"}, {201, 2, "M"}, {800, 2, "M"}, {801, 3, "L"}, {13253, 3, "L"}} {
		if Units(c.lines) != c.units || SizeLabel(c.lines) != c.label {
			t.Errorf("%d lines: %d %s, want %d %s", c.lines, Units(c.lines), SizeLabel(c.lines), c.units, c.label)
		}
	}
}

// Reviews done and demand count each review group once, weighed by its size: a ticket's three PRs reviewed by one
// person are one group, not three PRs; a lone 900-line PR is worth three typo fixes.
func TestLoadCountsGroupsInUnits(t *testing.T) {
	now := at(30, 12)
	var h []HistoryPR
	for i := 0; i < 3; i++ { // ABC-1: 3 PRs, 300 lines: M
		p := hist("acme/catalog", 1+i, "alice", at(20, 9), []string{"a.go"}, "bob")
		p.Group, p.Lines = "ABC-1", 100
		h = append(h, p)
	}
	for i := 0; i < 3; i++ { // three lone 10-line PRs: S each
		p := hist("acme/catalog", 10+i, "alice", at(21, 9), []string{"b.go"}, "carol")
		p.Lines = 10
		h = append(h, p)
	}
	big := hist("acme/catalog", 20, "alice", at(22, 9), []string{"c.go"}, "dana") // lone and L
	big.Lines = 900
	h = append(h, big)
	r := NewRouter(now, h)
	if r.Needing != 2+3+3 {
		t.Fatalf("needing %d units, want 8 (ABC-1 once as M, three S, one L)", r.Needing)
	}
	if r.Reviewed["bob"] != 2 || r.Reviewed["carol"] != 3 || r.Reviewed["dana"] != 3 {
		t.Fatalf("reviewed %v: want bob 2 (one M group), carol 3 (three S), dana 3 (one L)", r.Reviewed)
	}
	if r.Authored["alice"] != 8 {
		t.Fatalf("authored %v", r.Authored)
	}
	// Owes = target - done, both in units.
	s := r.Rank("acme/catalog", "alice", nil, "standard", nil, nil)
	for _, x := range s {
		if x.Done != float64(r.Reviewed[x.Login]) || x.Owes != r.Even()-x.Done {
			t.Fatalf("%+v: owes isn't the even share minus units done", x)
		}
	}
}

// The cap is 4 units newly routed a day: an L group (3) leaves room for an S PR, not an M one, which goes to the
// next person instead. What the plan hands someone counts toward their done in units.
func TestCapCountsUnits(t *testing.T) {
	p := groupPlanner(nil)
	g := groupPRs()
	for i := range g {
		g[i].Lines = 400 // 1,200 lines: L
	}
	m := oldPRn(3000)
	m.Repo, m.Lines = "acme/connect", 300 // M
	m.Facts.CreatedAt = m.Facts.CreatedAt.Add(time.Hour)
	m.Facts.LastCommitAt = m.Facts.CreatedAt
	s := oldPRn(3001)
	s.Repo, s.Lines = "acme/connect", 40 // S
	s.Facts.CreatedAt = m.Facts.CreatedAt.Add(time.Hour)
	s.Facts.LastCommitAt = s.Facts.CreatedAt
	who := map[int]string{}
	for _, e := range p.Plan(append(g, m, s)) {
		who[e.Number] = e.Recipient
	}
	if who[2036] != "erin" || who[3000] == "erin" || who[3001] != "erin" || p.NewToday["erin"] != 4 {
		t.Fatalf("routed %v, new today %v: want erin the L group and the S PR (4 units), the M PR to someone else", who, p.NewToday)
	}
	if p.Handed["erin"] != 4 {
		t.Fatalf("handed %v: want erin 4 units", p.Handed)
	}
}

// Entries carry their group's size, and the DM line says it: "ABC-1234 (M): cms#2036, ...".
func TestDMLineShowsSize(t *testing.T) {
	p := groupPlanner(nil)
	g := groupPRs()
	for i := range g {
		g[i].Lines = 150 // 450: M
	}
	es := p.Plan(g)
	if es[0].Size != "M" || es[0].Units != 2 || es[0].Lines != 450 {
		t.Fatalf("entry %+v", es[0])
	}
	msg := (Links{BaseURL: "https://r"}).Render("erin", es, 0)
	if !strings.Contains(msg, "• ABC-1234 (M): <") {
		t.Fatalf("render:\n%s", msg)
	}
}

// The DM's limit counts lines: a group is one line however many PRs it has, and "and N more" counts lines too.
func TestDMLimitCountsLines(t *testing.T) {
	var es []Entry
	since := at(20, 9)
	for i := 0; i < 5; i++ { // one group of five PRs: one line
		es = append(es, Entry{Recipient: "chuck", Repo: "acme/catalog", Number: i + 1, Court: "reviewer", Since: since,
			Group: "group:ABC-1", GroupLabel: "ABC-1"})
	}
	for i := 0; i < 3; i++ { // a second group, three PRs: one line
		es = append(es, Entry{Recipient: "chuck", Repo: "acme/bolt", Number: i + 1, Court: "reviewer", Since: since.Add(time.Hour),
			Group: "group:ABC-2", GroupLabel: "ABC-2"})
	}
	for i := 0; i < 5; i++ { // five lone PRs
		es = append(es, Entry{Recipient: "chuck", Repo: "acme/agora", Number: i + 1, Court: "reviewer", Since: since.Add(time.Duration(2+i) * time.Hour)})
	}
	shown, more, moreLines := SplitDM(es)
	if len(shown) != 5+3+3 || len(more) != 2 || moreLines != 2 || DMLines(shown) != 5 {
		t.Fatalf("shown %d entries (%d lines), more %d entries / %d lines: want both groups and 3 lone PRs shown, 2 lines more",
			len(shown), DMLines(shown), len(more), moreLines)
	}
	msg := (Links{BaseURL: "https://r"}).Render("chuck", shown, moreLines)
	if strings.Count(msg, "• ") != 5 || !strings.Contains(msg, "and 2 more") {
		t.Fatalf("render:\n%s", msg)
	}
	// Past the limit, a group's PRs are one line of "and N more", not one each.
	shown, more, moreLines = SplitDM(append(es[8:], es[:8]...)) // the lone PRs first, by order, then the groups
	_ = shown
	if moreLines != 2 {
		t.Fatalf("more %d entries, %d lines", len(more), moreLines)
	}
}

// Path familiarity: the files someone wrote count at least as much as those they reviewed, and generated files
// count for nobody. carol wrote the hand-written file being changed; bob only ever reviewed regenerated protos.
func TestFamiliarityCountsAuthorsNotGeneratedFiles(t *testing.T) {
	now := at(30, 12)
	var h []HistoryPR
	for i := 0; i < 5; i++ {
		h = append(h, hist("acme/catalog", 100+i, "erin", at(20, 9), []string{"api/pb/billing.pb.go", "api/pb/mocks/billing.go"}, "bob"))
	}
	for i := 0; i < 3; i++ {
		h = append(h, hist("acme/catalog", 200+i, "carol", at(21, 9), []string{"billing/plans.go"}, "dana"))
		h = append(h, hist("acme/catalog", 300+i, "erin", at(19, 9), []string{"ui/x.go"}, "carol"))
	}
	r := NewRouter(now, h)
	path := map[string]float64{}
	for _, s := range r.Rank("acme/catalog", "erin", []string{"billing/plans.go", "api/pb/billing.pb.go", "api/pb/mocks/billing.go"}, "high", nil, nil) {
		path[s.Login] = s.Path
	}
	if path["carol"] != 1 || path["bob"] != 0 || path["dana"] != 1 {
		t.Fatalf("path %v: want carol (wrote it) and dana (reviewed it) 1, bob (generated files only) 0", path)
	}
	if got := r.Rank("acme/catalog", "erin", []string{"billing/plans.go"}, "high", nil, nil)[0].Login; got == "bob" {
		t.Fatal("bob sorts first on High from generated files")
	}
}

// A no-ticket group's moved-on line names its PRs, not "No ticket".
func TestMovedOnNamesANoTicketGroupsPRs(t *testing.T) {
	l := map[string][]string{}
	g := groupPRs()
	for i := range g {
		g[i].Group, g[i].GroupLabel = "posted:1762.5", "No ticket"
		l[g[i].key()+"|erin"] = []string{"2026-11-02"}
	}
	es := groupPlanner(l).Plan(g)
	var moved string
	for _, e := range es {
		if e.Role == "moved-on" {
			moved = e.Ask
		}
	}
	if moved != "I assigned this review to you and it moved on: cms#2036, catalog#2037, connect#2038 (now with carol)" {
		t.Fatalf("moved-on line %q", moved)
	}
}

// NAG_BOOSTS: the starter value parses; anything malformed is an error (the server then routes without boosts).
func TestParseBoosts(t *testing.T) {
	starter := `[{"login":"Remy7","paths":["catalog/billing/**","catalog/payments/**","catalog/checkout/**","connect/web/src/billing/**","connect/web/src/admin/pricing/**","cms/billing/**"],"weight":0.5}]`
	bs, err := ParseBoosts(starter)
	if err != nil || len(bs) != 1 || bs[0].Weight != 0.5 || bs[0].Label != "catalog/billing" {
		t.Fatalf("starter: %+v %v", bs, err)
	}
	for _, bad := range []string{`[{"login":"x","paths":["a/**"]}]`, `{"login":"x"}`, `[{"login":"x","paths":[],"weight":1}]`,
		`[{"login":"x","paths":["a/[**"],"weight":1}]`, `[{"login":"x","paths":["a/**"],"weight":1,"wieght":2}]`, `[{`} {
		if _, err := ParseBoosts(bad); err == nil {
			t.Errorf("%s: no error", bad)
		}
	}
	if bs, err := ParseBoosts(""); bs != nil || err != nil {
		t.Fatal("empty isn't no boosts")
	}
	for name, want := range map[string]bool{"catalog/billing/x.go": true, "catalog/billing/a/b/c.go": true, "catalog/billingx/a.go": false,
		"connect/web/src/billing/Rates.tsx": true, "catalog/checkout/svc.go": true, "cms/api/billing/x.go": false} {
		if got := len(BoostsFor(bs, []SizedFile{{Repo: "acme/" + strings.SplitN(name, "/", 2)[0], Path: strings.SplitN(name, "/", 2)[1], Lines: 1}})) > 0; got != want {
			t.Errorf("%s matched %v", name, got)
		}
	}
	// The boost is the weight times the matching share of the group's lines.
	a := BoostsFor(bs, []SizedFile{{Repo: "o/catalog", Path: "billing/a.go", Lines: 30}, {Repo: "o/catalog", Path: "server/x.go", Lines: 70}})
	if v := a["Remy7"]; fmt.Sprintf("%.2f %.2f", v.Value, v.Share) != "0.15 0.30" || v.String() != "boost +0.15 catalog/billing (30% of lines)" {
		t.Fatalf("applied %+v %q", v, v.String())
	}
	if s := (Applied{Value: 0.002, Share: 0.004, Label: "catalog/billing"}).String(); s != "boost +0.002 catalog/billing (0.4% of lines)" {
		t.Fatalf("a sliver: %q", s)
	}
}

// A boost orders the qualified people (the High-tier preference, fair-share ties) and says so on the line, but never
// adds a candidate and never takes anyone past the cap.
func TestBoostShapesRankingNotCapOrQualification(t *testing.T) {
	bs, _ := ParseBoosts(`[{"login":"bob","paths":["catalog/billing/**"],"weight":0.5},{"login":"zed","paths":["catalog/**"],"weight":5}]`)
	// With 8 more units of demand everyone is under target: carol owes the most, then dana, then bob.
	rulesPlanner := func(l map[string][]string) *Planner { return rulesPlannerDemand(l, 0, 8) }
	p := rulesPlanner(nil)
	p.Router.Boosts = bs
	pr := oldPRn(4000)
	pr.Tier = "high"
	pr.FileLines = map[string]int{"billing/plans.go": 100}
	pr.Facts.Files = []string{"billing/plans.go"}
	// With bob over target (no extra demand), his boost doesn't put him ahead of anyone under it (fair share first).
	over := rulesPlannerDemand(nil, 0, 0)
	over.Router.Boosts = bs
	if es := over.Plan([]PlanPR{pr}); es[0].Recipient != "carol" {
		t.Fatalf("boosted bob over target: %s %q", es[0].Recipient, es[0].Why)
	}
	es := p.Plan([]PlanPR{pr})
	if es[0].Recipient != "bob" || !strings.Contains(es[0].Why, "boost +0.50 catalog/billing (100% of lines)") || es[0].Boost == "" {
		t.Fatalf("high PR in bob's boosted area: %s %q", es[0].Recipient, es[0].Why)
	}
	for _, e := range es {
		if e.Recipient == "zed" || strings.Contains(e.Why, "zed") {
			t.Fatal("a boost added someone who isn't qualified")
		}
	}
	// Without the boost, nobody knows the file and the High PR goes by what they owe.
	if es := rulesPlanner(nil).Plan([]PlanPR{pr}); es[0].Recipient != "carol" {
		t.Fatalf("without the boost: %s", es[0].Recipient)
	}
	// bob at today's cap: the boosted PR falls to the next qualified person.
	p = rulesPlanner(nil)
	p.Router.Boosts = bs
	p.RoleDays = map[string][]string{}
	for i := 0; i < RoutedCap; i++ {
		p.RoleDays[fmt.Sprintf("acme/x#%d|bob|routed", i)] = []string{"2026-11-03"}
	}
	es = p.Plan([]PlanPR{pr})
	if es[0].Recipient == "bob" || !strings.Contains(es[0].Why, "skipped at today's cap: bob") {
		t.Fatalf("bob at the cap: %s %q", es[0].Recipient, es[0].Why)
	}
}

// The per-area view sums routings by person and repo area, once per area a routing's PRs touch.
func TestAreaStats(t *testing.T) {
	rs := []Routing{
		{Login: "robin", Day: "2026-11-05", Outcome: Acted, Hours: 2, PRs: []string{"o/catalog#1", "o/catalog#2"}},
		{Login: "robin", Day: "2026-11-06", Outcome: Missed, PRs: []string{"o/catalog#3"}},
		{Login: "robin", Day: "2026-10-01", Outcome: Missed, PRs: []string{"o/catalog#3"}}, // before the window
	}
	areas := map[string][]string{"o/catalog#1": {"catalog/billing"}, "o/catalog#2": {"catalog/billing", "catalog/server"}, "o/catalog#3": {"catalog/billing"}}
	got := AreaStats(rs, func(pr string) []string { return areas[pr] }, "2026-10-15")
	if len(got) != 2 || got[0] != (AreaStat{Login: "robin", Area: "catalog/billing", Routed: 2, Acted: 1, Missed: 1, MedianHours: 2}) ||
		got[1] != (AreaStat{Login: "robin", Area: "catalog/server", Routed: 1, Acted: 1, MedianHours: 2}) {
		t.Fatalf("%+v", got)
	}
	if Area("acme/catalog", "billing/plans.go") != "catalog/billing" || Area("acme/catalog", "go.mod") != "catalog" {
		t.Fatal("area")
	}
}

// The live tick applies the same line limit: chuck's two groups (5 PRs) are 2 of his 5 lines, so three more lone
// PRs fit (8 PRs on 5 lines) and only the sixth line goes into "and 1 more".
func TestTickLimitCountsLines(t *testing.T) {
	store, slack := testStore(t), &fakeSlack{}
	var es []Entry
	for i, g := range []string{"ABC-6643", "ABC-6643", "ABC-6643", "ABC-6687", "ABC-6687"} {
		e := entriesFor("alice")[0]
		e.Number, e.Group, e.GroupLabel = 300+i, "group:"+g, g
		es = append(es, e)
	}
	for i := 0; i < 4; i++ {
		e := entriesFor("alice")[0]
		e.Number, e.Since = 400+i, e.Since.Add(time.Duration(i+1)*time.Minute)
		es = append(es, e)
	}
	run(t, store, slack, settings(Live, "alice"), Live, es)
	// alice's DM, then (17:05) the admin's daily digest.
	if len(slack.sent) != 2 || slack.to()[1] != "U-admin-login" || strings.Count(slack.sent[0], "acme/catalog#") != 8 || !strings.Contains(slack.sent[0], "and 1 more") ||
		!strings.Contains(slack.sent[0], "acme/catalog#402") || strings.Contains(slack.sent[0], "acme/catalog#403") {
		t.Fatalf("dm = %q", slack.sent)
	}
	rows, _ := store.ListNagPlan("")
	for _, r := range rows {
		if r.Number == 403 && r.SuppressedBy != "over-5" {
			t.Fatalf("held PR row %+v", r)
		}
	}
}

// A group an earlier tick handed someone today keeps its size in their cap after it merges or shrinks: an L PR
// handed at 10:00 and merged by 11:00 still counts 3 units, so an L group at 11:00 goes to someone else.
func TestCapKeepsTheSizeOfWhatEarlierTicksHanded(t *testing.T) {
	g := groupPRs()
	for i := range g {
		g[i].Lines = 400 // L
	}
	p := groupPlanner(nil)
	p.RoleDays = map[string][]string{"acme/x#1|erin|routed": {"2026-11-03"}} // no longer in the plan
	p.PRLines = func(pk string) int {
		if pk == "acme/x#1" {
			return 900
		}
		return 0
	}
	es := p.Plan(g)
	if es[0].Recipient == "erin" || p.NewToday["erin"] != 3 {
		t.Fatalf("%s took the group, erin new today %d: want erin's merged L PR to hold 3 units", es[0].Recipient, p.NewToday["erin"])
	}
	// Without its size it counts 1, as before, and erin has room.
	p = groupPlanner(nil)
	p.RoleDays = map[string][]string{"acme/x#1|erin|routed": {"2026-11-03"}}
	if es := p.Plan(groupPRs()); es[0].Recipient != "erin" {
		t.Fatalf("without a size: %s", es[0].Recipient)
	}
}
