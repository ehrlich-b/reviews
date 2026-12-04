package nag

import "time"

// Facts are what the sync stores per open PR for the court and the router. People lists hold humans only:
// bots and the PR's author are dropped at sync time.
type Facts struct {
	Author         string     `json:"author"`      // GitHub login, after bridge resolution; empty when unknown
	AuthorKind     string     `json:"author_kind"` // human, bot, bridge or unknown-author
	CreatedAt      time.Time  `json:"created_at"`
	ReadyAt        time.Time  `json:"ready_at,omitzero"` // last ready-for-review event
	LastCommitAt   time.Time  `json:"last_commit_at,omitzero"`
	HeadSHA        string     `json:"head_sha,omitempty"`
	Reviews        []Review   `json:"reviews,omitempty"`  // oldest first
	Comments       []Activity `json:"comments,omitempty"` // conversation comments
	Requested      []string   `json:"requested,omitempty"`
	RequestedTeams []string   `json:"requested_teams,omitempty"`
	RequestEvents  []Activity `json:"request_events,omitempty"` // review requested from a user
	Dismissed      []Activity `json:"dismissed,omitempty"`      // whose review was dismissed, and when
	Files          []string   `json:"files,omitempty"`
	Tier           string     `json:"tier,omitempty"` // from a risk-tier-* label, if any
	// Incomplete names what GitHub had more of than the sync fetched; the court can't be trusted then.
	Incomplete string `json:"incomplete,omitempty"`
}

// Opened is when the PR started being open for review, as people are told it: the later of when it
// was created and its last ready-for-review event, so a PR kept as a draft for a week and marked ready today has been
// open for under a day. Re-drafting it and marking it ready again restarts the clock. The court's since uses the same.
func (f Facts) Opened() time.Time { return later(f.CreatedAt, f.ReadyAt) }

type Review struct {
	Login string    `json:"login"`
	State string    `json:"state"`
	At    time.Time `json:"at"`
}

type Activity struct {
	Login string    `json:"login"`
	At    time.Time `json:"at"`
}
