-- Team channels (NAG_TEAM_CHANNELS): every GitHub PR linked in a top-level message of a team's own review
-- channel (#team-<team>), read exactly as #reviews is, with when it was first posted there. A PR posted there and not
-- in #reviews is that team's rotation PR. Kept apart from reviews_posted, whose (repo, number) key older binaries
-- upsert on: they never read this table. The earliest post per channel wins; repo is "owner/repo", lower case.
CREATE TABLE team_posted (
    channel         TEXT NOT NULL,
    repo            TEXT NOT NULL,
    number          INTEGER NOT NULL,
    first_posted_at TEXT NOT NULL,
    ts              TEXT NOT NULL,
    PRIMARY KEY (channel, repo, number)
);
