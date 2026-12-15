package db

import (
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// What sign-in stores (migration 026). Callers pass hashes of codes, tokens and session ids, never the values.

// ErrAuthGone is a code, token or session that isn't there, has expired, was used or was revoked.
var ErrAuthGone = errors.New("not valid any more")

// AuthPerson is someone who signed in.
type AuthPerson struct {
	Sub         string // the provider's id for the account: an email can be given to someone else
	Email       string
	GoogleToken []byte // encrypted; nil when the provider gave none
	ConfirmedAt time.Time
}

// AuthGrant is one app that one person approved.
type AuthGrant struct {
	ID, Sub, ClientHash, ClientName string
	Revoked                         bool
}

// AuthCode is an authorization code's row, with its grant.
type AuthCode struct {
	Grant       AuthGrant
	RedirectURI string
	Challenge   string
	Expires     time.Time
	Used        bool
}

// AuthRefresh is a refresh token's row, with its grant. UsedAt is zero until it was exchanged.
type AuthRefresh struct {
	Grant   AuthGrant
	Expires time.Time
	UsedAt  time.Time
}

// AuthKey is this service's own random key of that name, made on first use. It stays the same across restarts.
func (s *Store) AuthKey(name string) ([]byte, error) {
	fresh := make([]byte, 32)
	if _, err := rand.Read(fresh); err != nil {
		return nil, fmt.Errorf("auth key: %w", err)
	}
	if _, err := s.db.Exec(`INSERT INTO auth_keys (name, value) VALUES (?, ?) ON CONFLICT (name) DO NOTHING`, name, fresh); err != nil {
		return nil, fmt.Errorf("auth key: %w", err)
	}
	var key []byte
	if err := s.db.QueryRow(`SELECT value FROM auth_keys WHERE name = ?`, name).Scan(&key); err != nil {
		return nil, fmt.Errorf("auth key: %w", err)
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("auth key %s: %d bytes, want 32", name, len(key))
	}
	return key, nil
}

// SavePerson stores a sign-in. A sign-in without a provider token keeps the one from before.
func (s *Store) SavePerson(p AuthPerson) error {
	if _, err := s.db.Exec(`INSERT INTO auth_people (sub, email, google_token, confirmed_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (sub) DO UPDATE SET email = excluded.email, google_token = COALESCE(excluded.google_token, google_token),
		confirmed_at = excluded.confirmed_at`, p.Sub, p.Email, p.GoogleToken, p.ConfirmedAt.Unix()); err != nil {
		return fmt.Errorf("save person: %w", err)
	}
	return nil
}

// Person is who signed in with that id. ErrAuthGone when nobody did.
func (s *Store) Person(sub string) (AuthPerson, error) {
	p := AuthPerson{Sub: sub}
	var at int64
	err := s.db.QueryRow(`SELECT email, google_token, confirmed_at FROM auth_people WHERE sub = ?`, sub).Scan(&p.Email, &p.GoogleToken, &at)
	if err != nil {
		return p, authErr("person", err)
	}
	p.ConfirmedAt = time.Unix(at, 0)
	return p, nil
}

// AddSession stores a browser session.
func (s *Store) AddSession(hash, sub string, expires time.Time) error {
	if _, err := s.db.Exec(`INSERT INTO auth_sessions (hash, sub, expires_at) VALUES (?, ?, ?)`, hash, sub, expires.Unix()); err != nil {
		return fmt.Errorf("add session: %w", err)
	}
	return nil
}

// SessionPerson is whose session it is.
func (s *Store) SessionPerson(hash string, now time.Time) (AuthPerson, error) {
	var sub string
	err := s.db.QueryRow(`SELECT sub FROM auth_sessions WHERE hash = ? AND expires_at > ?`, hash, now.Unix()).Scan(&sub)
	if err != nil {
		return AuthPerson{}, authErr("session", err)
	}
	return s.Person(sub)
}

// EndSession ends one browser session.
func (s *Store) EndSession(hash string) error {
	if _, err := s.db.Exec(`DELETE FROM auth_sessions WHERE hash = ?`, hash); err != nil {
		return fmt.Errorf("end session: %w", err)
	}
	return nil
}

// AddGrant stores an approval and its authorization code.
func (s *Store) AddGrant(g AuthGrant, codeHash, redirectURI, challenge string, now, expires time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("add grant: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO auth_grants (id, sub, client_hash, client_name, created_at) VALUES (?, ?, ?, ?, ?)`,
		g.ID, g.Sub, g.ClientHash, g.ClientName, now.Unix()); err != nil {
		return fmt.Errorf("add grant: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO auth_codes (hash, grant_id, redirect_uri, challenge, expires_at) VALUES (?, ?, ?, ?, ?)`,
		codeHash, g.ID, redirectURI, challenge, expires.Unix()); err != nil {
		return fmt.Errorf("add code: %w", err)
	}
	return tx.Commit()
}

const grantColumns = `g.id, g.sub, g.client_hash, g.client_name, g.revoked_at != 0`

// Code finds an authorization code, used or not.
func (s *Store) Code(hash string) (AuthCode, error) {
	var c AuthCode
	var expires int64
	g := &c.Grant
	err := s.db.QueryRow(`SELECT c.redirect_uri, c.challenge, c.expires_at, c.used_at != 0, `+grantColumns+`
		FROM auth_codes c JOIN auth_grants g ON g.id = c.grant_id WHERE c.hash = ?`, hash).
		Scan(&c.RedirectURI, &c.Challenge, &expires, &c.Used, &g.ID, &g.Sub, &g.ClientHash, &g.ClientName, &g.Revoked)
	if err != nil {
		return c, authErr("code", err)
	}
	c.Expires = time.Unix(expires, 0)
	return c, nil
}

// Refresh finds a refresh token, used or not.
func (s *Store) Refresh(hash string) (AuthRefresh, error) {
	var r AuthRefresh
	var expires, used int64
	g := &r.Grant
	err := s.db.QueryRow(`SELECT t.expires_at, t.used_at, `+grantColumns+`
		FROM auth_tokens t JOIN auth_grants g ON g.id = t.grant_id WHERE t.hash = ? AND t.kind = 'refresh'`, hash).
		Scan(&expires, &used, &g.ID, &g.Sub, &g.ClientHash, &g.ClientName, &g.Revoked)
	if err != nil {
		return r, authErr("refresh token", err)
	}
	r.Expires = time.Unix(expires, 0)
	if used != 0 {
		r.UsedAt = time.Unix(used, 0)
	}
	return r, nil
}

// AuthPair is a new access token and refresh token, hashed.
type AuthPair struct {
	Access, Refresh               string
	AccessExpires, RefreshExpires time.Time
}

// UseCode trades a code for tokens, once: ErrAuthGone when it was used, has expired or its grant was revoked.
func (s *Store) UseCode(hash string, p AuthPair, now time.Time) error {
	return s.trade(p, `UPDATE auth_codes SET used_at = ? WHERE hash = ? AND used_at = 0 AND expires_at > ?
		AND grant_id IN (SELECT id FROM auth_grants WHERE revoked_at = 0) RETURNING grant_id`, now.Unix(), hash, now.Unix())
}

// UseRefresh trades a refresh token for new ones. One used at or after again is taken once more: its answer may have been
// lost, or two processes that share it refreshed at the same time. p.Refresh is the same then. used_at stays the first use.
func (s *Store) UseRefresh(hash string, p AuthPair, now, again time.Time) error {
	return s.trade(p, `UPDATE auth_tokens SET used_at = CASE used_at WHEN 0 THEN ? ELSE used_at END
		WHERE hash = ? AND kind = 'refresh' AND expires_at > ? AND (used_at = 0 OR used_at >= ?)
		AND grant_id IN (SELECT id FROM auth_grants WHERE revoked_at = 0) RETURNING grant_id`, now.Unix(), hash, now.Unix(), again.Unix())
}

// trade marks what is handed in as used and stores the new pair, both or neither. The update comes first, so two requests
// at once can't both find it unused.
func (s *Store) trade(p AuthPair, use string, args ...any) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("issue tokens: %w", err)
	}
	defer tx.Rollback()
	var grant string
	if err := tx.QueryRow(use, args...).Scan(&grant); err != nil {
		return authErr("issue tokens", err)
	}
	if _, err := tx.Exec(`INSERT INTO auth_tokens (hash, grant_id, kind, expires_at) VALUES (?, ?, 'access', ?), (?, ?, 'refresh', ?)
		ON CONFLICT (hash) DO NOTHING`,
		p.Access, grant, p.AccessExpires.Unix(), p.Refresh, grant, p.RefreshExpires.Unix()); err != nil {
		return fmt.Errorf("issue tokens: %w", err)
	}
	return tx.Commit()
}

