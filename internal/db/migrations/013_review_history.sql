-- What the court and router need per open PR (requests, timeline events, files, human reviews), as JSON.
ALTER TABLE pull_requests ADD COLUMN facts TEXT;

-- One row per human reviewer of a merged PR: the router's history and the review-latency metrics.
CREATE TABLE review_history (
    repo TEXT NOT NULL,
    number INTEGER NOT NULL,
    author TEXT NOT NULL,         -- real author (bridge resolved); '' if unknown
    reviewer TEXT NOT NULL,
    submitted_at TEXT NOT NULL,   -- this reviewer's first review
    ready_at TEXT NOT NULL,       -- last ready-for-review, else created
    merged_at TEXT NOT NULL,
    tier TEXT NOT NULL DEFAULT '',
    files TEXT NOT NULL DEFAULT '[]',
    PRIMARY KEY (repo, number, reviewer)
);

CREATE INDEX review_history_submitted ON review_history(submitted_at);
CREATE INDEX review_history_merged ON review_history(merged_at);
