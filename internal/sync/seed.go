package sync

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/ehrlich-b/reviews/internal/db"
)

// ImportSeed loads the history seed into the stats tables, and into the router's history for the policy repos.
// It never touches merged_prs, so reviews_merged_prs_total doesn't jump.
func ImportSeed(store *db.Store, path string, policy []string) (int, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("read seed: %w", err)
	}
	var seed struct {
		Cut string       `json:"cut"`
		PRs []db.StatsPR `json:"prs"`
	}
	if err := json.Unmarshal(raw, &seed); err != nil {
		return 0, fmt.Errorf("decode seed: %w", err)
	}
	if seed.Cut == "" {
		return 0, fmt.Errorf("seed has no cut time")
	}
	inPolicy := map[string]bool{}
	for _, r := range policy {
		inPolicy[r] = true
	}
	for i := range seed.PRs {
		p := &seed.PRs[i]
		p.Source, p.SeededUntil = "seed", seed.Cut
		if inPolicy[p.Repo] {
			if err := store.UpsertReviewHistory(historyFor(*p)); err != nil {
				return 0, err
			}
		}
	}
	if err := store.UpsertStatsPRs(seed.PRs); err != nil {
		return 0, err
	}
	// The next sync rebuilds every Gitea PR on top of the seed (mergeSeed), so what Gitea knew stays.
	if err := store.SetConfig(rebuildKey, seed.Cut); err != nil {
		return 0, err
	}
	return len(seed.PRs), nil
}

// rebuildKey makes the next sync rebuild every stored Gitea PR's stats row.
const rebuildKey = "gitea_rebuild_all"

// mergeSeed is a Gitea record on top of the seed's row for the same PR. The seed has GitHub's own facts up to its
// cut; Gitea has what happened since. Without the bridge's facts marker Gitea's created time is the mirror's (late
// for a PR opened before it) and a close says nothing about merging, so the seed's stand unless Gitea saw the PR
// close after the cut.
func mergeSeed(seed, g db.StatsPR, facts bool) db.StatsPR {
	out := g
	out.SeededUntil = seed.SeededUntil
	out.CreatedAt = seed.CreatedAt
	if !facts {
		out.ReadyAt = seed.ReadyAt
		if out.Draft == nil {
			out.Draft = seed.Draft
		}
		closedAfterCut := g.ClosedAt != "" && g.ClosedAt > seed.SeededUntil
		if !closedAfterCut {
			out.ClosedAt, out.MergedAt, out.MergeKnown = seed.ClosedAt, seed.MergedAt, seed.MergeKnown
		}
	}
	// A native PR knows its draft state but not whether its GitHub PR merged: GitHub's close in the seed stands.
	if !out.MergeKnown && seed.MergeKnown && seed.ClosedAt != "" {
		out.ClosedAt, out.MergedAt, out.MergeKnown = seed.ClosedAt, seed.MergedAt, true
	}
	if out.Lines == 0 {
		out.Lines, out.SizeLines = seed.Lines, seed.SizeLines
	}
	if len(out.Files) == 0 {
		out.Files = seed.Files
	}
	if out.Tier == "" {
		out.Tier = seed.Tier
	}
	return out
}
