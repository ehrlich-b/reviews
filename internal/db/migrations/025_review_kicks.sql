-- Requests to review a set now ("kicks"). prs is the set's targets then, a JSON list of "owner/name#12" in lower case:
-- a set's id and revision change when a PR leaves or gets a commit, its PRs mostly don't. used_at is '' until a run took
-- it. Times are UTC with milliseconds, so they sort as text. Older binaries never read it.
CREATE TABLE review_kicks (
    id        INTEGER PRIMARY KEY,
    set_id    TEXT NOT NULL,
    prs       TEXT NOT NULL,
    kicked_by TEXT NOT NULL,
    kicked_at TEXT NOT NULL,
    used_at   TEXT NOT NULL DEFAULT ''
);
CREATE INDEX review_kicks_at ON review_kicks (kicked_at);