// AccessPerson is whose access token it is.
func (s *Store) AccessPerson(hash string, now time.Time) (AuthPerson, error) {
	var sub string
	err := s.db.QueryRow(`SELECT g.sub FROM auth_tokens t JOIN auth_grants g ON g.id = t.grant_id
		WHERE t.hash = ? AND t.kind = 'access' AND t.expires_at > ? AND g.revoked_at = 0`, hash, now.Unix()).Scan(&sub)
	if err != nil {
		return AuthPerson{}, authErr("access token", err)
	}
	return s.Person(sub)
}

// TokenGrant is the grant a token of either kind belongs to.
func (s *Store) TokenGrant(hash string) (AuthGrant, error) {
	var g AuthGrant
	err := s.db.QueryRow(`SELECT `+grantColumns+` FROM auth_tokens t JOIN auth_grants g ON g.id = t.grant_id WHERE t.hash = ?`, hash).
		Scan(&g.ID, &g.Sub, &g.ClientHash, &g.ClientName, &g.Revoked)
	if err != nil {
		return g, authErr("token", err)
	}
	return g, nil
}

// RevokeGrant ends every token of one approval.
func (s *Store) RevokeGrant(id string, now time.Time) error {
	if _, err := s.db.Exec(`UPDATE auth_grants SET revoked_at = ? WHERE id = ? AND revoked_at = 0`, now.Unix(), id); err != nil {
		return fmt.Errorf("revoke grant: %w", err)
	}
	return nil
}

