package db

import (
	"path/filepath"
	"testing"
	"time"
)

// A write that meets another connection's open write transaction waits for it instead of failing with SQLITE_BUSY:
// the #reviews reader's write must not fail a sync step that happens to write at the same moment.
func TestWriteWaitsForAnotherWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "busy.db")
	a, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	tx, err := a.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO config (key, value) VALUES ('a', '1')`); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(300 * time.Millisecond)
		tx.Commit()
	}()
	start := time.Now()
	if err := b.SetConfig("b", "2"); err != nil {
		t.Fatalf("second writer failed instead of waiting: %v", err)
	}
	if waited := time.Since(start); waited < 200*time.Millisecond {
		t.Fatalf("second writer didn't wait for the first (%s)", waited)
	}
}
