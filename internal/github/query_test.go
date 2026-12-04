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
	if n0.Number != 42 {
		t.Errorf("number = %d, want 42", n0.Number)
	}
	if n0.Title != "ABC-1234: fix the thing" {
		t.Errorf("title = %q", n0.Title)
	}
	if n0.URL != "https://github.com/acme/catalog/pull/42" {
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

func TestDecodeRoutingFields(t *testing.T) {
	data := `{"pullRequests":{"pageInfo":{"hasNextPage":true},"nodes":[{"number":5,
		"author":{"login":"coderabbitai","__typename":"Bot"},"headRefOid":"abc","body":"b",
		"reviewRequests":{"nodes":[{"requestedReviewer":{"__typename":"Team","slug":"backend"}}]},
		"timelineItems":{"nodes":[{"__typename":"ReviewDismissedEvent","createdAt":"2025-01-01T00:00:00Z","review":{"author":{"login":"carol"}}},
			{"__typename":"ReviewRequestedEvent","createdAt":"2025-01-01T00:00:00Z","requestedReviewer":{"__typename":"User","login":"erin"}}]},
		"files":{"nodes":[{"path":"a/b.go"}]},"labels":{"nodes":[{"name":"risk-tier-low"}]}}]}}`
	var repo repositoryResult
	if err := json.Unmarshal([]byte(data), &repo); err != nil {
		t.Fatal(err)
	}
	n := repo.PullRequests.Nodes[0]
	if !repo.PullRequests.PageInfo.HasNextPage || n.Author.Typename != "Bot" || n.HeadRefOid != "abc" ||
		n.ReviewRequests.Nodes[0].RequestedReviewer.Slug != "backend" ||
		n.TimelineItems.Nodes[0].Review.Author.Login != "carol" || n.TimelineItems.Nodes[1].RequestedReviewer.Login != "erin" ||
		n.Files.Nodes[0].Path != "a/b.go" || n.Labels.Nodes[0].Name != "risk-tier-low" {
		t.Fatalf("decoded %+v", n)
	}
}

// A GitHub stack in the shape the GraphQL API returns: bolt#103 was stacked on bolt#101 and bolt#104 on bolt#102, each
// base being the PR below's head. Once the PR below merged and its branch was deleted, GitHub retargeted the PR above
// to main (BaseRefChangedEvent), so baseRefName alone no longer shows the stack: the nag keeps the first non-default
// base it saw (pr_refs.stack_base, migration 021).
func TestDecodeStackRefsFixture(t *testing.T) {
	raw := decodeFixture(t, "testdata/stack.json")
	var repo map[string]json.RawMessage
	if err := json.Unmarshal(raw["repo0"], &repo); err != nil {
		t.Fatal(err)
	}
	type withBaseChange struct {
		PullRequestNode
		TimelineItems struct {
			Nodes []struct {
				Typename        string `json:"__typename"`
				PreviousRefName string `json:"previousRefName"`
				CurrentRefName  string `json:"currentRefName"`
			} `json:"nodes"`
		} `json:"timelineItems"`
	}
	prs := map[string]withBaseChange{}
	for _, k := range []string{"a", "b", "c", "d"} {
		var n withBaseChange
		if err := json.Unmarshal(repo[k], &n); err != nil {
			t.Fatal(err)
		}
		if n.HeadRefName == "" || n.BaseRefName == "" {
			t.Fatalf("%s: refs not decoded: %+v", k, n.PullRequestNode)
		}
		prs[k] = n
	}
	for _, pair := range [][2]string{{"a", "b"}, {"c", "d"}} {
		below, above := prs[pair[0]], prs[pair[1]]
		ev := above.TimelineItems.Nodes
		if above.BaseRefName != "main" || len(ev) != 1 || ev[0].Typename != "BaseRefChangedEvent" ||
			ev[0].PreviousRefName != below.HeadRefName || ev[0].CurrentRefName != "main" {
			t.Fatalf("bolt#%d over bolt#%d: base %q, events %+v, below's head %q", above.Number, below.Number, above.BaseRefName, ev, below.HeadRefName)
		}
	}
	if prs["c"].BaseRefName == "main" {
		t.Fatal("bolt#102, never merged, keeps its stacked base")
	}
}
