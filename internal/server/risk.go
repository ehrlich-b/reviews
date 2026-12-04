package server

import (
	"encoding/json"
	"fmt"
	"os"
	gosync "sync"
	"time"
)

// riskTiers reads the risk-tier file (RISK_TIERS_PATH) (a risk tier per open PR, written by a separate
// tiering job) and answers repo#number -> "low" | "standard" | "high". It rereads the file when its mtime changes.
type riskTiers struct {
	path string

	mu    gosync.Mutex
	mtime time.Time
	tiers map[string]string
}

func (r *riskTiers) tier(repo string, number int) string {
	if r == nil || r.path == "" {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if st, err := os.Stat(r.path); err == nil && !st.ModTime().Equal(r.mtime) {
		if tiers, err := readRiskTiers(r.path); err == nil {
			r.tiers, r.mtime = tiers, st.ModTime()
		}
	}
	return r.tiers[fmt.Sprintf("%s#%d", shortRepo(repo), number)]
}

func readRiskTiers(path string) (map[string]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read risk tiers: %w", err)
	}
	var run struct {
		PRs []struct {
			Repo   string  `json:"repo"`
			GitHub *int    `json:"github"`
			Tier   *string `json:"tier"`
		} `json:"prs"`
	}
	if err := json.Unmarshal(raw, &run); err != nil {
		return nil, fmt.Errorf("parse risk tiers: %w", err)
	}
	names := map[string]string{"low": "low", "standard": "standard", "standard-self": "standard", "high": "high"}
	tiers := map[string]string{}
	for _, pr := range run.PRs {
		if pr.GitHub != nil && pr.Tier != nil && names[*pr.Tier] != "" {
			tiers[fmt.Sprintf("%s#%d", pr.Repo, *pr.GitHub)] = names[*pr.Tier]
		}
	}
	return tiers, nil
}
