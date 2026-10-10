package db

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

func TestRepoSnapshotAtomicFailure(t *testing.T) {
	store := testStore(t)
	pr := basePR("acme/repo", 1)
	if err := store.ApplyRepoSnapshot(pr.Repo, []*PullRequest{pr}, "complete", pr.SyncedAt, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`CREATE TRIGGER reject_snapshot BEFORE UPDATE ON sync_state BEGIN SELECT RAISE(ABORT, 'fixture failure'); END`); err != nil {
		t.Fatal(err)
	}
	replacement := basePR(pr.Repo, 2)
	if err := store.ApplyRepoSnapshot(pr.Repo, []*PullRequest{replacement}, "complete", "2026-10-10T00:00:00Z", nil); err == nil {
		t.Fatal("expected transaction failure")
	}
	rows, err := store.ListPRs()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Number != 1 || rows[0].SyncedAt != pr.SyncedAt {
		t.Fatalf("failed snapshot changed rows: %+v", rows)
	}
}

func TestRepoSnapshotMigrationAndReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	legacy, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.Exec(`CREATE TABLE schema_migrations(version TEXT PRIMARY KEY, applied_at DATETIME DEFAULT CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".sql") || entry.Name() == "012_repo_snapshots.sql" {
			continue
		}
		migration, err := migrationsFS.ReadFile("migrations/" + entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := legacy.Exec(string(migration)); err != nil {
			t.Fatal(err)
		}
		if _, err := legacy.Exec(`INSERT INTO schema_migrations(version) VALUES(?)`, entry.Name()); err != nil {
			t.Fatal(err)
		}
	}
	if err := upsertPR(legacy, basePR("acme/repo", 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.Exec(`INSERT INTO sync_state(repo,last_sync) VALUES('acme/repo','2026-10-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var count int
	if err := store.DB().QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version='012_repo_snapshots.sql'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	states, err := store.ListRepoSnapshots()
	if err != nil {
		t.Fatal(err)
	}
	if count != 1 || len(states) != 1 || states[0].Status != "unavailable" || states[0].LastSync != "2026-10-01T00:00:00Z" {
		t.Fatalf("count=%d states=%+v", count, states)
	}
	rows, err := store.ListPRs()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Number != 1 || !rows[0].SnapshotStale {
		t.Fatal("migration did not preserve and mark legacy row stale")
	}
}
