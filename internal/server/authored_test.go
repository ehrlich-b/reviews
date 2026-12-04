package server

import (
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/nag"
	"github.com/ehrlich-b/reviews/internal/stats"
)

// "Open authored PRs": per author, open non-draft policy-repo PRs, average age since opened, the oldest,
// and how many were posted in #reviews since the start date; elm-b folds into ivy, bots and drafts are out,
// and the oldest average comes first.
func TestAuthoredRows(t *testing.T) {
	stats.SetAliases("elm-b=ivy")
	t.Cleanup(func() { delete(stats.Aliases, "elm-b") })
	now := time.Date(2026, 11, 12, 13, 0, 0, 0, time.UTC)
	ago := func(days int) string { return now.AddDate(0, 0, -days).Format(time.RFC3339) }
	facts := func(author, kind, created string) *string {
		s := `{"author":"` + author + `","author_kind":"` + kind + `","created_at":"` + created + `"}`
		return &s
	}
	pr := func(repo string, n int, author, kind string, days int, draft bool) *db.PullRequest {
		return &db.PullRequest{Repo: repo, Number: n, Author: author, URL: "u" + repo, Draft: draft, CreatedAt: ago(days),
			Facts: facts(author, kind, ago(days))}
	}
	prs := []*db.PullRequest{
		pr("o/catalog", 1, "ivy", "human", 2, false),
		pr("o/catalog", 2, "elm-b", "human", 10, false), // folds into ivy: 2 PRs, average 6 days
		pr("o/bolt", 3, "alice", "human", 20, false),
		pr("o/bolt", 4, "alice", "human", 30, true),        // draft: out
		pr("o/bolt", 5, "renovate[bot]", "bot", 90, false), // bot: out
		pr("o/other", 6, "alice", "human", 100, false),     // not a policy repo: out
		pr("o/catalog", 7, "carol", "human", 1, false),
	}
	policy := func(r string) bool { return r != "o/other" }
	posted := &nag.Posted{Since: now.AddDate(0, 0, -8), At: map[string]time.Time{
		"o/catalog#1": now.AddDate(0, 0, -1), "o/catalog#2": now.AddDate(0, 0, -9), "o/bolt#3": now.AddDate(0, 0, -3)}}
	rows := authoredRows(prs, policy, posted, now)
	if len(rows) != 3 || rows[0].Login != "alice" || rows[1].Login != "ivy" || rows[2].Login != "carol" {
		t.Fatalf("rows %+v", rows)
	}
	a, b := rows[0], rows[1]
	if a.Open != 1 || a.AvgDays != 20 || a.Oldest != "bolt#3" || a.Posted != "1" || a.Bar != 100 {
		t.Fatalf("alice %+v", a)
	}
	if b.Open != 2 || math.Abs(b.AvgDays-6) > 1e-9 || b.Oldest != "catalog#2" || b.OldestDays != 10 || b.Posted != "1" || b.Bar != 30 {
		t.Fatalf("ivy %+v", b)
	}
	if rows := authoredRows(prs, policy, nil, now); rows[0].Posted != "-" {
		t.Fatalf("no gate: %+v", rows[0])
	}
}

// /metrics carries the miss series, and /nag its Misses section with the definitions, from shadow's would-have
// digests: bob was listed catalog#10 on Monday and didn't review it before Tuesday's digest; catalog#11 was reviewed by
// bob after Tuesday's digest.
func TestMissMetricsAndPage(t *testing.T) {
	s, _ := bootedServer(t, nag.Settings{Mode: nag.Shadow, AdminLogin: "admin-login"})
	rows := []db.NagPlanRow{
		{RunID: "a", At: "2026-11-02T19:00:00Z", Day: "2026-11-02", Mode: "shadow", Recipient: "bob", Repo: "acme/catalog", Number: 10,
			Court: "reviewer", Role: "routed", WouldSend: true},
		{RunID: "b", At: "2026-11-03T19:00:00Z", Day: "2026-11-03", Mode: "shadow", Recipient: "bob", Repo: "acme/catalog", Number: 11,
			Court: "reviewer", Role: "routed", WouldSend: true},
	}
	if err := s.store.InsertNagPlan(rows); err != nil {
		t.Fatal(err)
	}
	if err := s.store.UpsertStatsPRs([]db.StatsPR{{Repo: "acme/catalog", Number: 11, Author: "alice", AuthorKind: "human",
		CreatedAt: "2026-10-01T00:00:00Z", ReadyAt: "2026-10-01T00:00:00Z", Source: "gitea",
		Reviews: []db.StatsReview{{Key: "r1", Reviewer: "bob", ReviewerKind: "human", State: "APPROVED", SubmittedAt: "2026-11-03T21:00:00Z"}}},
		{Repo: "acme/catalog", Number: 10, Author: "alice", AuthorKind: "human", CreatedAt: "2026-10-01T00:00:00Z",
			ReadyAt: "2026-10-01T00:00:00Z", Source: "gitea"}}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 4, 15, 0, 0, 0, time.UTC)
	var b strings.Builder
	if err := s.writeMissMetrics(&b, now); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"# TYPE reviews_nag_routed_total counter", `reviews_nag_routed_total{login="bob"} 2`,
		`reviews_nag_acted_total{login="bob"} 1`, `reviews_nag_missed_total{login="bob"} 1`,
		"# TYPE reviews_nag_time_to_act_hours histogram", `reviews_nag_time_to_act_hours_bucket{le="2"} 1`,
		`reviews_nag_time_to_act_hours_count 1`} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("metrics missing %q:\n%s", want, b.String())
		}
	}
	rr := httptest.NewRecorder()
	s.handleMetrics(rr, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if !strings.Contains(rr.Body.String(), "reviews_nag_missed_total") {
		t.Fatal("/metrics lacks the miss series")
	}
	_, html := nagPageAt(t, s, now)
	for _, want := range []string{"Misses", "before their next digest", "Open authored PRs", `<th class="n">acked</th>`,
		`id="older-30"`, "Passed on <span", "Acked <span"} {
		if !strings.Contains(html, want) {
			t.Errorf("/nag missing %q", want)
		}
	}
	// "shadow" stays only on the Status line that says the mode, not in section titles.
	for _, h := range regexp.MustCompile(`<div class="section-header">[^\n]*`).FindAllString(html, -1) {
		if strings.Contains(h, "shadow") || strings.Contains(h, "re-review") {
			t.Errorf("/nag section title %q", h)
		}
	}
	if strings.Contains(html, "shadow nag") || strings.Contains(html, "re-reviews acted") {
		t.Error("/nag still titled shadow, or has the re-review column")
	}
}
