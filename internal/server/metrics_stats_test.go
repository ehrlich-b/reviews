package server

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
)

// The review-load series are on the unauthenticated /metrics and never name a person; the per-person page and the
// digest preview need the admin cookie.
func TestStatsSeriesAndAdminPages(t *testing.T) {
	store, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now().UTC()
	at := func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339) }
	no := false
	if err := store.UpsertStatsPRs([]db.StatsPR{
		{Repo: "acme/catalog", Number: 1, Author: "alice-author", AuthorKind: "human", CreatedAt: at(240 * time.Hour),
			ReadyAt: at(240 * time.Hour), MergedAt: at(200 * time.Hour), ClosedAt: at(200 * time.Hour), Draft: &no, MergeKnown: true,
			Lines: 500, SizeLines: 450, Source: "gitea", Reviews: []db.StatsReview{
				{Key: "r1", Reviewer: "bob-reviewer", ReviewerKind: "human", State: "APPROVED", SubmittedAt: at(230 * time.Hour)}}},
		{Repo: "acme/catalog", Number: 2, Author: "bob-reviewer", AuthorKind: "human", CreatedAt: at(400 * time.Hour),
			ReadyAt: at(400 * time.Hour), Draft: &no, MergeKnown: true, Lines: 10, SizeLines: 10, Source: "gitea"},
		{Repo: "acme/connect", Number: 3, Author: "carol-author", AuthorKind: "human", CreatedAt: at(10 * time.Hour),
			ReadyAt: at(10 * time.Hour), Lines: 10, SizeLines: 10, Source: "gitea", MergeKnown: true},
	}); err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store, adminToken: "secret", mux: http.NewServeMux()}
	s.routes()

	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, httptest.NewRequest("GET", "/metrics", nil))
	body := rr.Body.String()
	for _, want := range []string{
		`reviews_stats_unknown_prs{fact="draft"} 1`,
		`reviews_waiting_prs{business_days="10-20"} 1`,
		`reviews_unreviewed_merged_prs{repo="catalog"} 0`,
		`reviews_repo_qualified_reviewers{repo="catalog"} 0`,
		`reviews_pr_size_over_400_share 0.500`,
		`reviews_approvals_without_comment_share 1.000`,
		`reviews_time_to_first_review_business_hours_by_repo{repo="catalog",quantile="0.5"}`,
		`# TYPE reviews_review_load_gini gauge`,
		`reviews_first_review_sla_waiting_prs{business_hours="4"} 1`,
		`reviews_first_review_sla_missed_prs{business_hours="4"} `,
		`reviews_review_load_top_share{top="5"} 1.000`,
		`reviews_reviewers 1`,
		`reviews_waiting_over_30_days_prs 0`,
		`reviews_merged_recent_prs{team="_unassigned",days="30"} 1`,
		`reviews_merged_recent_prs{team="_unassigned",days="7"} 0`,
		`reviews_approvals_without_comment_share_by_reviewer{quantile="1"} 1.000`,
		`reviews_needs_review_prs_per_week{scope="code"} `,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics missing %q", want)
		}
	}
	for _, login := range []string{"alice-author", "bob-reviewer", "carol-author"} {
		if strings.Contains(body, login) {
			t.Errorf("/metrics names %s", login)
		}
	}

	for page, want := range map[string]string{"/admin/review-load": "bob-reviewer", "/admin/digest": "acme/catalog#2"} {
		rr = httptest.NewRecorder()
		s.ServeHTTP(rr, httptest.NewRequest("GET", page, nil))
		if rr.Code != 401 {
			t.Errorf("%s without auth: %d", page, rr.Code)
		}
		req := httptest.NewRequest("GET", page, nil)
		req.AddCookie(&http.Cookie{Name: "reviews_admin", Value: s.signAdminToken(time.Now().Add(time.Hour))})
		rr = httptest.NewRecorder()
		s.ServeHTTP(rr, req)
		if rr.Code != 200 || !strings.Contains(rr.Body.String(), want) {
			t.Errorf("%s with auth: %d %q", page, rr.Code, rr.Body.String())
		}
	}
}
