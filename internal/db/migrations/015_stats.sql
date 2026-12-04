-- Every PR of every repo the sync sees, whatever NAG_POLICY_REPOS says: the review-load metrics.
-- Separate from review_history (the router's, policy repos, merged only) and merged_prs (a counter that must not jump).
CREATE TABLE stats_prs (
    repo TEXT NOT NULL,             -- <org>/<name>, GitHub's numbering
    number INTEGER NOT NULL,
    author TEXT NOT NULL,           -- real author (bridge resolved); '' if unknown
    author_kind TEXT NOT NULL,      -- human, bot, bridge, unknown-author
    created_at TEXT NOT NULL,       -- GitHub's time where the source has it
    ready_at TEXT NOT NULL,         -- last ready-for-review, else created
    merged_at TEXT NOT NULL DEFAULT '',
    closed_at TEXT NOT NULL DEFAULT '',
    draft INTEGER,                  -- NULL: unknown (a mirrored PR without the bridge's facts marker)
    merge_known INTEGER NOT NULL DEFAULT 1, -- 0: closed, but whether it merged is unknown
    lines INTEGER NOT NULL,         -- additions + deletions
    size_lines INTEGER NOT NULL,    -- the same without generated files and lockfiles
    source TEXT NOT NULL,           -- gitea or seed
    seeded_until TEXT NOT NULL DEFAULT '', -- the seed's cut: its reviews are complete before this
    tier TEXT NOT NULL DEFAULT '',  -- risk-tier label
    files TEXT NOT NULL DEFAULT '[]', -- JSON array of paths, for the router's history
    PRIMARY KEY (repo, number)
);

-- Every submitted review on those PRs, the author's own included (left out at read time).
CREATE TABLE stats_reviews (
    repo TEXT NOT NULL,
    number INTEGER NOT NULL,
    key TEXT NOT NULL,              -- r<GitHub review id>, g<Gitea review id>, rc<first inline comment id>
    reviewer TEXT NOT NULL,
    reviewer_kind TEXT NOT NULL,    -- human, bot, mirror (a review forwarded under the bridge's login)
    state TEXT NOT NULL,            -- APPROVED, CHANGES_REQUESTED, COMMENTED
    submitted_at TEXT NOT NULL,
    commented INTEGER NOT NULL,     -- a body or inline comments
    PRIMARY KEY (repo, number, key)
);

CREATE INDEX stats_prs_created ON stats_prs(created_at);
CREATE INDEX stats_reviews_submitted ON stats_reviews(submitted_at);
