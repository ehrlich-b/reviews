-- Reviewer feedback. Only additions, so older binaries still run on a migrated database.
--
-- "Ask someone to review": an explicit request from one person (asker) to another (askee) to review one PR as
-- well. Not in nag_optouts: an older planner reads every nag_optouts kind it doesn't know as "away", so an ask
-- there would take the person asked out of routing on a rollback. Ended asks (reviewed, declined, merged or closed)
-- are worked out at plan time; a cancel deletes the row.
CREATE TABLE nag_asks (
    asker TEXT NOT NULL,
    askee TEXT NOT NULL,
    pr TEXT NOT NULL,             -- "owner/repo#123"
    at TEXT NOT NULL,             -- RFC 3339
    PRIMARY KEY (asker, askee, pr)
);
-- "I'm away" in advance: a range that hasn't started yet. Not in nag_optouts for the same reason: an older binary
-- reads any nag_optouts row whose until is in the future as away now. From its first day the service treats it as
-- away, and its tick moves it into nag_optouts (kind away, until the end of the last day), where older binaries read it too.
CREATE TABLE nag_away_ranges (
    login TEXT NOT NULL,
    start TEXT NOT NULL,          -- RFC 3339 UTC: the start of the first day in their zone
    until TEXT NOT NULL,          -- RFC 3339 UTC: the end of the last day in their zone
    at TEXT NOT NULL,
    PRIMARY KEY (login, start)
);
