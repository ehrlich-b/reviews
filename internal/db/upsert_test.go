package db

import (
	"fmt"
	"testing"
)

// basePR returns a fully-populated PR so tests exercise every column. All
// mutable fields are set to "v1" defaults so an upsert can prove v2 wins.
func basePR(repo string, n int) *PullRequest {
	ticket := "SLIDE-1"
	ci := "success"
	avatar := "https://avatars.example/u/alice"
	review := "changes_requested"
	commit := "2025-01-01T00:00:00Z"
	activity := "2025-01-02T00:00:00Z"
	approvers := `["carol"]`
	engaged := `["carol","dave"]`
	reason := "needs first review"
	return &PullRequest{
		Repo:                 repo,
		Number:               n,
		Title:                "the thing",
		Author:               "alice",
		AuthorAvatar:         &avatar,
		URL:                  fmt.Sprintf("https://example/%s/pull/%d", repo, n),
		Draft:                false,
		CommentCount:         3,
		CreatedAt:            "2025-01-01T00:00:00Z",
		UpdatedAt:            "2025-01-02T00:00:00Z",
		TicketKey:            &ticket,
		CIStatus:             &ci,
		ReviewStatus:         &review,
		TriageBucket:         "needs_review",
		TriageReason:         &reason,
		LastCommitAt:         &commit,
		LastReviewActivityAt: &activity,
		Approvers:            &approvers,
		EngagedUsers:         &engaged,
		Additions:            10,
		Deletions:            5,
		SyncedAt:             "2025-01-03T00:00:00Z",
	}
}

func mustUpsert(t *testing.T, s *Store, pr *PullRequest) {
	t.Helper()
	if err := s.UpsertPR(pr); err != nil {
		t.Fatalf("UpsertPR(%s#%d): %v", pr.Repo, pr.Number, err)
	}
}

// TestUpsertPRUpdatesInPlaceNoDuplicate: re-inserting the same (repo, number)
// must update the existing row, never create a second one, and leave the
// immutable primary key (id) alone.
func TestUpsertPRUpdatesInPlaceNoDuplicate(t *testing.T) {
	s := testStore(t)

	mustUpsert(t, s, basePR("org/repo", 7))
	first, err := s.ListPRs()
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 1 {
		t.Fatalf("after first insert: %d rows, want 1", len(first))
	}
	firstID := first[0].ID

	v2 := basePR("org/repo", 7)
	v2.Title = "the thing v2"
	v2.Author = "bob"
	v2.Additions = 99
	mustUpsert(t, s, v2)

	prs, err := s.ListPRs()
	if err != nil {
		t.Fatal(err)
	}
	if len(prs) != 1 {
		t.Fatalf("after re-upsert: %d rows, want 1 (must not duplicate)", len(prs))
	}
	got := prs[0]
	if got.ID != firstID {
		t.Errorf("immutable id churned: %d -> %d", firstID, got.ID)
	}
	if got.Title != "the thing v2" {
		t.Errorf("title = %q, want the thing v2", got.Title)
	}
	if got.Author != "bob" {
		t.Errorf("author = %q, want bob", got.Author)
	}
	if got.Additions != 99 {
		t.Errorf("additions = %d, want 99", got.Additions)
	}
	if got.Repo != "org/repo" || got.Number != 7 {
		t.Errorf("key drifted: %s#%d", got.Repo, got.Number)
	}
}

// TestUpsertPRNilFieldsOverwriteStaleValues: a re-sync that no longer sees a
// value (e.g. a PR loses its ticket key or CI status) must actually NULL the
// column — stale values cannot survive an upsert.
func TestUpsertPRNilFieldsOverwriteStaleValues(t *testing.T) {
	s := testStore(t)
	mustUpsert(t, s, basePR("org/repo", 7))

	stale := basePR("org/repo", 7)
	stale.TicketKey = nil
	stale.CIStatus = nil
	stale.AuthorAvatar = nil
	stale.Approvers = nil
	stale.EngagedUsers = nil
	mustUpsert(t, s, stale)

	prs, err := s.ListPRs()
	if err != nil {
		t.Fatal(err)
	}
	if len(prs) != 1 {
		t.Fatalf("%d rows, want 1", len(prs))
	}
	got := prs[0]
	if got.TicketKey != nil {
		t.Errorf("ticket_key = %v, want nil", *got.TicketKey)
	}
	if got.CIStatus != nil {
		t.Errorf("ci_status = %v, want nil", *got.CIStatus)
	}
	if got.AuthorAvatar != nil {
		t.Errorf("author_avatar = %v, want nil", *got.AuthorAvatar)
	}
	if got.Approvers != nil {
		t.Errorf("approvers = %v, want nil", *got.Approvers)
	}
	if got.EngagedUsers != nil {
		t.Errorf("engaged_users = %v, want nil", *got.EngagedUsers)
	}
}

// TestUpsertPRSameNumberDifferentRepoInsertsSeparateRows: the dedup key is
// (repo, number), so equal numbers across repos must produce distinct rows.
func TestUpsertPRSameNumberDifferentRepoInsertsSeparateRows(t *testing.T) {
	s := testStore(t)
	mustUpsert(t, s, basePR("org/repo", 7))
	mustUpsert(t, s, basePR("org/other", 7))

	prs, err := s.ListPRs()
	if err != nil {
		t.Fatal(err)
	}
	if len(prs) != 2 {
		t.Fatalf("%d rows, want 2", len(prs))
	}
	repos := map[string]bool{}
	for _, pr := range prs {
		repos[pr.Repo] = true
	}
	if !repos["org/repo"] || !repos["org/other"] {
		t.Errorf("repos = %v, want both org/repo and org/other", repos)
	}
}

// TestUpsertMergedPRIsIdempotent: merged PRs use INSERT OR IGNORE, so a
// re-sync or a competing value must never overwrite or duplicate the original.
func TestUpsertMergedPRIsIdempotent(t *testing.T) {
	s := testStore(t)
	if err := s.UpsertMergedPR("org/repo", 9, "alice", "2025-01-06T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertMergedPR("org/repo", 9, "bob", "2025-01-07T00:00:00Z"); err != nil {
		t.Fatal(err)
	}

	var author, mergedAt string
	err := s.DB().QueryRow(
		"SELECT author, merged_at FROM merged_prs WHERE repo = ? AND number = ?",
		"org/repo", 9).Scan(&author, &mergedAt)
	if err != nil {
		t.Fatalf("read merged PR: %v", err)
	}
	if author != "alice" || mergedAt != "2025-01-06T00:00:00Z" {
		t.Errorf("got (%q, %q), want (alice, 2025-01-06T00:00:00Z)", author, mergedAt)
	}
	counts, err := s.MergedPRCountsByAuthor()
	if err != nil {
		t.Fatal(err)
	}
	if counts["alice"] != 1 || counts["bob"] != 0 {
		t.Errorf("counts = %v, want alice:1 bob:0", counts)
	}
	if len(counts) != 1 {
		t.Errorf("counts has %d authors, want 1", len(counts))
	}
}
