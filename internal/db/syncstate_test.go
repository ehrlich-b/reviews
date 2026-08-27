package db

import (
	"database/sql"
	"errors"
	"sort"
	"testing"
)

// TestSyncStateSetSyncStateListRoundTrip: SetSyncState upserts a sync_state
// row per repo; ListSyncedRepos returns one entry per repo. The query has no
// ORDER BY, so the results are compared as a sorted copy, not a slice-order
// assertion.
func TestSyncStateSetSyncStateListRoundTrip(t *testing.T) {
	s := testStore(t)

	for _, repo := range []string{"slidehq/cloud", "slidehq/api", "slidehq/web"} {
		if err := s.SetSyncState(repo, "2026-01-01T00:00:00Z"); err != nil {
			t.Fatalf("SetSyncState(%s): %v", repo, err)
		}
	}

	got, err := s.ListSyncedRepos()
	if err != nil {
		t.Fatalf("ListSyncedRepos: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("ListSyncedRepos returned %d repos, want 3: %v", len(got), got)
	}

	sorted := append([]string(nil), got...)
	sort.Strings(sorted)
	want := []string{"slidehq/api", "slidehq/cloud", "slidehq/web"}
	for i := range want {
		if sorted[i] != want[i] {
			t.Fatalf("repos = %v, want set %v", sorted, want)
		}
	}
}

// TestSyncStateSetSyncStateOverwriteLatest: re-SetSyncState for the same repo
// must replace the row (still one entry in ListSyncedRepos) and the latest
// timestamp wins — confirmed via GetSyncInfo's lastSync rather than a second
// ListSyncedRepos read.
func TestSyncStateSetSyncStateOverwriteLatest(t *testing.T) {
	s := testStore(t)
	repo := "slidehq/cloud"

	if err := s.SetSyncState(repo, "2026-01-01T10:00:00Z"); err != nil {
		t.Fatalf("SetSyncState(first): %v", err)
	}
	if err := s.SetSyncState(repo, "2026-01-02T10:00:00Z"); err != nil {
		t.Fatalf("SetSyncState(second): %v", err)
	}

	repos, err := s.ListSyncedRepos()
	if err != nil {
		t.Fatalf("ListSyncedRepos: %v", err)
	}
	if len(repos) != 1 || repos[0] != repo {
		t.Fatalf("repos = %v, want exactly [%s]", repos, repo)
	}

	_, _, lastSync, err := s.GetSyncInfo()
	if err != nil {
		t.Fatalf("GetSyncInfo: %v", err)
	}
	if lastSync != "2026-01-02T10:00:00Z" {
		t.Fatalf("lastSync = %q, want the later timestamp %q", lastSync, "2026-01-02T10:00:00Z")
	}
}

// TestSyncStateDeleteSyncState: DeleteSyncState removes only the named repo;
// deleting a repo that was never synced is not an error.
func TestSyncStateDeleteSyncState(t *testing.T) {
	s := testStore(t)

	for _, repo := range []string{"slidehq/cloud", "slidehq/api"} {
		if err := s.SetSyncState(repo, "2026-01-01T00:00:00Z"); err != nil {
			t.Fatalf("SetSyncState(%s): %v", repo, err)
		}
	}

	if err := s.DeleteSyncState("slidehq/cloud"); err != nil {
		t.Fatalf("DeleteSyncState(cloud): %v", err)
	}

	got, err := s.ListSyncedRepos()
	if err != nil {
		t.Fatalf("ListSyncedRepos: %v", err)
	}
	if len(got) != 1 || got[0] != "slidehq/api" {
		t.Fatalf("repos = %v, want only slidehq/api", got)
	}

	if err := s.DeleteSyncState("never/synced"); err != nil {
		t.Fatalf("DeleteSyncState(absent) must not error, got: %v", err)
	}
}

// TestSyncStateConfigRoundTrip: SetConfig upserts on key. GetConfig returns
// the stored value, and a second SetConfig for the same key overwrites it.
// Unlike GetLastNag, GetConfig does NOT treat a missing key as "absence is
// normal": it returns sql.ErrNoRows. That asymmetry is asserted via
// errors.Is so we pin the actual behavior rather than just "an error".
func TestSyncStateConfigRoundTrip(t *testing.T) {
	s := testStore(t)

	if err := s.SetConfig("wip_threshold_h", "48"); err != nil {
		t.Fatalf("SetConfig(first): %v", err)
	}
	got, err := s.GetConfig("wip_threshold_h")
	if err != nil {
		t.Fatalf("GetConfig(first): %v", err)
	}
	if got != "48" {
		t.Fatalf("GetConfig = %q, want %q", got, "48")
	}

	if err := s.SetConfig("wip_threshold_h", "72"); err != nil {
		t.Fatalf("SetConfig(second): %v", err)
	}
	got, err = s.GetConfig("wip_threshold_h")
	if err != nil {
		t.Fatalf("GetConfig(second): %v", err)
	}
	if got != "72" {
		t.Fatalf("GetConfig after overwrite = %q, want %q", got, "72")
	}

	_, err = s.GetConfig("never_set")
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("GetConfig(missing) err = %v, want sql.ErrNoRows", err)
	}
}

