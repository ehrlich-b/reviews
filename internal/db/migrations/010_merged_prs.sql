-- Cumulative record of merged PRs for throughput metrics. Never pruned.
CREATE TABLE merged_prs (
    repo TEXT NOT NULL,
    number INTEGER NOT NULL,
    author TEXT NOT NULL,
    merged_at TEXT NOT NULL,
    PRIMARY KEY (repo, number)
);
