package db

import (
	"fmt"
)

// GiteaPR is the Gitea sync's state for one Gitea PR.
type GiteaPR struct {
	Repo         string
	Idx          int
	Open         bool
	Pull         string
	DetailHead   string
	Additions    int
	Deletions    int
	Files        string
	LastCommitAt string
	ReviewsAt    string
}

// GiteaActivity is one parsed review, inline comment, comment or shipping receipt.
type GiteaActivity struct {
	Repo  string
	Idx   int
	Key   string
	Login string
	Kind  string
	State string
	At    string
	Body  bool
}

func (s *Store) UpsertGiteaPR(p GiteaPR) error {
	_, err := s.db.Exec(`INSERT INTO gitea_prs (repo, idx, open, pull, detail_head, additions, deletions, files,
		last_commit_at, reviews_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(repo, idx) DO UPDATE SET open=excluded.open, pull=excluded.pull, detail_head=excluded.detail_head,
			additions=excluded.additions, deletions=excluded.deletions, files=excluded.files,
			last_commit_at=excluded.last_commit_at, reviews_at=excluded.reviews_at`,
		p.Repo, p.Idx, p.Open, p.Pull, p.DetailHead, p.Additions, p.Deletions, p.Files, p.LastCommitAt, p.ReviewsAt)
	if err != nil {
		return fmt.Errorf("upsert gitea pr %s!%d: %w", p.Repo, p.Idx, err)
	}
	return nil
}

// ListGiteaPRs returns the repo's Gitea PRs (every repo when repo is "").
func (s *Store) ListGiteaPRs(repo string) ([]GiteaPR, error) {
	rows, err := s.db.Query(`SELECT repo, idx, open, pull, detail_head, additions, deletions, files, last_commit_at,
		reviews_at FROM gitea_prs WHERE ? = '' OR repo = ? ORDER BY repo, idx`, repo, repo)
	if err != nil {
		return nil, fmt.Errorf("list gitea prs: %w", err)
	}
	defer rows.Close()
	var out []GiteaPR
	for rows.Next() {
		var p GiteaPR
		if err := rows.Scan(&p.Repo, &p.Idx, &p.Open, &p.Pull, &p.DetailHead, &p.Additions, &p.Deletions, &p.Files,
			&p.LastCommitAt, &p.ReviewsAt); err != nil {
			return nil, fmt.Errorf("scan gitea pr: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) UpsertGiteaActivity(acts []GiteaActivity) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("upsert gitea activity: %w", err)
	}
	defer tx.Rollback()
	for _, a := range acts {
		if _, err := tx.Exec(`INSERT INTO gitea_activity (repo, idx, key, login, kind, state, at, body)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(repo, idx, key) DO UPDATE SET login=excluded.login,
			kind=excluded.kind, state=excluded.state, at=excluded.at, body=excluded.body`,
			a.Repo, a.Idx, a.Key, a.Login, a.Kind, a.State, a.At, a.Body); err != nil {
			return fmt.Errorf("upsert gitea activity: %w", err)
		}
	}
	return tx.Commit()
}

// ListGiteaActivity returns one Gitea PR's activity, oldest first.
func (s *Store) ListGiteaActivity(repo string, idx int) ([]GiteaActivity, error) {
	rows, err := s.db.Query(`SELECT repo, idx, key, login, kind, state, at, body FROM gitea_activity
		WHERE repo = ? AND idx = ? ORDER BY at, key`, repo, idx)
	if err != nil {
		return nil, fmt.Errorf("list gitea activity: %w", err)
	}
	defer rows.Close()
	var out []GiteaActivity
	for rows.Next() {
		var a GiteaActivity
		if err := rows.Scan(&a.Repo, &a.Idx, &a.Key, &a.Login, &a.Kind, &a.State, &a.At, &a.Body); err != nil {
			return nil, fmt.Errorf("scan gitea activity: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
