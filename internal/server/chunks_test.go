package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ehrlich-b/reviews/internal/db"
)

func chunksServer(t *testing.T, results string) (*Server, *db.Store) {
	t.Helper()
	store, err := db.Open(filepath.Join(t.TempDir(), "reviews.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return New(store, nil, []string{"acme"}, Config{ChunkResultsDir: results}), store
}

func writeChunks(t *testing.T, results, owner, repo, number, body string) {
	t.Helper()
	dir := filepath.Join(results, owner, repo, number, "chunks")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "latest.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func getChunks(t *testing.T, srv *Server, path string) (int, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("GET %s: %d, not JSON: %q", path, rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("GET %s: Content-Type %q", path, ct)
	}
	return rec.Code, body
}

const headA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const headB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

func TestChunksRoute(t *testing.T) {
	results := t.TempDir()
	srv, store := chunksServer(t, results)
	writeChunks(t, results, "acme", "widgets", "7", `{"chunker_version":"1","head_sha":"`+headA+`","chunks":[],"error":null}`)

	// Not synced: no current head to compare with, so not stale.
	code, body := getChunks(t, srv, "/api/prs/acme/widgets/7/chunks")
	if code != http.StatusOK || body["stale"] != false || body["head_sha"] != headA || body["chunker_version"] != "1" ||
		body["synced_head_sha"] != nil {
		t.Fatalf("unknown PR: %d %v", code, body)
	}

	head := headA
	if err := store.UpsertPR(&db.PullRequest{Repo: "acme/widgets", Number: 7, Title: "t", Author: "alice", URL: "u",
		TriageBucket: "needs_review", CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z",
		SyncedAt: "2026-01-01T00:00:00Z", HeadSHA: &head}); err != nil {
		t.Fatal(err)
	}
	if code, body = getChunks(t, srv, "/api/prs/acme/widgets/7/chunks"); code != http.StatusOK || body["stale"] != false ||
		body["synced_head_sha"] != headA {
		t.Errorf("current head: %d %v", code, body)
	}
	head = headB
	if err := store.UpsertPR(&db.PullRequest{Repo: "acme/widgets", Number: 7, Title: "t", Author: "alice", URL: "u",
		TriageBucket: "needs_review", CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-02T00:00:00Z",
		SyncedAt: "2026-01-02T00:00:00Z", HeadSHA: &head}); err != nil {
		t.Fatal(err)
	}
	if code, body = getChunks(t, srv, "/api/prs/acme/widgets/7/chunks"); code != http.StatusOK || body["stale"] != true ||
		body["synced_head_sha"] != headB {
		t.Errorf("moved head: %d %v", code, body)
	}

	if code, _ = getChunks(t, srv, "/api/prs/acme/widgets/8/chunks"); code != http.StatusNotFound {
		t.Errorf("no chunks yet: %d", code)
	}
}

func TestChunksRouteValidation(t *testing.T) {
	results := t.TempDir()
	srv, _ := chunksServer(t, results)
	// A file the route must never reach through a crafted path.
	if err := os.WriteFile(filepath.Join(results, "latest.json"), []byte(`{"secret":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{
		"/api/prs/acme/..%2f..%2f/7/chunks",
		"/api/prs/acme/%2e%2e/7/chunks",
		"/api/prs/.hidden/widgets/7/chunks",
		"/api/prs/acme/wid%20gets/7/chunks",
		"/api/prs/acme/widgets/0/chunks",
		"/api/prs/acme/widgets/07/chunks",
		"/api/prs/acme/widgets/-1/chunks",
		"/api/prs/acme/widgets/abc/chunks",
		"/api/prs/acme/widgets/1234567890/chunks",
		"/api/prs/" + strings.Repeat("a", 101) + "/widgets/7/chunks",
	} {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusBadRequest && rec.Code != http.StatusNotFound {
			t.Errorf("GET %s: %d, want 400 or 404", p, rec.Code)
		}
		if strings.Contains(rec.Body.String(), "secret") {
			t.Errorf("GET %s reached a file outside the PR's directory", p)
		}
	}
	if code, _ := getChunks(t, srv, "/api/prs/acme/.../7/chunks"); code != http.StatusBadRequest {
		t.Errorf("a dotted repo name: %d", code)
	}
}

func TestChunksRouteUnsetIs404(t *testing.T) {
	srv, _ := chunksServer(t, "")
	if code, body := getChunks(t, srv, "/api/prs/acme/widgets/7/chunks"); code != http.StatusNotFound || body["error"] == nil {
		t.Errorf("CHUNK_RESULTS_DIR unset: %d %v", code, body)
	}
}

func TestChunksRouteRefusesBadFiles(t *testing.T) {
	results := t.TempDir()
	srv, _ := chunksServer(t, results)
	writeChunks(t, results, "acme", "widgets", "7", `not json`)
	if code, _ := getChunks(t, srv, "/api/prs/acme/widgets/7/chunks"); code != http.StatusInternalServerError {
		t.Errorf("unreadable document: %d", code)
	}
	// latest.json as a symlink to a file elsewhere is refused.
	outside := filepath.Join(t.TempDir(), "other.json")
	if err := os.WriteFile(outside, []byte(`{"head_sha":"x"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(results, "acme", "gadgets", "9", "chunks")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "latest.json")); err != nil {
		t.Fatal(err)
	}
	if code, _ := getChunks(t, srv, "/api/prs/acme/gadgets/9/chunks"); code != http.StatusInternalServerError {
		t.Errorf("symlinked latest.json: %d", code)
	}
}

// The runner fetches live and the sync lags: chunks of a head newer than the sync's read stale, and
// synced_head_sha lets a reader see the sync is the one behind.
func TestChunksRouteAheadOfSync(t *testing.T) {
	results := t.TempDir()
	srv, store := chunksServer(t, results)
	writeChunks(t, results, "acme", "widgets", "7", `{"chunker_version":"2","head_sha":"`+headB+`","chunks":[],"error":null}`)
	head := headA // the sync saw the older head
	if err := store.UpsertPR(&db.PullRequest{Repo: "acme/widgets", Number: 7, Title: "t", Author: "alice", URL: "u",
		TriageBucket: "needs_review", CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z",
		SyncedAt: "2026-01-01T00:00:00Z", HeadSHA: &head}); err != nil {
		t.Fatal(err)
	}
	code, body := getChunks(t, srv, "/api/prs/acme/widgets/7/chunks")
	if code != http.StatusOK || body["stale"] != true || body["head_sha"] != headB || body["synced_head_sha"] != headA {
		t.Errorf("chunks ahead of the sync: %d %v", code, body)
	}
}