// RevokePerson ends everything of one person: every app's tokens, every browser session and the provider's token.
func (s *Store) RevokePerson(sub string, now time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("revoke person: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE auth_grants SET revoked_at = ? WHERE sub = ? AND revoked_at = 0`, now.Unix(), sub); err != nil {
		return fmt.Errorf("revoke person: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM auth_sessions WHERE sub = ?`, sub); err != nil {
		return fmt.Errorf("revoke person: %w", err)
	}
	if _, err := tx.Exec(`UPDATE auth_people SET google_token = NULL, confirmed_at = 0 WHERE sub = ?`, sub); err != nil {
		return fmt.Errorf("revoke person: %w", err)
	}
	return tx.Commit()
}

// PruneAuth deletes what has expired. A used refresh token stays until then, so using it again is still noticed.
func (s *Store) PruneAuth(now time.Time) error {
	for _, q := range []string{
		`DELETE FROM auth_sessions WHERE expires_at <= ?`,
		`DELETE FROM auth_tokens WHERE expires_at <= ?`,
		// A code stays a day, so one that is replayed still ends its grant.
		`DELETE FROM auth_codes WHERE expires_at <= ? - 86400`,
		`DELETE FROM auth_grants WHERE created_at <= ? - 86400 AND NOT EXISTS (SELECT 1 FROM auth_tokens t WHERE t.grant_id = auth_grants.id)
			AND NOT EXISTS (SELECT 1 FROM auth_codes c WHERE c.grant_id = auth_grants.id)`,
	} {
		if _, err := s.db.Exec(q, now.Unix()); err != nil {
			return fmt.Errorf("prune sign-ins: %w", err)
		}
	}
	return nil
}

func authErr(what string, err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%s: %w", what, ErrAuthGone)
	}
	return fmt.Errorf("%s: %w", what, err)
}
