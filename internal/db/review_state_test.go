package db

import (
	"fmt"
	"path/filepath"
	"testing"
)

func reviewStateOpenStore(t *testing.T) *Store {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "review_state.db")
	store, err := Open(dsn)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func reviewStateSamplePR(repo string, number int, headSHA *string) *PullRequest {
	return &PullRequest{
		Repo:         repo,
		Number:       number,
		Title:        fmt.Sprintf("PR %s/%d", repo, number),
		Author:       "review-state-author",
		URL:          fmt.Sprintf("https://github.com/%s/pull/%d", repo, number),
		CreatedAt:    "2026-01-01T00:00:00Z",
		UpdatedAt:    "2026-01-01T00:00:00Z",
		TriageBucket: "needs-review",
		SyncedAt:     "2026-01-01T00:00:00Z",
		HeadSHA:      headSHA,
	}
}

func TestReviewStateMigration011(t *testing.T) {
	dir := t.TempDir()
	dsn := filepath.Join(dir, "migrate.db")

	s1, err := Open(dsn)
	if err != nil {
		t.Fatalf("first open: %v", err)
	}

	var count int
	if err := s1.db.QueryRow("SELECT COUNT(*) FROM schema_migrations WHERE version = '011_review_state.sql'").Scan(&count); err != nil {
		t.Fatalf("count 011 migration: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected 011_review_state.sql applied exactly once, got %d", count)
	}

	var headSHAInPRs int
	if err := s1.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('pull_requests') WHERE name = 'head_sha'").Scan(&headSHAInPRs); err != nil {
		t.Fatalf("check head_sha column: %v", err)
	}
	if headSHAInPRs != 1 {
		t.Fatalf("expected head_sha column on pull_requests, got %d", headSHAInPRs)
	}

	var reviewStateCols int
	if err := s1.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('review_state')").Scan(&reviewStateCols); err != nil {
		t.Fatalf("check review_state table: %v", err)
	}
	if reviewStateCols != 6 {
		t.Fatalf("expected review_state to have 6 columns, got %d", reviewStateCols)
	}

	if err := s1.Close(); err != nil {
		t.Fatalf("close first store: %v", err)
	}

	s2, err := Open(dsn)
	if err != nil {
		t.Fatalf("second open: %v", err)
	}
	defer s2.Close()

	var count2 int
	if err := s2.db.QueryRow("SELECT COUNT(*) FROM schema_migrations WHERE version = '011_review_state.sql'").Scan(&count2); err != nil {
		t.Fatalf("count 011 migration after reopen: %v", err)
	}
	if count2 != 1 {
		t.Fatalf("expected 011_review_state.sql still applied exactly once, got %d", count2)
	}

	var rsCount int
	if err := s2.db.QueryRow("SELECT COUNT(*) FROM review_state").Scan(&rsCount); err != nil {
		t.Fatalf("count review_state rows: %v", err)
	}
	if rsCount != 0 {
		t.Fatalf("expected empty review_state, got %d rows", rsCount)
	}
}

func TestReviewStateHeadSHARoundTrip(t *testing.T) {
	store := reviewStateOpenStore(t)

	sha := "sha-roundtrip-set"
	if err := store.UpsertPR(reviewStateSamplePR("acme", 10, &sha)); err != nil {
		t.Fatalf("upsert PR with head_sha: %v", err)
	}
	if err := store.UpsertPR(reviewStateSamplePR("acme", 11, nil)); err != nil {
		t.Fatalf("upsert PR without head_sha: %v", err)
	}

	prs, err := store.ListPRs()
	if err != nil {
		t.Fatalf("list PRs: %v", err)
	}
	if len(prs) != 2 {
		t.Fatalf("expected 2 PRs, got %d", len(prs))
	}
	for _, pr := range prs {
		switch pr.Number {
		case 10:
			if pr.HeadSHA == nil || *pr.HeadSHA != sha {
				t.Fatalf("PR 10: expected head_sha %q, got %v", sha, pr.HeadSHA)
			}
		case 11:
			if pr.HeadSHA != nil {
				t.Fatalf("PR 11: expected nil head_sha, got %q", *pr.HeadSHA)
			}
		default:
			t.Fatalf("unexpected PR number %d", pr.Number)
		}
	}
}

