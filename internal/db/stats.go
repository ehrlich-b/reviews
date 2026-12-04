package db

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
)

// StatsPR is one PR of any state for the review-load metrics, with its submitted reviews.
type StatsPR struct {
	Repo        string        `json:"repo"`
	Number      int           `json:"number"`
	Author      string        `json:"author"`
	AuthorKind  string        `json:"author_kind"`
	CreatedAt   string        `json:"created_at"`
	ReadyAt     string        `json:"ready_at"`
	MergedAt    string        `json:"merged_at"`
	ClosedAt    string        `json:"closed_at"`
	Draft       *bool         `json:"draft"` // nil: unknown
	MergeKnown  bool          `json:"merge_known"`
	Lines       int           `json:"lines"`
	SizeLines   int           `json:"size_lines"`
	Source      string        `json:"source"`
	SeededUntil string        `json:"seeded_until,omitempty"`
	Tier        string        `json:"tier,omitempty"`
	Files       []string      `json:"files,omitempty"`
	Reviews     []StatsReview `json:"reviews"`
}

// StatsReview is one submitted review.
type StatsReview struct {
	Key          string `json:"key"`
	Reviewer     string `json:"reviewer"`
	ReviewerKind string `json:"reviewer_kind"`
	State        string `json:"state"`
	SubmittedAt  string `json:"submitted_at"`
	Commented    bool   `json:"commented"`
}

