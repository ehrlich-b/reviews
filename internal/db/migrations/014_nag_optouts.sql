-- "Not me" (pr set), mutes (pr empty) and admin away marks (kind 'away', pr empty).
CREATE TABLE nag_optouts (
    login TEXT NOT NULL,
    pr TEXT NOT NULL DEFAULT '',  -- "owner/repo#123" for "not me"; '' for mute/away
    kind TEXT NOT NULL,           -- notme, mute, away
    until TEXT NOT NULL,          -- RFC 3339; '9999-12-31T00:00:00Z' for always
    at TEXT NOT NULL,
    PRIMARY KEY (login, pr, kind)
);
