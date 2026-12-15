-- When the sync first saw the PR's current head: the nearest thing to a push time. last_commit_at can't stand in for
-- it: a commit keeps its own date however late it is pushed, and merging the default branch in is left out of it.
-- '' for rows stored before this migration, until their head moves. Older binaries never read it.
ALTER TABLE pull_requests ADD COLUMN head_seen_at TEXT NOT NULL DEFAULT '';
