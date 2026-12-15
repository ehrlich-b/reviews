-- Who a GitHub login is. An admin ties a login to an email and a Slack account (slack_mappings) before the person goes on a
-- team, and being on a team is what lets that email sign in. Older binaries never read these tables.
CREATE TABLE identities (
    username TEXT PRIMARY KEY COLLATE NOCASE,
    email    TEXT NOT NULL UNIQUE COLLATE NOCASE,
    set_by   TEXT NOT NULL,
    set_at   INTEGER NOT NULL
);

-- People of the allowed domain who signed in with Google and weren't let in: the admin page lists them.
CREATE TABLE sign_in_requests (
    email    TEXT PRIMARY KEY COLLATE NOCASE,
    asked_at INTEGER NOT NULL
);
