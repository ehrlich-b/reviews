package db

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Identity is one person: their GitHub login, the email they sign in with and their Slack account.
type Identity struct{ Login, Email, SlackUserID, Timezone string }

// SignInRequest is someone who signed in with Google and isn't on a team.
type SignInRequest struct {
	Email string
	At    time.Time
}

// SetIdentity stores who a login is and, with a team, puts them on it: all of it or nothing. by is the admin's email.
func (s *Store) SetIdentity(p Identity, team, by string, now time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("set identity: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO identities (username, email, set_by, set_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (username) DO UPDATE SET email = excluded.email, set_by = excluded.set_by, set_at = excluded.set_at`,
		p.Login, p.Email, by, now.Unix()); err != nil {
		return fmt.Errorf("set identity: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO slack_mappings (github_username, slack_user_id, timezone) VALUES (?, ?, ?)
		ON CONFLICT (github_username) DO UPDATE SET slack_user_id = excluded.slack_user_id, timezone = excluded.timezone`,
		p.Login, p.SlackUserID, p.Timezone); err != nil {
		return fmt.Errorf("set identity: slack: %w", err)
	}
	if team != "" {
		if _, err := tx.Exec(`INSERT INTO team_memberships (team_name, username) VALUES (?, ?) ON CONFLICT (team_name, username) DO NOTHING`,
			team, p.Login); err != nil {
			return fmt.Errorf("set identity: team: %w", err)
		}
	}
	if _, err := tx.Exec(`DELETE FROM sign_in_requests WHERE email = ?`, p.Email); err != nil {
		return fmt.Errorf("set identity: %w", err)
	}
	return tx.Commit()
}

// RemoveIdentity forgets who a login is.
func (s *Store) RemoveIdentity(login string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("remove identity: %w", err)
	}
	defer tx.Rollback()
	for _, q := range []string{`DELETE FROM identities WHERE username = ?`, `DELETE FROM slack_mappings WHERE github_username = ?`} {
		if _, err := tx.Exec(q, login); err != nil {
			return fmt.Errorf("remove identity: %w", err)
		}
	}
	return tx.Commit()
}

// Emails is every login with an email.
func (s *Store) Emails() (map[string]string, error) {
	rows, err := s.db.Query(`SELECT username, email FROM identities`)
	if err != nil {
		return nil, fmt.Errorf("list emails: %w", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var login, email string
		if err := rows.Scan(&login, &email); err != nil {
			return nil, fmt.Errorf("scan email: %w", err)
		}
		out[login] = email
	}
	return out, rows.Err()
}

// LoginOf is the GitHub login of an email, "" when an admin hasn't tied it to one.
func (s *Store) LoginOf(email string) (string, error) {
	var login string
	err := s.db.QueryRow(`SELECT username FROM identities WHERE email = ?`, email).Scan(&login)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("login of email: %w", err)
	}
	return login, nil
}

// AskToSignIn notes that someone signed in with Google and wasn't let in.
func (s *Store) AskToSignIn(email string, now time.Time) error {
	if _, err := s.db.Exec(`INSERT INTO sign_in_requests (email, asked_at) VALUES (?, ?)
		ON CONFLICT (email) DO UPDATE SET asked_at = excluded.asked_at`, email, now.Unix()); err != nil {
		return fmt.Errorf("sign-in request: %w", err)
	}
	return nil
}

// SignInRequests are the people who weren't let in, the newest first.
func (s *Store) SignInRequests() ([]SignInRequest, error) {
	rows, err := s.db.Query(`SELECT email, asked_at FROM sign_in_requests ORDER BY asked_at DESC, email`)
	if err != nil {
		return nil, fmt.Errorf("sign-in requests: %w", err)
	}
	defer rows.Close()
	var out []SignInRequest
	for rows.Next() {
		var q SignInRequest
		var at int64
		if err := rows.Scan(&q.Email, &at); err != nil {
			return nil, fmt.Errorf("scan sign-in request: %w", err)
		}
		q.At = time.Unix(at, 0)
		out = append(out, q)
	}
	return out, rows.Err()
}
