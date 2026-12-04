package nag

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// liveFixture is a day of PRs in one repo: routed first reviews, a High request, an author with more than five
// PRs waiting on them, a stale PR, an approved one and a re-review.
func liveFixture(now time.Time) (*Planner, []PlanPR) {
	ny := loadLocation(DefaultTZ)
	day := func(d int) time.Time { return time.Date(2026, 11, 3, 11, 0, 0, 0, ny).AddDate(0, 0, -d) }
	reviewers := []string{"r1", "r2", "r3", "r4", "r5", "r6"}
	var hist []HistoryPR
	for i := 0; i < 40; i++ {
		h := HistoryPR{Repo: "o/a", Number: 1000 + i, Author: []string{"a1", "a2", "r1", "r2"}[i%4],
			MergedAt: day(1 + i%50), Files: []string{fmt.Sprintf("pkg%d/f%d.go", i%3, i%5)},
			Reviewers: map[string]time.Time{}}
		for j := 0; j <= i%3; j++ {
			l := reviewers[(i+j)%len(reviewers)]
			if l != h.Author {
				h.Reviewers[l] = h.MergedAt.Add(-time.Hour)
			}
		}
		hist = append(hist, h)
	}
	// Demand nobody has reviewed yet: with it the even share is realistic and nobody is over the over-target guard,
	// so the fixture keeps exercising routing, the DM limit and windows.
	hist = append(hist, waitingDemand(30)...)
	var prs []PlanPR
	add := func(n int, tier string, f Facts) {
		prs = append(prs, PlanPR{Repo: "o/a", Number: n, Title: fmt.Sprintf("PR <%d> & co", n), URL: fmt.Sprintf("http://x/%d", n), Tier: tier, Facts: f})
	}
	for n := 1; n <= 7; n++ {
		add(n, "", Facts{Author: "a1", AuthorKind: "human", CreatedAt: day(2 + n%3), Files: []string{fmt.Sprintf("pkg%d/f1.go", n%3)}})
	}
	add(8, "high", Facts{Author: "a2", AuthorKind: "human", CreatedAt: day(1), Requested: []string{"r6"}})
	for n := 9; n <= 15; n++ {
		add(n, "", Facts{Author: "a2", AuthorKind: "human", CreatedAt: day(9), LastCommitAt: day(8),
			Reviews: []Review{{Login: "r1", State: "CHANGES_REQUESTED", At: day(3 + n%4)}}})
	}
	add(16, "", Facts{Author: "a1", AuthorKind: "human", CreatedAt: day(30)})
	add(17, "high", Facts{Author: "a3", AuthorKind: "human", CreatedAt: day(6), LastCommitAt: day(5),
		Reviews: []Review{{Login: "r2", State: "APPROVED", At: day(2)}}})
	add(18, "", Facts{Author: "a3", AuthorKind: "human", CreatedAt: day(6), LastCommitAt: day(2),
		Reviews: []Review{{Login: "r3", State: "CHANGES_REQUESTED", At: day(4)}}})
	pp := map[string]Person{}
	for _, l := range append(reviewers, "a1", "a2", "a3", "admin-login") {
		pp[l] = Person{SlackID: "U-" + l, TZ: DefaultTZ}
	}
	pp["r4"] = Person{SlackID: "U-r4", TZ: "America/Los_Angeles"}
	p := &Planner{Now: now, Router: NewRouter(now, hist), People: pp, Admin: "admin-login", OpenDays: 7,
		NotMe: map[string]bool{"o/a#3|r5": true}}
	return p, prs
}

// The live tick's decisions on the fixture, every 5 minutes through Tuesday 11/3: each nag_plan row and each DM.
// testdata/live_golden.txt was written by the code before due times and send times existed.
func TestLiveTickUnchanged(t *testing.T) {
	store := testStore(t)
	slack := &fakeSlack{}
	ny := loadLocation(DefaultTZ)
	allow := map[string]bool{}
	var pp map[string]Person
	for m := 9 * 60; m < 18*60; m += 5 {
		now := time.Date(2026, 11, 3, m/60, m%60, 0, 0, ny)
		p, prs := liveFixture(now)
		pp = p.People
		for l := range pp {
			allow[l] = true
		}
		tick := &Tick{Store: store, Sender: slack, Settings: Settings{Mode: Live, AdminLogin: "admin-login", Allowlist: allow},
			Mode: Live, Now: now, RunID: fmt.Sprint(m), People: pp, Reread: noChange,
			Render: Links{BaseURL: "https://r", Secret: "s", Now: now}.Render}
		if _, err := tick.Run(p.Plan(prs)); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := store.ListNagPlan("")
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, r := range rows {
		lines = append(lines, fmt.Sprintf("%s %s %s#%d %s/%s send=%v by=%s %s", r.At, r.Recipient, r.Repo, r.Number, r.Court, r.Role, r.WouldSend, r.SuppressedBy, r.Reason))
	}
	sort.Strings(lines)
	got := strings.Join(lines, "\n") + "\n--- DMs\n" + strings.Join(slack.sent, "\n---\n") + "\n"
	path := filepath.Join("testdata", "live_golden.txt")
	if os.Getenv("UPDATE_GOLDEN") != "" {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Fatalf("live tick changed:\n%s", got)
	}
	if len(slack.sent) < 3 || !strings.Contains(got, "over-5") || !strings.Contains(got, "window") {
		t.Fatalf("fixture doesn't exercise the DM limit and windows:\n%s", got)
	}
}