// TestSyncStateGetLastNagMissingKeyNoError: the direct sibling of GetConfig's
// not-found behavior, with the OPPOSITE semantics — a missing nag key returns
// ("", nil) with no error, the "absence is normal" pattern.
func TestSyncStateGetLastNagMissingKeyNoError(t *testing.T) {
	s := testStore(t)

	got, err := s.GetLastNag("never/nagged#1")
	if err != nil {
		t.Fatalf("GetLastNag(missing) err = %v, want nil", err)
	}
	if got != "" {
		t.Fatalf("GetLastNag(missing) = %q, want empty string", got)
	}
}

// TestSyncStateLastNagRoundTrip: SetLastNag upserts on pr_key; re-Setting the
// same key overwrites nagged_at instead of adding a second row.
func TestSyncStateLastNagRoundTrip(t *testing.T) {
	s := testStore(t)
	prKey := "slidehq/cloud#42"

	if err := s.SetLastNag(prKey, "2026-01-01T09:00:00Z"); err != nil {
		t.Fatalf("SetLastNag(first): %v", err)
	}
	got, err := s.GetLastNag(prKey)
	if err != nil {
		t.Fatalf("GetLastNag(first): %v", err)
	}
	if got != "2026-01-01T09:00:00Z" {
		t.Fatalf("GetLastNag = %q, want %q", got, "2026-01-01T09:00:00Z")
	}

	if err := s.SetLastNag(prKey, "2026-01-02T09:00:00Z"); err != nil {
		t.Fatalf("SetLastNag(second): %v", err)
	}
	got, err = s.GetLastNag(prKey)
	if err != nil {
		t.Fatalf("GetLastNag(second): %v", err)
	}
	if got != "2026-01-02T09:00:00Z" {
		t.Fatalf("GetLastNag after overwrite = %q, want %q", got, "2026-01-02T09:00:00Z")
	}

	var count int
	if err := s.DB().QueryRow("SELECT COUNT(*) FROM nag_log WHERE pr_key = ?", prKey).Scan(&count); err != nil {
		t.Fatalf("count nag_log rows: %v", err)
	}
	if count != 1 {
		t.Fatalf("nag_log has %d rows for %s, want 1", count, prKey)
	}
}

