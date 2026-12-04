-- The #reviews gate's own source: every GitHub PR linked in a top-level #reviews message (or a thread reply
-- broadcast to the channel), with when it was first posted there. repo is "owner/repo", lower case. The earliest
-- post wins: first_posted_at only ever moves earlier. ts is that message's Slack ts, first_posted_at the same moment
-- as fixed-width UTC (2006-01-02T15:04:05.000000Z) so text order is time order.
CREATE TABLE reviews_posted (
    repo            TEXT NOT NULL,
    number          INTEGER NOT NULL,
    first_posted_at TEXT NOT NULL,
    ts              TEXT NOT NULL,
    channel         TEXT NOT NULL,
    PRIMARY KEY (repo, number)
);
