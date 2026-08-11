-- Review state: last recorded human review per PR, keyed by head SHA so
-- staleness (did the PR change since it was last reviewed?) can be computed.
ALTER TABLE pull_requests ADD COLUMN head_sha TEXT;

CREATE TABLE review_state (
    repo TEXT NOT NULL,
    number INTEGER NOT NULL,
    head_sha TEXT NOT NULL,
    verdict TEXT NOT NULL,
    notes TEXT,
    reviewed_at TEXT NOT NULL,
    PRIMARY KEY (repo, number)
);
