-- Stacks: each PR's head branch and the base it merges into, so the nag can
-- send a stacked PR to whoever reviewed an earlier layer. Additive only: older binaries never read it.
--
-- stack_base is the first base seen that isn't the repo's default branch. GitHub retargets a stacked PR to main
-- when the PR below merges and its branch is deleted , after which base_ref alone no longer says
-- what it was stacked on; stack_base keeps it. Never overwritten once set.
CREATE TABLE pr_refs (
    repo TEXT NOT NULL,              -- "owner/repo", GitHub's name
    number INTEGER NOT NULL,         -- GitHub's number
    head_ref TEXT NOT NULL DEFAULT '',
    base_ref TEXT NOT NULL DEFAULT '',   -- the latest base seen
    stack_base TEXT NOT NULL DEFAULT '', -- the first non-default base seen; '' when it has only ever targeted the default
    updated_at TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (repo, number)
);
