package db

import (
	"database/sql"
	"errors"
	"fmt"
)

// ReviewsPosted is one PR linked in the review channel: repo is "owner/repo" in lower case, FirstPostedAt is
// fixed-width UTC ("2006-01-02T15:04:05.000000Z") and TS the Slack ts of that message.
type ReviewsPosted struct {
	Repo          string
	Number        int
	FirstPostedAt string
	TS            string
	Channel       string
}

// ReviewsReaderKey holds the reader's high-water mark: the newest message ts it has read, for its start date.
const ReviewsReaderKey = "reviews_reader_mark"

// RecordReviewsPosted stores one complete read of the channel in a single transaction: each PR keeps its earliest
// post, and the reader's mark moves to mark (unless mark is ""), so a failed read leaves both as they were. reset
// first empties the table: the read starts over because the start date, channel or orgs changed.
func (s *Store) RecordReviewsPosted(rows []ReviewsPosted, mark string, reset bool) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("record reviews posted: %w", err)
	}
	defer tx.Rollback()
	if reset {
		if _, err := tx.Exec(`DELETE FROM reviews_posted`); err != nil {
			return fmt.Errorf("reset reviews posted: %w", err)
		}
	}
	for _, r := range rows {
		if _, err := tx.Exec(`INSERT INTO reviews_posted (repo, number, first_posted_at, ts, channel) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(repo, number) DO UPDATE SET first_posted_at = excluded.first_posted_at, ts = excluded.ts,
				channel = excluded.channel
			WHERE excluded.first_posted_at < reviews_posted.first_posted_at`,
			r.Repo, r.Number, r.FirstPostedAt, r.TS, r.Channel); err != nil {
			return fmt.Errorf("record reviews posted %s#%d: %w", r.Repo, r.Number, err)
		}
	}
	if mark != "" {
		if _, err := tx.Exec(`INSERT INTO config (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			ReviewsReaderKey, mark); err != nil {
			return fmt.Errorf("record reviews reader mark: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("record reviews posted: %w", err)
	}
	return nil
}

// ReviewsReaderMark is the reader's stored mark, or "" before its first complete read.
func (s *Store) ReviewsReaderMark() (string, error) {
	v, err := s.GetConfig(ReviewsReaderKey)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// ListReviewsPosted is every PR the reader has recorded.
func (s *Store) ListReviewsPosted() ([]ReviewsPosted, error) {
	rows, err := s.db.Query(`SELECT repo, number, first_posted_at, ts, channel FROM reviews_posted ORDER BY first_posted_at, repo, number`)
	if err != nil {
		return nil, fmt.Errorf("list reviews posted: %w", err)
	}
	defer rows.Close()
	var out []ReviewsPosted
	for rows.Next() {
		var r ReviewsPosted
		if err := rows.Scan(&r.Repo, &r.Number, &r.FirstPostedAt, &r.TS, &r.Channel); err != nil {
			return nil, fmt.Errorf("scan reviews posted: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
