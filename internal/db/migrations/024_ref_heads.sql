-- The last head commit seen of each PR, kept after it merges or closes: pull_requests drops it then, and a stored review
-- of a merged PR couldn't be told from one that misses its last commits. '' until the next complete sync of its repo.
-- Older binaries never read it.
ALTER TABLE pr_refs ADD COLUMN head_sha TEXT NOT NULL DEFAULT '';
