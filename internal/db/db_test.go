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
	repo := "acme/catalog"
	other := "acme/api"

	for n := 1; n <= 5; n++ {
		insertPR(t, s, repo, n, fmt.Sprintf("catalog #%d", n))
	}
	insertPR(t, s, other, 1, "api #1")
	insertPR(t, s, other, 2, "api #2")

	if err := s.PrunePRs(repo, []int{1, 3, 5}); err != nil {
		t.Fatalf("PrunePRs: %v", err)
	}

	want := map[string]string{
		"acme/catalog#1": "catalog #1",
		"acme/catalog#3": "catalog #3",
		"acme/catalog#5": "catalog #5",
		"acme/api#1":     "api #1",
		"acme/api#2":     "api #2",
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
	repo := "acme/catalog"
	for n := 1; n <= 3; n++ {
		insertPR(t, s, repo, n, fmt.Sprintf("catalog #%d", n))
	}

	if err := s.PrunePRs(repo, []int{1, 99}); err != nil {
		t.Fatalf("PrunePRs: %v", err)
	}

	got := pruneSurvivors(t, s)
	if len(got) != 1 || got["acme/catalog#1"] != "catalog #1" {
		t.Errorf("survivors = %v, want only acme/catalog#1", got)
	}
}

// TestPrunePRsEmptyOpenListDeletesRepoOnly: a nil/empty open list means
// "retain nothing" for that repo (used when a repo drops out of discovery),
// but must never touch another repo's rows.
func TestPrunePRsEmptyOpenListDeletesRepoOnly(t *testing.T) {
	s := testStore(t)
	repo := "acme/catalog"
	other := "acme/api"
	insertPR(t, s, repo, 1, "catalog #1")
	insertPR(t, s, repo, 2, "catalog #2")
	insertPR(t, s, other, 1, "api #1")
	insertPR(t, s, other, 2, "api #2")

	if err := s.PrunePRs(repo, nil); err != nil {
		t.Fatalf("PrunePRs: %v", err)
	}

	got := pruneSurvivors(t, s)
	want := map[string]string{
		"acme/api#1": "api #1",
		"acme/api#2": "api #2",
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

// An escalation to the admin isn't a review they were handed, so it must not make them sticky for the PR or count as a miss.
func TestNagListingsLeaveOutEscalations(t *testing.T) {
	s := testStore(t)
	row := func(login, court, role string) NagPlanRow {
		return NagPlanRow{RunID: "r", At: "2026-11-04T15:00:00Z", Day: "2026-11-04", Mode: "shadow", Recipient: login,
			Repo: "acme/catalog", Number: 9, Court: court, Role: role, Reason: "x", WouldSend: true}
	}
	if err := s.InsertNagPlan([]NagPlanRow{row("bob", "reviewer", "routed"), row("admin-login", "escalation", "escalation")}); err != nil {
		t.Fatal(err)
	}
	got, err := s.NagListings("2026-11-01T00:00:00Z", "shadow")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || len(got["acme/catalog#9|bob"]) != 1 {
		t.Fatalf("listings %v: want only bob", got)
	}
}
