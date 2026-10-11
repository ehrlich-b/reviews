package sync

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/github"
)

type snapshotSource struct {
	discovered  []string
	requested   []string
	snapshots   map[string]github.RepoSnapshot
	fetchErr    error
	viewerErr   error
	discoverErr error
}

func (f *snapshotSource) ViewerLogin() (string, error) { return "fixture-viewer", f.viewerErr }
func (f *snapshotSource) IsPullRequestOpen(repo string, number int) (bool, error) {
	return false, fmt.Errorf("unexpected live PR lookup: %s#%d", repo, number)
}
func (f *snapshotSource) DiscoverRepos([]string) ([]string, error) {
	return f.discovered, f.discoverErr
}
func (f *snapshotSource) FetchRepoPRs(repos []string) (map[string]github.RepoSnapshot, error) {
	f.requested = repos
	return f.snapshots, f.fetchErr
}
func (f *snapshotSource) FetchMergedPRs([]string) (map[string][]github.MergedPRNode, error) {
	return nil, nil
}

func snapshotStore(t *testing.T) *db.Store {
	t.Helper()
	store, err := db.Open(filepath.Join(t.TempDir(), "snapshots.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func snapshotRows(t *testing.T, store *db.Store) map[string]*db.PullRequest {
	t.Helper()
	rows, err := store.ListPRs()
	if err != nil {
		t.Fatal(err)
	}
	result := map[string]*db.PullRequest{}
	for _, row := range rows {
		result[fmt.Sprintf("%s#%d", row.Repo, row.Number)] = row
	}
	return result
}

func fixturePRs(t *testing.T, name string) []github.PullRequestNode {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("..", "github", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Data map[string]struct {
			PullRequests struct {
				Nodes []github.PullRequestNode `json:"nodes"`
			} `json:"pullRequests"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &fixture); err != nil {
		t.Fatal(err)
	}
	return fixture.Data["repo0"].PullRequests.Nodes
}

func TestSyncSnapshotsRetainAndRecover(t *testing.T) {
	store := snapshotStore(t)
	prs := append(fixturePRs(t, "open-page-1.json"), fixturePRs(t, "open-page-2.json")...)
	source := &snapshotSource{discovered: []string{"acme/big", "acme/other"}, snapshots: map[string]github.RepoSnapshot{
		"acme/big":   {Status: github.SnapshotComplete, PRs: prs},
		"acme/other": {Status: github.SnapshotComplete, PRs: prs[:1]},
	}}
	syncer := New(source, store)
	sum, err := syncer.Run(false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Total != 52 || sum.Complete != 2 || len(snapshotRows(t, store)) != 52 {
		t.Fatalf("first sync summary = %+v", sum)
	}
	states, err := store.ListRepoSnapshots()
	if err != nil {
		t.Fatal(err)
	}
	lastComplete := states[0].LastSync

	// Discovery loses one repo; page two of the remaining repo fails. Neither
	// condition proves closure, including PR #51 outside the first page.
	source.discovered = []string{"acme/big"}
	source.fetchErr = fmt.Errorf("fixture page failure")
	firstPage := append([]github.PullRequestNode(nil), prs[:50]...)
	firstPage[0].HeadRefOid = "changed-during-partial-fetch"
	source.snapshots = map[string]github.RepoSnapshot{
		"acme/big":   {Status: github.SnapshotPartial, PRs: firstPage, Err: source.fetchErr},
		"acme/other": {Status: github.SnapshotUnavailable, Err: fmt.Errorf("inaccessible")},
	}
	sum, err = syncer.Run(false, nil)
	if err == nil {
		t.Fatal("incomplete sync must report the fetch failure")
	}
	if sum.Total != 52 || sum.Partial != 1 || sum.Unavailable != 1 || len(source.requested) != 2 {
		t.Fatalf("partial summary=%+v requested=%v", sum, source.requested)
	}
	rows := snapshotRows(t, store)
	if len(rows) != 52 || rows["acme/big#51"] == nil || rows["acme/other#1"] == nil {
		t.Fatalf("valid state erased: %d rows", len(rows))
	}
	for key, row := range rows {
		if !row.SnapshotStale {
			t.Errorf("%s must be marked stale", key)
		}
	}
	if *rows["acme/big#1"].HeadSHA != "changed-during-partial-fetch" {
		t.Fatal("observed SHA did not update")
	}
	states, err = store.ListRepoSnapshots()
	if err != nil {
		t.Fatal(err)
	}
	if states[0].LastSync != lastComplete || states[0].LastAttempt == nil || states[0].Error == nil {
		t.Fatalf("partial state=%+v", states[0])
	}

	// A complete recovery may now remove truly closed #51, clear staleness,
	// and prune the other repo only after an authoritative empty connection.
	source.fetchErr = nil
	source.snapshots = map[string]github.RepoSnapshot{
		"acme/big":   {Status: github.SnapshotComplete, PRs: prs[:50]},
		"acme/other": {Status: github.SnapshotComplete},
	}
	sum, err = syncer.Run(false, nil)
	if err != nil {
		t.Fatal(err)
	}
	rows = snapshotRows(t, store)
	if len(rows) != 50 || sum.Total != 50 || rows["acme/big#51"] != nil || rows["acme/other#1"] != nil {
		t.Fatalf("recovery rows=%d summary=%+v", len(rows), sum)
	}
	for key, row := range rows {
		if row.SnapshotStale {
			t.Errorf("%s remained stale", key)
		}
	}
	states, err = store.ListRepoSnapshots()
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range states {
		if state.Status != "complete" || state.Error != nil {
			t.Errorf("recovery state=%+v", state)
		}
	}
}

func TestSyncHeadSHAReviewFreshness(t *testing.T) {
	store := snapshotStore(t)
	pr := fixturePRs(t, "prs.json")[0]
	source := &snapshotSource{discovered: []string{"acme/repo"}}
	syncer := New(source, store)
	if err := store.RecordReview("acme/repo", pr.Number, pr.HeadRefOid, "approve", "", "2026-10-01T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ name, head, status string }{
		{"unchanged", pr.HeadRefOid, "current"},
		{"changed", "fixture-new-head-42", "changed"},
		{"unknown", "", "unknown"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pr.HeadRefOid = tt.head
			source.snapshots = map[string]github.RepoSnapshot{"acme/repo": {Status: github.SnapshotComplete, PRs: []github.PullRequestNode{pr}}}
			if _, err := syncer.Run(false, nil); err != nil {
				t.Fatal(err)
			}
			freshness, err := store.ReviewStaleness()
			if err != nil {
				t.Fatal(err)
			}
			if freshness["acme/repo#42"] != tt.status {
				t.Fatalf("review freshness=%v, want %s", freshness, tt.status)
			}
			row := snapshotRows(t, store)["acme/repo#42"]
			if tt.head == "" && row.HeadSHA != nil {
				t.Fatal("unknown head must be stored as NULL")
			}
		})
	}
}

func TestSyncEarlyFailureKeepsLastKnownRows(t *testing.T) {
	for _, mode := range []string{"viewer", "discovery", "omitted"} {
		t.Run(mode, func(t *testing.T) {
			store := snapshotStore(t)
			pr := classify(fixturePRs(t, "prs.json")[0], "", "acme/repo", "2026-10-01T00:00:00Z")
			if err := store.ApplyRepoSnapshot("acme/repo", []*db.PullRequest{pr}, "complete", pr.SyncedAt, nil); err != nil {
				t.Fatal(err)
			}
			source := &snapshotSource{}
			switch mode {
			case "viewer":
				source.viewerErr = fmt.Errorf("fixture viewer failure")
			case "discovery":
				source.discoverErr = fmt.Errorf("fixture discovery failure")
			}
			if _, err := New(source, store).Run(false, nil); err == nil {
				t.Fatal("failed fetch reported success")
			}
			rows := snapshotRows(t, store)
			if len(rows) != 1 || !rows["acme/repo#42"].SnapshotStale || rows["acme/repo#42"].SyncedAt != pr.SyncedAt || *rows["acme/repo#42"].HeadSHA != *pr.HeadSHA {
				t.Fatalf("last-known row changed: %+v", rows)
			}
			states, err := store.ListRepoSnapshots()
			if err != nil {
				t.Fatal(err)
			}
			if len(states) != 1 || states[0].Status != "unavailable" || states[0].LastSync != pr.SyncedAt {
				t.Fatalf("state=%+v", states)
			}
		})
	}
}
