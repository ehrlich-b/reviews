package nag

import (
	"fmt"
	"time"
)

// MaxStaleness is how old a repo sync or risk-tier run may be before the nag stops trusting it.
const MaxStaleness = 15 * time.Minute

// GateInput is what the freshness gate looks at.
type GateInput struct {
	Now         time.Time
	FullSyncOK  time.Time            // last full sync that succeeded since process start; zero if none
	PolicyRepos []string             // repos the nag plans for
	RepoSynced  map[string]time.Time // sync_state.last_sync per repo
	TierRunAt   time.Time            // risk-tier file (RISK_TIERS_PATH) mtime; zero if missing
}

// Gate is the gate's verdict. TierKnown is false when the risk-tier file is stale: Standard thresholds apply then.
type Gate struct {
	Open      bool
	Reason    string
	TierKnown bool
}

// CheckGate opens only after a full sync has succeeded since process start and every policy repo synced
// within MaxStaleness. Rows left in SQLite from before a restart never count: otherwise a restart could open the gate on stale rows.
func CheckGate(in GateInput) Gate {
	g := Gate{TierKnown: !in.TierRunAt.IsZero() && in.Now.Sub(in.TierRunAt) < MaxStaleness}
	if in.FullSyncOK.IsZero() {
		g.Reason = "no full sync has succeeded since start, or the last one failed or was partial"
		return g
	}
	if in.Now.Sub(in.FullSyncOK) >= 2*MaxStaleness {
		g.Reason = fmt.Sprintf("last full sync was %s ago", in.Now.Sub(in.FullSyncOK).Round(time.Minute))
		return g
	}
	if len(in.PolicyRepos) == 0 {
		g.Reason = "no policy repos configured"
		return g
	}
	for _, r := range in.PolicyRepos {
		at, ok := in.RepoSynced[r]
		if !ok || in.Now.Sub(at) >= MaxStaleness {
			g.Reason = fmt.Sprintf("%s not synced in the last %s", r, MaxStaleness)
			return g
		}
	}
	g.Open = true
	return g
}