// UpsertStatsPRs stores PRs and adds or updates their reviews by key, in one transaction. A seeded PR keeps its
// seed cut, and reviews derived from inline comments (rc...) before that cut are dropped: the seed has them as
// GitHub reviews already. An unknown draft state keeps the last known one (the seed's).
func (s *Store) UpsertStatsPRs(prs []StatsPR) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("upsert stats: %w", err)
	}
	defer tx.Rollback()
	for _, p := range prs {
		var draft any
		if p.Draft != nil {
			draft = *p.Draft
		}
		files, _ := json.Marshal(p.Files)
		if p.Files == nil {
			files = []byte("[]")
		}
		if _, err := tx.Exec(`INSERT INTO stats_prs (repo, number, author, author_kind, created_at, ready_at, merged_at,
			closed_at, draft, merge_known, lines, size_lines, source, seeded_until, tier, files)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(repo, number) DO UPDATE SET author=excluded.author, author_kind=excluded.author_kind,
				created_at=excluded.created_at, ready_at=excluded.ready_at, merged_at=excluded.merged_at,
				closed_at=excluded.closed_at, draft=coalesce(excluded.draft, stats_prs.draft), merge_known=excluded.merge_known,
				lines=excluded.lines, size_lines=excluded.size_lines, source=excluded.source,
				seeded_until=max(stats_prs.seeded_until, excluded.seeded_until), tier=excluded.tier,
				files=CASE WHEN excluded.files = '[]' THEN stats_prs.files ELSE excluded.files END`,
			p.Repo, p.Number, p.Author, p.AuthorKind, p.CreatedAt, p.ReadyAt, p.MergedAt, p.ClosedAt, draft,
			p.MergeKnown, p.Lines, p.SizeLines, p.Source, p.SeededUntil, p.Tier, string(files)); err != nil {
			return fmt.Errorf("upsert stats %s#%d: %w", p.Repo, p.Number, err)
		}
		var cut string
		if err := tx.QueryRow(`SELECT seeded_until FROM stats_prs WHERE repo = ? AND number = ?`, p.Repo, p.Number).Scan(&cut); err != nil {
			return fmt.Errorf("upsert stats %s#%d: %w", p.Repo, p.Number, err)
		}
		if cut != "" {
			if _, err := tx.Exec(`DELETE FROM stats_reviews WHERE repo = ? AND number = ? AND key LIKE 'rc%' AND submitted_at < ?`,
				p.Repo, p.Number, cut); err != nil {
				return fmt.Errorf("upsert stats %s#%d: %w", p.Repo, p.Number, err)
			}
		}
		for _, r := range p.Reviews {
			if cut != "" && strings.HasPrefix(r.Key, "rc") && r.SubmittedAt < cut {
				continue
			}
			if _, err := tx.Exec(`INSERT INTO stats_reviews (repo, number, key, reviewer, reviewer_kind, state,
				submitted_at, commented) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT(repo, number, key) DO UPDATE SET reviewer=excluded.reviewer,
					reviewer_kind=excluded.reviewer_kind, state=excluded.state, submitted_at=excluded.submitted_at,
					commented=excluded.commented`,
				p.Repo, p.Number, r.Key, r.Reviewer, r.ReviewerKind, r.State, r.SubmittedAt, r.Commented); err != nil {
				return fmt.Errorf("upsert stats %s#%d: %w", p.Repo, p.Number, err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("upsert stats: %w", err)
	}
	return nil
}

// GetStatsPR returns one stored PR without its reviews, or nil.
func (s *Store) GetStatsPR(repo string, number int) (*StatsPR, error) {
	p := StatsPR{Repo: repo, Number: number}
	var draft sql.NullBool
	var files string
	err := s.db.QueryRow(`SELECT author, author_kind, created_at, ready_at, merged_at, closed_at, draft, merge_known,
		lines, size_lines, source, seeded_until, tier, files FROM stats_prs WHERE repo = ? AND number = ?`, repo, number).Scan(
		&p.Author, &p.AuthorKind, &p.CreatedAt, &p.ReadyAt, &p.MergedAt, &p.ClosedAt, &draft, &p.MergeKnown,
		&p.Lines, &p.SizeLines, &p.Source, &p.SeededUntil, &p.Tier, &files)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get stats %s#%d: %w", repo, number, err)
	}
	if draft.Valid {
		p.Draft = &draft.Bool
	}
	json.Unmarshal([]byte(files), &p.Files)
	return &p, nil
}

// ListStatsPRs returns PRs created before until that were created, or still open, at or after since (RFC 3339),
// with their reviews.
func (s *Store) ListStatsPRs(since, until string) ([]StatsPR, error) {
	rows, err := s.db.Query(`SELECT repo, number, author, author_kind, created_at, ready_at, merged_at, closed_at,
		draft, merge_known, lines, size_lines, source, seeded_until, tier, files FROM stats_prs
		WHERE created_at < ? AND (created_at >= ? OR closed_at = '' OR closed_at >= ?) ORDER BY repo, number`,
		until, since, since)
	if err != nil {
		return nil, fmt.Errorf("list stats: %w", err)
	}
	defer rows.Close()
	var out []StatsPR
	index := map[string]int{}
	for rows.Next() {
		var p StatsPR
		var draft sql.NullBool
		var files string
		if err := rows.Scan(&p.Repo, &p.Number, &p.Author, &p.AuthorKind, &p.CreatedAt, &p.ReadyAt, &p.MergedAt,
			&p.ClosedAt, &draft, &p.MergeKnown, &p.Lines, &p.SizeLines, &p.Source, &p.SeededUntil, &p.Tier, &files); err != nil {
			return nil, fmt.Errorf("scan stats: %w", err)
		}
		if draft.Valid {
			p.Draft = &draft.Bool
		}
		json.Unmarshal([]byte(files), &p.Files)
		index[fmt.Sprintf("%s#%d", p.Repo, p.Number)] = len(out)
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list stats: %w", err)
	}
	rrows, err := s.db.Query(`SELECT repo, number, key, reviewer, reviewer_kind, state, submitted_at, commented
		FROM stats_reviews ORDER BY repo, number, submitted_at, key`)
	if err != nil {
		return nil, fmt.Errorf("list stats reviews: %w", err)
	}
	defer rrows.Close()
	for rrows.Next() {
		var repo string
		var number int
		var r StatsReview
		if err := rrows.Scan(&repo, &number, &r.Key, &r.Reviewer, &r.ReviewerKind, &r.State, &r.SubmittedAt, &r.Commented); err != nil {
			return nil, fmt.Errorf("scan stats review: %w", err)
		}
		if i, ok := index[fmt.Sprintf("%s#%d", repo, number)]; ok {
			out[i].Reviews = append(out[i].Reviews, r)
		}
	}
	return out, rrows.Err()
}

// ListStatsReviews returns one PR's stored reviews, oldest first.
func (s *Store) ListStatsReviews(repo string, number int) ([]StatsReview, error) {
	rows, err := s.db.Query(`SELECT key, reviewer, reviewer_kind, state, submitted_at, commented FROM stats_reviews
		WHERE repo = ? AND number = ? ORDER BY submitted_at, key`, repo, number)
	if err != nil {
		return nil, fmt.Errorf("list stats reviews %s#%d: %w", repo, number, err)
	}
	defer rows.Close()
	var out []StatsReview
	for rows.Next() {
		var r StatsReview
		if err := rows.Scan(&r.Key, &r.Reviewer, &r.ReviewerKind, &r.State, &r.SubmittedAt, &r.Commented); err != nil {
			return nil, fmt.Errorf("scan stats review: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// MergedCountsByAuthorSince counts PRs merged in [since, until] per author, from the stats table (the seed plus the
// mirror), whose merge times are GitHub's. Unlike merged_prs it doesn't depend on when a row was first stored, so a
// window over it reads right from the first scrape.
func (s *Store) MergedCountsByAuthorSince(since, until string) (map[string]int, error) {
	rows, err := s.db.Query(`SELECT author, COUNT(*) FROM stats_prs
		WHERE merged_at != '' AND merged_at >= ? AND merged_at <= ? AND author != '' GROUP BY author`, since, until)
	if err != nil {
		return nil, fmt.Errorf("merged counts since: %w", err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var a string
		var n int
		if err := rows.Scan(&a, &n); err != nil {
			return nil, fmt.Errorf("scan merged count: %w", err)
		}
		out[a] = n
	}
	return out, rows.Err()
}