func TestReviewStateGetAbsent(t *testing.T) {
	store := reviewStateOpenStore(t)

	rs, err := store.GetReviewState("acme", 42)
	if err != nil {
		t.Fatalf("get review state: %v", err)
	}
	if rs != nil {
		t.Fatalf("expected (nil, nil) for absent PR, got %+v", rs)
	}
}

func TestReviewStateRecordReviewReplaces(t *testing.T) {
	store := reviewStateOpenStore(t)

	if err := store.RecordReview("acme", 7, "sha-first", "approve", "lgtm", "2026-01-01T10:00:00Z"); err != nil {
		t.Fatalf("first record: %v", err)
	}
	notes := "follow-up changes"
	if err := store.RecordReview("acme", 7, "sha-second", "changes", notes, "2026-01-02T10:00:00Z"); err != nil {
		t.Fatalf("second record: %v", err)
	}

	states, err := store.ListReviewStates()
	if err != nil {
		t.Fatalf("list review states: %v", err)
	}
	if len(states) != 1 {
		t.Fatalf("expected exactly one review_state row, got %d", len(states))
	}
	rs := states[0]
	if rs.Repo != "acme" || rs.Number != 7 {
		t.Fatalf("unexpected row key %s#%d", rs.Repo, rs.Number)
	}
	if rs.HeadSHA != "sha-second" || rs.Verdict != "changes" || rs.ReviewedAt != "2026-01-02T10:00:00Z" {
		t.Fatalf("expected later review values, got %+v", rs)
	}
	if rs.Notes == nil || *rs.Notes != notes {
		t.Fatalf("expected notes %q, got %v", notes, rs.Notes)
	}

	got, err := store.GetReviewState("acme", 7)
	if err != nil {
		t.Fatalf("get review state: %v", err)
	}
	if got == nil || got.HeadSHA != "sha-second" {
		t.Fatalf("expected later row from GetReviewState, got %+v", got)
	}
}

func TestReviewStateStalenessMatrix(t *testing.T) {
	store := reviewStateOpenStore(t)

	shaCurrent := "sha-current-head"
	shaOld := "sha-old-head"

	if err := store.UpsertPR(reviewStateSamplePR("acme", 1, nil)); err != nil {
		t.Fatalf("upsert acme#1: %v", err)
	}
	if err := store.UpsertPR(reviewStateSamplePR("acme", 2, &shaCurrent)); err != nil {
		t.Fatalf("upsert acme#2: %v", err)
	}
	if err := store.UpsertPR(reviewStateSamplePR("acme", 3, &shaCurrent)); err != nil {
		t.Fatalf("upsert acme#3: %v", err)
	}
	if err := store.UpsertPR(reviewStateSamplePR("acme", 4, nil)); err != nil {
		t.Fatalf("upsert acme#4: %v", err)
	}
	if err := store.UpsertPR(reviewStateSamplePR("beta", 1, &shaCurrent)); err != nil {
		t.Fatalf("upsert beta#1: %v", err)
	}

	reviews := []struct {
		repo      string
		number    int
		headSHA   string
		staleness string // expected verdict, derived by hand in the fixture
	}{
		{"acme", 2, shaCurrent, "current"},
		{"acme", 3, shaOld, "changed"},
		{"acme", 4, shaOld, "unknown"},
		{"beta", 1, shaCurrent, "current"},
		{"ghost", 9, shaOld, ""}, // review_state row with no pull_request: must not appear
	}
	for _, r := range reviews {
		if err := store.RecordReview(r.repo, r.number, r.headSHA, "approve", "", "2026-01-01T00:00:00Z"); err != nil {
			t.Fatalf("record %s#%d: %v", r.repo, r.number, err)
		}
	}

	got, err := store.ReviewStaleness()
	if err != nil {
		t.Fatalf("review staleness: %v", err)
	}

	want := map[string]string{
		"acme#1": "unreviewed", // no review_state row
		"acme#2": "current",    // reviewed at the same head_sha
		"acme#3": "changed",    // reviewed, head_sha differs
		"acme#4": "unknown",    // reviewed, but pull_requests.head_sha is NULL
		"beta#1": "current",    // second repo: join key must respect (repo, number)
	}
	if len(got) != len(want) {
		t.Fatalf("expected %d staleness entries, got %d: %v", len(want), len(got), got)
	}
	for key, state := range want {
		if got[key] != state {
			t.Fatalf("staleness[%q] = %q, want %q", key, got[key], state)
		}
	}
}
