package db

import "fmt"

// PRRefs is a PR's branches (migration 021): its head, the latest base seen and the first base seen that isn't the
// repo's default branch, which survives GitHub retargeting it to main once the PR below merges.
type PRRefs struct {
	Repo      string
	Number    int
	Head      string
	Base      string
	StackBase string
	UpdatedAt string
}

// UpsertPRRefs stores refs in one transaction. An empty head or base keeps the stored one; a stored stack_base is
// never replaced, so the first non-default base seen stands.
func (s *Store) UpsertPRRefs(refs []PRRefs) error {
	if len(refs) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("upsert pr refs: %w", err)
	}
	defer tx.Rollback()
	for _, r := range refs {
		if _, err := tx.Exec(`INSERT INTO pr_refs (repo, number, head_ref, base_ref, stack_base, updated_at) VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT(repo, number) DO UPDATE SET
				head_ref = CASE WHEN excluded.head_ref != '' THEN excluded.head_ref ELSE pr_refs.head_ref END,
				base_ref = CASE WHEN excluded.base_ref != '' THEN excluded.base_ref ELSE pr_refs.base_ref END,
				stack_base = CASE WHEN pr_refs.stack_base != '' THEN pr_refs.stack_base ELSE excluded.stack_base END,
				updated_at = CASE WHEN excluded.head_ref != pr_refs.head_ref OR excluded.base_ref != pr_refs.base_ref
					OR (pr_refs.stack_base = '' AND excluded.stack_base != '') THEN excluded.updated_at ELSE pr_refs.updated_at END`,
			r.Repo, r.Number, r.Head, r.Base, r.StackBase, r.UpdatedAt); err != nil {
			return fmt.Errorf("upsert pr refs %s#%d: %w", r.Repo, r.Number, err)
		}
	}
	return tx.Commit()
}

// ListPRRefs is every stored PR's refs, by repo and number.
func (s *Store) ListPRRefs() ([]PRRefs, error) {
	rows, err := s.db.Query(`SELECT repo, number, head_ref, base_ref, stack_base, updated_at FROM pr_refs ORDER BY repo, number`)
	if err != nil {
		return nil, fmt.Errorf("list pr refs: %w", err)
	}
	defer rows.Close()
	var out []PRRefs
	for rows.Next() {
		var r PRRefs
		if err := rows.Scan(&r.Repo, &r.Number, &r.Head, &r.Base, &r.StackBase, &r.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan pr refs: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
