-- Every nag tick's decisions: who would be told about which PR, and why not.
-- One row per (day, recipient, PR, suppression) so a 5-minute tick doesn't repeat itself.
CREATE TABLE nag_plan (
    id INTEGER PRIMARY KEY,
    run_id TEXT NOT NULL,
    at TEXT NOT NULL,
    day TEXT NOT NULL,            -- recipient's local date
    mode TEXT NOT NULL,           -- effective mode when planned
    recipient TEXT NOT NULL,      -- GitHub login
    repo TEXT NOT NULL,
    number INTEGER NOT NULL,
    court TEXT NOT NULL,          -- reviewer / author / escalation
    role TEXT NOT NULL,           -- requested, routed, backup, prior-reviewer, ...
    reason TEXT NOT NULL,
    would_send INTEGER NOT NULL,
    suppressed_by TEXT NOT NULL DEFAULT '',
    sent INTEGER NOT NULL DEFAULT 0
);

CREATE UNIQUE INDEX nag_plan_dedup ON nag_plan(day, recipient, repo, number, suppressed_by);
CREATE INDEX nag_plan_at ON nag_plan(at);
CREATE INDEX nag_plan_pr ON nag_plan(repo, number, recipient);
