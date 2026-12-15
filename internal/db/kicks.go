package db

import (
	"encoding/json"
	"fmt"
	"time"
)

// KickTime is how a kick's times are stored and served: UTC with milliseconds, always the same length.
const KickTime = "2006-01-02T15:04:05.000Z"

// Kick is one request to review a set now (migration 025).
type Kick struct {
	ID    int64
	SetID string
	PRs   []string // the set's targets when it was kicked: "owner/name#12", lower case
	By    string
	At    time.Time
	Used  bool // a run took it
}

// AddKick stores a kick.
func (s *Store) AddKick(k Kick) error {
	prs, err := json.Marshal(k.PRs)
	if err != nil {
		return fmt.Errorf("add kick: %w", err)
	}
	if _, err := s.db.Exec(`INSERT INTO review_kicks (set_id, prs, kicked_by, kicked_at) VALUES (?, ?, ?, ?)`,
		k.SetID, string(prs), k.By, k.At.UTC().Format(KickTime)); err != nil {
		return fmt.Errorf("add kick: %w", err)
	}
	return nil
}

// Kicks is every kick that no run took yet, and every one since a time, the oldest first.
func (s *Store) Kicks(since time.Time) ([]Kick, error) {
	rows, err := s.db.Query(`SELECT id, set_id, prs, kicked_by, kicked_at, used_at != '' FROM review_kicks
		WHERE used_at = '' OR kicked_at >= ? ORDER BY kicked_at, id`, since.UTC().Format(KickTime))
	if err != nil {
		return nil, fmt.Errorf("list kicks: %w", err)
	}
	defer rows.Close()
	var out []Kick
	for rows.Next() {
		var k Kick
		var prs, at string
		if err := rows.Scan(&k.ID, &k.SetID, &prs, &k.By, &at, &k.Used); err != nil {
			return nil, fmt.Errorf("scan kick: %w", err)
		}
		if err := json.Unmarshal([]byte(prs), &k.PRs); err != nil {
			return nil, fmt.Errorf("kick %d: %w", k.ID, err)
		}
		if k.At, err = time.Parse(KickTime, at); err != nil {
			return nil, fmt.Errorf("kick %d: %w", k.ID, err)
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// UseKick records that a run took the kick.
func (s *Store) UseKick(id int64, at time.Time) error {
	if _, err := s.db.Exec(`UPDATE review_kicks SET used_at = ? WHERE id = ? AND used_at = ''`, at.UTC().Format(KickTime), id); err != nil {
		return fmt.Errorf("use kick %d: %w", id, err)
	}
	return nil
}
