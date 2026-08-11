package db

import (
	"fmt"
	"path/filepath"
	"testing"
)

func testStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func strPtr(s string) *string { return &s }

func insertPR(t *testing.T, s *Store, repo string, n int, title string) {
	t.Helper()
	if err := s.UpsertPR(&PullRequest{
		Repo:         repo,
		Number:       n,
		Title:        title,
		Author:       fmt.Sprintf("author%d", n),
		AuthorAvatar: strPtr(fmt.Sprintf("https://avatars.example/u/%d", n)),
		URL:          fmt.Sprintf("https://example/%s/pull/%d", repo, n),
		Draft:        n%2 == 0,
		CommentCount: n,
		CreatedAt:    "2025-01-01T00:00:00Z",
		UpdatedAt:    "2025-01-02T00:00:00Z",
		TriageBucket: "needs_review",
		TriageReason: strPtr("needs first review"),
		Additions:    n * 10,
		Deletions:    n * 2,
		SyncedAt:     "2025-01-03T00:00:00Z",
	}); err != nil {
		t.Fatalf("upsert %s#%d: %v", repo, n, err)
	}
}

func pruneSurvivors(t *testing.T, s *Store) map[string]string {
	t.Helper()
	prs, err := s.ListPRs()
	if err != nil {
		t.Fatalf("ListPRs: %v", err)
	}
	got := map[string]string{}
	for _, pr := range prs {
		got[fmt.Sprintf("%s#%d", pr.Repo, pr.Number)] = pr.Title
	}
	return got
}

// TestPrunePRsRetainsOnlyOpenNumbers pins down the data-loss shape around the
// retention boundary: for a repo, a PR survives iff its number is in the open
// list. PRs on the losing side of the boundary are deleted; the open ones keep
// all their data; other repos are untouched regardless of number overlap.
func TestPrunePRsRetainsOnlyOpenNumbers(t *testing.T) {
	s := testStore(t)
	repo := "slidehq/cloud"
	other := "slidehq/api"

	for n := 1; n <= 5; n++ {
		insertPR(t, s, repo, n, fmt.Sprintf("cloud #%d", n))
	}
	insertPR(t, s, other, 1, "api #1")
	insertPR(t, s, other, 2, "api #2")

	if err := s.PrunePRs(repo, []int{1, 3, 5}); err != nil {
		t.Fatalf("PrunePRs: %v", err)
	}

	want := map[string]string{
		"slidehq/cloud#1": "cloud #1",
		"slidehq/cloud#3": "cloud #3",
		"slidehq/cloud#5": "cloud #5",
		"slidehq/api#1":   "api #1",
		"slidehq/api#2":   "api #2",
	}
	got := pruneSurvivors(t, s)
	if len(got) != len(want) {
		t.Fatalf("got %d surviving rows %v, want %d %v", len(got), got, len(want), want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("row %s = %q, want %q", k, got[k], v)
		}
	}
}

// TestPrunePRsOpenNumbersNotInDBAreHarmless: an open number that has no row
// must not error nor take anything else down with it — only rows whose number
// is truly absent from the open list are pruned.
func TestPrunePRsOpenNumbersNotInDBAreHarmless(t *testing.T) {
	s := testStore(t)
	repo := "slidehq/cloud"
	for n := 1; n <= 3; n++ {
		insertPR(t, s, repo, n, fmt.Sprintf("cloud #%d", n))
	}

	if err := s.PrunePRs(repo, []int{1, 99}); err != nil {
		t.Fatalf("PrunePRs: %v", err)
	}

	got := pruneSurvivors(t, s)
	if len(got) != 1 || got["slidehq/cloud#1"] != "cloud #1" {
		t.Errorf("survivors = %v, want only slidehq/cloud#1", got)
	}
}

// TestPrunePRsEmptyOpenListDeletesRepoOnly: a nil/empty open list means
// "retain nothing" for that repo (used when a repo drops out of discovery),
// but must never touch another repo's rows.
func TestPrunePRsEmptyOpenListDeletesRepoOnly(t *testing.T) {
	s := testStore(t)
	repo := "slidehq/cloud"
	other := "slidehq/api"
	insertPR(t, s, repo, 1, "cloud #1")
	insertPR(t, s, repo, 2, "cloud #2")
	insertPR(t, s, other, 1, "api #1")
	insertPR(t, s, other, 2, "api #2")

	if err := s.PrunePRs(repo, nil); err != nil {
		t.Fatalf("PrunePRs: %v", err)
	}

	got := pruneSurvivors(t, s)
	want := map[string]string{
		"slidehq/api#1": "api #1",
		"slidehq/api#2": "api #2",
	}
	if len(got) != len(want) {
		t.Fatalf("survivors = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("row %s = %q, want %q", k, got[k], v)
		}
	}
}