// TestSyncStatePruneNagLogMatrix pins down the three-way survival matrix:
//   - an author:-prefixed key survives unconditionally (built as
//     "author:<username>" by internal/server/server.go's nagLoop) even with
//     no matching PR anywhere;
//   - a repo#number key survives only if a pull_requests row exists with the
//     same repo and number;
//   - a repo#number key with no matching pull_requests row is deleted.
func TestSyncStatePruneNagLogMatrix(t *testing.T) {
	s := testStore(t)

	mustUpsert(t, s, basePR("slidehq/cloud", 42))

	keys := map[string]string{
		"author:someuser":   "2026-01-01T08:00:00Z", // orphan author key: must survive
		"slidehq/cloud#42":  "2026-01-01T09:00:00Z", // matched PR: must survive
		"slidehq/cloud#999": "2026-01-01T10:00:00Z", // no matching PR: must be pruned
		"slidehq/other#1":   "2026-01-01T11:00:00Z", // no matching PR (repo absent): must be pruned
	}
	for key, naggedAt := range keys {
		if err := s.SetLastNag(key, naggedAt); err != nil {
			t.Fatalf("SetLastNag(%s): %v", key, err)
		}
	}

	if err := s.PruneNagLog(); err != nil {
		t.Fatalf("PruneNagLog: %v", err)
	}

	wantSurvive := []string{"author:someuser", "slidehq/cloud#42"}
	for _, key := range wantSurvive {
		if got, err := s.GetLastNag(key); err != nil || got != keys[key] {
			t.Fatalf("after prune, GetLastNag(%s) = (%q, %v), want (%q, nil)", key, got, err, keys[key])
		}
	}
	for _, key := range []string{"slidehq/cloud#999", "slidehq/other#1"} {
		if got, err := s.GetLastNag(key); err != nil || got != "" {
			t.Fatalf("after prune, GetLastNag(%s) = (%q, %v), want (\"\", nil)", key, got, err)
		}
	}
}

// TestSyncStateGetSyncInfoEmpty: on a fresh database there are no synced
// repos and no PRs, and lastSync is "" (the sql.NullString invalid case) —
// not an error.
func TestSyncStateGetSyncInfoEmpty(t *testing.T) {
	s := testStore(t)

	repoCount, prCount, lastSync, err := s.GetSyncInfo()
	if err != nil {
		t.Fatalf("GetSyncInfo(empty): %v", err)
	}
	if repoCount != 0 || prCount != 0 || lastSync != "" {
		t.Fatalf("GetSyncInfo(empty) = (%d, %d, %q), want (0, 0, \"\")", repoCount, prCount, lastSync)
	}
}

// TestSyncStateGetSyncInfoPopulated: repoCount is COUNT(*) over sync_state,
// prCount is COUNT(*) over pull_requests, and lastSync is MAX(last_sync) over
// sync_state — the LATER of the two repo timestamps. RFC3339 strings are used
// so lexicographic string comparison and chronological order agree, which is
// what SQLite's MAX uses on TEXT columns.
func TestSyncStateGetSyncInfoPopulated(t *testing.T) {
	s := testStore(t)

	mustUpsert(t, s, basePR("slidehq/cloud", 1))
	mustUpsert(t, s, basePR("slidehq/cloud", 2))
	mustUpsert(t, s, basePR("slidehq/api", 1))

	if err := s.SetSyncState("slidehq/cloud", "2026-03-01T00:00:00Z"); err != nil {
		t.Fatalf("SetSyncState(cloud): %v", err)
	}
	if err := s.SetSyncState("slidehq/api", "2026-03-02T00:00:00Z"); err != nil {
		t.Fatalf("SetSyncState(api): %v", err)
	}

	repoCount, prCount, lastSync, err := s.GetSyncInfo()
	if err != nil {
		t.Fatalf("GetSyncInfo: %v", err)
	}
	if repoCount != 2 {
		t.Errorf("repoCount = %d, want 2", repoCount)
	}
	if prCount != 3 {
		t.Errorf("prCount = %d, want 3", prCount)
	}
	if lastSync != "2026-03-02T00:00:00Z" {
		t.Errorf("lastSync = %q, want the later timestamp %q", lastSync, "2026-03-02T00:00:00Z")
	}
}
