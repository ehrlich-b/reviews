-- Sign-in: who signed in, their browser sessions, and the apps they let read reviews and ask for them. Codes, tokens and
-- session ids are stored as SHA-256 hashes. Times are Unix seconds, 0 for never. Older binaries never read these tables.
CREATE TABLE auth_keys (
    name  TEXT PRIMARY KEY,
    value BLOB NOT NULL
);

-- google_token is the person's refresh token at the sign-in provider, encrypted. confirmed_at is when the provider last
-- said the account is still good.
CREATE TABLE auth_people (
    sub          TEXT PRIMARY KEY,
    email        TEXT NOT NULL,
    google_token BLOB,
    confirmed_at INTEGER NOT NULL
);

CREATE TABLE auth_sessions (
    hash       TEXT PRIMARY KEY,
    sub        TEXT NOT NULL REFERENCES auth_people (sub),
    expires_at INTEGER NOT NULL
);

-- One approval of one app by one person. Every token that comes from it ends when it is revoked.
CREATE TABLE auth_grants (
    id          TEXT PRIMARY KEY,
    sub         TEXT NOT NULL REFERENCES auth_people (sub),
    client_hash TEXT NOT NULL,
    client_name TEXT NOT NULL,
    created_at  INTEGER NOT NULL,
    revoked_at  INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE auth_codes (
    hash         TEXT PRIMARY KEY,
    grant_id     TEXT NOT NULL REFERENCES auth_grants (id),
    redirect_uri TEXT NOT NULL,
    challenge    TEXT NOT NULL,
    expires_at   INTEGER NOT NULL,
    used_at      INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE auth_tokens (
    hash       TEXT PRIMARY KEY,
    grant_id   TEXT NOT NULL REFERENCES auth_grants (id),
    kind       TEXT NOT NULL CHECK (kind IN ('access', 'refresh')),
    expires_at INTEGER NOT NULL,
    used_at    INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX auth_tokens_grant ON auth_tokens (grant_id);
