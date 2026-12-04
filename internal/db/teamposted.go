package db

import (
	"database/sql"
	"errors"
	"fmt"
)

// TeamPosted is one PR linked in a team channel (NAG_TEAM_CHANNELS): the same fields as ReviewsPosted.
type TeamPosted = ReviewsPosted

// teamReaderKey is a team channel reader's mark in config, one per channel.
func teamReaderKey(channel string) string { return "team_reader_mark:" + channel }

// TeamPostedStore is one team channel's rows in team_posted and its reader's mark: what reviewsposted.Reader reads
// and writes for that channel, with the same methods as #reviews' own (Store's ReviewsReaderMark, RecordReviewsPosted
// and ListReviewsPosted), so the channel is read exactly as #reviews is.
type TeamPostedStore struct {
	S       *Store
	Channel string
}

// RecordReviewsPosted stores one complete read of the channel in a single transaction, as Store.RecordReviewsPosted
// does for #reviews: each PR keeps its earliest post in this channel, the mark moves (unless mark is ""), and reset
// first empties this channel's rows.
func (t TeamPostedStore) RecordReviewsPosted(rows []ReviewsPosted, mark string, reset bool) error {
	tx, err := t.S.db.Begin()
	if err != nil {
		return fmt.Errorf("record team posted: %w", err)
	}
	defer tx.Rollback()
	if reset {
		if _, err := tx.Exec(`DELETE FROM team_posted WHERE channel = ?`, t.Channel); err != nil {
			return fmt.Errorf("reset team posted: %w", err)
		}
	}
	for _, r := range rows {
		if _, err := tx.Exec(`INSERT INTO team_posted (channel, repo, number, first_posted_at, ts) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(channel, repo, number) DO UPDATE SET first_posted_at = excluded.first_posted_at, ts = excluded.ts
			WHERE excluded.first_posted_at < team_posted.first_posted_at`,
			t.Channel, r.Repo, r.Number, r.FirstPostedAt, r.TS); err != nil {
			return fmt.Errorf("record team posted %s#%d: %w", r.Repo, r.Number, err)
		}
	}
	if mark != "" {
		if _, err := tx.Exec(`INSERT INTO config (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			teamReaderKey(t.Channel), mark); err != nil {
			return fmt.Errorf("record team reader mark: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("record team posted: %w", err)
	}
	return nil
}

// ReviewsReaderMark is this channel's reader mark, or "" before its first complete read.
func (t TeamPostedStore) ReviewsReaderMark() (string, error) {
	v, err := t.S.GetConfig(teamReaderKey(t.Channel))
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// ListReviewsPosted is every PR recorded for this channel.
func (t TeamPostedStore) ListReviewsPosted() ([]ReviewsPosted, error) {
	all, err := t.S.ListTeamPosted()
	if err != nil {
		return nil, err
	}
	var out []ReviewsPosted
	for _, r := range all {
		if r.Channel == t.Channel {
			out = append(out, r)
		}
	}
	return out, nil
}

// ListTeamPosted is every PR recorded for every team channel, earliest first.
func (s *Store) ListTeamPosted() ([]TeamPosted, error) {
	rows, err := s.db.Query(`SELECT repo, number, first_posted_at, ts, channel FROM team_posted ORDER BY first_posted_at, repo, number, channel`)
	if err != nil {
		return nil, fmt.Errorf("list team posted: %w", err)
	}
	defer rows.Close()
	var out []TeamPosted
	for rows.Next() {
		var r TeamPosted
		if err := rows.Scan(&r.Repo, &r.Number, &r.FirstPostedAt, &r.TS, &r.Channel); err != nil {
			return nil, fmt.Errorf("scan team posted: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
