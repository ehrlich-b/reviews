-- The Gitea sync's own state. One row per Gitea PR in github/<repo>, mirrored or native.
CREATE TABLE gitea_prs (
    repo TEXT NOT NULL,                  -- <org>/<name>
    idx INTEGER NOT NULL,                -- Gitea PR number
    open INTEGER NOT NULL,
    pull TEXT NOT NULL,                  -- the last Gitea PR JSON
    detail_head TEXT NOT NULL DEFAULT '', -- head the single GET and files were read at
    additions INTEGER NOT NULL DEFAULT 0,
    deletions INTEGER NOT NULL DEFAULT 0,
    files TEXT NOT NULL DEFAULT '[]',    -- [{"filename","additions","deletions"}]
    last_commit_at TEXT NOT NULL DEFAULT '',
    reviews_at TEXT NOT NULL DEFAULT '', -- updated_at when the PR's Gitea reviews were last read
    PRIMARY KEY (repo, idx)
);

-- Review and comment activity parsed from the mirror's comments, native Gitea comments and reviews, and the
-- bridge's shipping receipts. key: the mirror's r/rc/c<GitHub id>, gc<Gitea comment id>, g<Gitea review id>, ship.
CREATE TABLE gitea_activity (
    repo TEXT NOT NULL,
    idx INTEGER NOT NULL,
    key TEXT NOT NULL,
    login TEXT NOT NULL,                 -- the real login (GitHub's), parsed from the text for mirrored activity
    kind TEXT NOT NULL,                  -- review, inline, comment, ship
    state TEXT NOT NULL DEFAULT '',      -- reviews: APPROVED, CHANGES_REQUESTED, COMMENTED; ship: the GitHub number
    at TEXT NOT NULL,                    -- GitHub's time where the text has it
    body INTEGER NOT NULL DEFAULT 0,     -- carried text of its own
    PRIMARY KEY (repo, idx, key)
);
