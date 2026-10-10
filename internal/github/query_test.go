package github

import (
	"encoding/json"
	"os"
	"testing"
)

// decodeFixture replays the exact decode path used by fetchBatch /
// fetchMergedBatch against a saved GraphQL response: envelope -> data ->
// per-alias RawMessage -> repository result. No network involved.
func decodeFixture(t *testing.T, path string) map[string]json.RawMessage {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	raw := map[string]json.RawMessage{}
	if err := json.Unmarshal(envelope.Data, &raw); err != nil {
		t.Fatalf("decode data: %v", err)
	}
	return raw
}

func TestDecodeRepoPRsFixture(t *testing.T) {
	raw := decodeFixture(t, "testdata/prs.json")

	result := map[string][]PullRequestNode{}
	inaccessibleSkipped := false
	for alias, data := range raw {
		if string(data) == "null" {
			inaccessibleSkipped = true
			continue
		}
		var repo repositoryResult
		if err := json.Unmarshal(data, &repo); err != nil {
			t.Fatalf("decode %s: %v", alias, err)
		}
		result[alias] = repo.PullRequests.Nodes
	}

	if !inaccessibleSkipped {
		t.Error("repo1 is null in the fixture and must be skipped, but was never seen")
	}
	if len(result) != 1 {
		t.Fatalf("decoded %d repos %v, want 1 (null repo must not appear)", len(result), keys(result))
	}

	nodes := result["repo0"]
	if len(nodes) != 2 {
		t.Fatalf("repo0 has %d nodes, want 2", len(nodes))
	}

	// Full-field mapping on the rich node.
	n0 := nodes[0]
	if n0.HeadRefOid != "fixture-head-42" {
		t.Errorf("headRefOid = %q, want fixture-head-42", n0.HeadRefOid)
	}
	if n0.Number != 42 {
		t.Errorf("number = %d, want 42", n0.Number)
	}
	if n0.Title != "SLIDE-1234: fix the thing" {
		t.Errorf("title = %q", n0.Title)
	}
	if n0.URL != "https://github.com/slidehq/cloud/pull/42" {
		t.Errorf("url = %q", n0.URL)
	}
	if n0.CreatedAt != "2025-01-01T10:20:30Z" {
		t.Errorf("createdAt = %q", n0.CreatedAt)
	}
	if n0.UpdatedAt != "2025-01-05T12:34:56Z" {
		t.Errorf("updatedAt = %q", n0.UpdatedAt)
	}
	if n0.IsDraft {
		t.Errorf("isDraft = true, want false")
	}
	if n0.Additions != 120 || n0.Deletions != 45 {
		t.Errorf("additions/deletions = %d/%d, want 120/45", n0.Additions, n0.Deletions)
	}
	if n0.Author == nil || n0.Author.Login != "alice" || n0.Author.AvatarUrl != "https://avatars.example/u/alice" {
		t.Errorf("author = %+v", n0.Author)
	}
	if n0.ReviewDecision == nil || *n0.ReviewDecision != "CHANGES_REQUESTED" {
		t.Errorf("reviewDecision = %v, want CHANGES_REQUESTED", n0.ReviewDecision)
	}

	if len(n0.Commits.Nodes) != 1 {
		t.Fatalf("commits nodes = %d, want 1", len(n0.Commits.Nodes))
	}
	c := n0.Commits.Nodes[0].Commit
	if c.CommittedDate != "2025-01-04T09:00:00Z" {
		t.Errorf("committedDate = %q", c.CommittedDate)
	}
	if c.StatusCheckRollup == nil || c.StatusCheckRollup.State != "SUCCESS" {
		t.Errorf("statusCheckRollup = %+v, want SUCCESS", c.StatusCheckRollup)
	}

	if len(n0.LatestReviews.Nodes) != 1 {
		t.Fatalf("latestReviews nodes = %d, want 1", len(n0.LatestReviews.Nodes))
	}
	lr := n0.LatestReviews.Nodes[0]
	if lr.Author == nil || lr.Author.Login != "carol" || lr.State != "CHANGES_REQUESTED" || lr.SubmittedAt != "2025-01-03T11:00:00Z" {
		t.Errorf("latestReview = author %v state %q at %q", lr.Author, lr.State, lr.SubmittedAt)
	}
	if len(n0.Reviews.Nodes) != 2 {
		t.Errorf("reviews nodes = %d, want 2", len(n0.Reviews.Nodes))
	}
	if len(n0.Comments.Nodes) != 2 {
		t.Fatalf("comments nodes = %d, want 2", len(n0.Comments.Nodes))
	}
	if d := n0.Comments.Nodes[0]; d.Author == nil || d.Author.Login != "dave" || d.CreatedAt != "2025-01-02T08:30:00Z" {
		t.Errorf("comment[0] = %+v", d)
	}
	// Ghost/deleted author decodes as nil Actor, not null pointer churn.
	if g := n0.Comments.Nodes[1]; g.Author != nil || g.CreatedAt != "2025-01-03T09:00:00Z" {
		t.Errorf("comment[1] = %+v, want nil author", g)
	}

	// Nullable/sparse fields on the second node.
	n1 := nodes[1]
	if n1.Number != 43 {
		t.Errorf("number = %d, want 43", n1.Number)
	}
	if n1.Author != nil {
		t.Errorf("author = %+v, want nil", n1.Author)
	}
	if n1.ReviewDecision != nil {
		t.Errorf("reviewDecision = %v, want nil", *n1.ReviewDecision)
	}
	if !n1.IsDraft {
		t.Errorf("isDraft = false, want true")
	}
	if len(n1.Commits.Nodes) != 1 || n1.Commits.Nodes[0].Commit.StatusCheckRollup != nil {
		t.Errorf("statusCheckRollup = %+v, want nil", n1.Commits.Nodes[0].Commit.StatusCheckRollup)
	}
	if len(n1.Comments.Nodes) != 0 || len(n1.Reviews.Nodes) != 0 {
		t.Errorf("expected empty comment/review lists, got %d/%d", len(n1.Comments.Nodes), len(n1.Reviews.Nodes))
	}
}

func TestDecodeMergedPRsFixture(t *testing.T) {
	raw := decodeFixture(t, "testdata/merged.json")

	result := map[string][]MergedPRNode{}
	for alias, data := range raw {
		if string(data) == "null" {
			continue
		}
		var repo mergedRepositoryResult
		if err := json.Unmarshal(data, &repo); err != nil {
			t.Fatalf("decode %s: %v", alias, err)
		}
		result[alias] = repo.PullRequests.Nodes
	}

	if len(result) != 1 {
		t.Fatalf("decoded %d repos %v, want 1", len(result), keys(result))
	}
	nodes := result["repo0"]
	if len(nodes) != 2 {
		t.Fatalf("repo0 has %d nodes, want 2", len(nodes))
	}

	m0 := nodes[0]
	if m0.Number != 900 || m0.MergedAt != "2025-01-06T10:00:00Z" {
		t.Errorf("merged[0] = %+v", m0)
	}
	if m0.Author == nil || m0.Author.Login != "carol" {
		t.Errorf("merged[0] author = %+v, want carol", m0.Author)
	}

	// A merged PR whose author was deleted decodes as nil; sync.go skips it.
	m1 := nodes[1]
	if m1.Number != 901 || m1.MergedAt != "2025-01-07T11:00:00Z" {
		t.Errorf("merged[1] = %+v", m1)
	}
	if m1.Author != nil {
		t.Errorf("merged[1] author = %+v, want nil", m1.Author)
	}
}

func keys[V any](m map[string]V) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
