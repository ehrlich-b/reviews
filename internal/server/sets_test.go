package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/chunk"
	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/sample"
	"github.com/ehrlich-b/reviews/internal/sets"
	reviewsync "github.com/ehrlich-b/reviews/internal/sync"
)

const sampleDir = "../../testdata/sample"

// setsServer serves the sample's PRs over results with the token "tok".
func setsServer(t testing.TB, results, token string) (*Server, *db.Store) {
	t.Helper()
	store, err := db.Open(filepath.Join(t.TempDir(), "reviews.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := sample.Load(store, filepath.Join(sampleDir, "prs.json")); err != nil {
		t.Fatal(err)
	}
	return New(store, nil, []string{"acme"}, Config{ChunkResultsDir: results, ResultsAPIToken: token,
		RiskTiersPath: filepath.Join(sampleDir, "tiers.json")}), store
}

func getAuth(t testing.TB, srv *Server, path, auth string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func getJSON(t testing.TB, srv *Server, path string, want int) map[string]any {
	t.Helper()
	rec := getAuth(t, srv, path, "Bearer tok")
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != want {
		t.Fatalf("GET %s: %d, want %d: %.300s", path, rec.Code, want, rec.Body.String())
	}
	return body
}

var resultRoutes = []string{"/api/sets", "/api/sets/ABC-123", "/api/prs/acme/web/17/review"}

func TestResultsToken(t *testing.T) {
	results := filepath.Join(sampleDir, "results")
	srv, _ := setsServer(t, results, "tok")
	for _, p := range resultRoutes {
		for auth, want := range map[string]int{"Bearer tok": 200, "bearer tok": 200, "": 401, "Bearer": 401, "Bearer ": 401, "Bearer to": 401,
			"Bearer tokk": 401, "Basic tok": 401, "tok": 401} {
			rec := getAuth(t, srv, p, auth)
			if rec.Code != want {
				t.Errorf("GET %s with %q: %d, want %d", p, auth, rec.Code, want)
			}
			if want == 401 && strings.Contains(rec.Body.String(), "ABC-123") {
				t.Errorf("GET %s with %q leaked: %s", p, auth, rec.Body)
			}
		}
	}
	for what, srv := range map[string]*Server{
		"no token":       first(setsServer(t, results, "")),
		"a blank token":  first(setsServer(t, results, "  ")),
		"no results dir": first(setsServer(t, "", "tok")),
	} {
		for _, p := range resultRoutes {
			for _, auth := range []string{"Bearer tok", "Bearer ", "Bearer"} {
				if rec := getAuth(t, srv, p, auth); rec.Code != 404 && !(what == "no results dir" && auth != "Bearer tok") {
					t.Errorf("%s: GET %s with %q: %d, want 404", what, p, auth, rec.Code)
				}
			}
		}
	}
}

func first(s *Server, _ *db.Store) *Server { return s }

func TestSetsRoutes(t *testing.T) {
	srv, store := setsServer(t, filepath.Join(sampleDir, "results"), "tok")
	byID := map[string]map[string]any{}
	for _, s := range getJSON(t, srv, "/api/sets", 200)["sets"].([]any) {
		s := s.(map[string]any)
		byID[s["id"].(string)] = s
	}
	review := func(id string) map[string]any { return byID[id]["review"].(map[string]any) }
	if len(byID) != 4 {
		t.Fatalf("sets: %v", byID)
	}
	if r := review("ABC-123"); r["status"] != "done" || r["stale"] != true || r["verdict"] != "request_changes" {
		t.Errorf("ABC-123: %v", r)
	}
	if r := review("api-52"); r["status"] != "done" || r["stale"] != false {
		t.Errorf("api-52: %v", r)
	}
	if r := review("ABC-130"); r["status"] != "running" || r["verdict"] != nil {
		t.Errorf("ABC-130: %v", r)
	}
	if r := review("web-21"); r["status"] != "none" || r["revision"] != nil {
		t.Errorf("web-21: %v", r)
	}
	if c := byID["ABC-123"]["context"].([]any); len(c) != 1 || c[0].(map[string]any)["repo"] != "acme/cli" {
		t.Errorf("context: %v", c)
	}
	if tier := byID["ABC-123"]["targets"].([]any)[0].(map[string]any)["tier"]; tier != "high" {
		t.Errorf("tier %v", tier)
	}

	doc := getJSON(t, srv, "/api/sets/ABC-123", 200)
	if doc["stale"] != true || doc["current_revision"] != byID["ABC-123"]["revision"] || len(doc["prs"].([]any)) != 3 || len(doc["chunks"].([]any)) != 10 {
		t.Errorf("ABC-123: stale %v, current %v", doc["stale"], doc["current_revision"])
	}
	stale := 0
	for _, p := range doc["prs"].([]any) {
		if p.(map[string]any)["stale"] == true {
			stale++
		}
	}
	if stale != 1 {
		t.Errorf("%d stale PRs, want only acme/web#17", stale)
	}
	one := getJSON(t, srv, "/api/prs/ACME/Web/17/review", 200)
	if one["set_id"] != "ABC-123" || len(one["prs"].([]any)) != 1 || len(one["chunks"].([]any)) != 2 || len(one["findings"].([]any)) != 1 {
		t.Errorf("one PR: %v", one)
	}
	for path, status := range map[string]string{
		"/api/sets/ABC-130": "running", "/api/sets/web-21": "none", "/api/sets/nope": "none",
		"/api/prs/acme/api/45/review": "running", "/api/prs/acme/cli/5/review": "done", "/api/prs/acme/api/999/review": "none",
	} {
		if b := getJSON(t, srv, path, 404); b["status"] != status || b["error"] == "" {
			t.Errorf("GET %s: %v, want status %s", path, b, status)
		}
	}
	getJSON(t, srv, "/api/sets/ABC-123?format=xml", 400)
	rec := getAuth(t, srv, "/api/sets/ABC-123?format=md", "Bearer tok")
	if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/markdown") || !strings.Contains(rec.Body.String(), "## Chunks a person should read (4 of 10)") {
		t.Errorf("markdown: %d %s", rec.Code, rec.Body)
	}

	// web#17, which got a commit after the review, merges: what is left was all reviewed at its current head, so the
	// review is current again, without web#17. Once every PR is gone the whole review is served, and web#17's last
	// commit still isn't in it.
	if err := store.PrunePRs("acme/web", []int{21, 22}); err != nil {
		t.Fatal(err)
	}
	if d := getJSON(t, srv, "/api/sets/ABC-123", 200); d["stale"] != false || d["current_revision"] == doc["current_revision"] ||
		len(d["prs"].([]any)) != 2 || len(d["prs_left"].([]any)) != 1 || d["prs_left"].([]any)[0].(map[string]any)["number"] != 17.0 {
		t.Errorf("after a merge: %v %v %v", d["stale"], d["current_revision"], d["prs_left"])
	}
	if one := getJSON(t, srv, "/api/prs/acme/web/17/review", 200); one["set_id"] != "ABC-123" || one["stale"] != true || len(one["findings"].([]any)) != 1 {
		t.Errorf("the merged PR's own review: %v", one)
	}
	for _, repo := range []string{"acme/api", "acme/docs", "acme/cli"} {
		store.PrunePRs(repo, nil)
	}
	if d := getJSON(t, srv, "/api/sets/ABC-123", 200); d["stale"] != true || d["current_revision"] != nil || len(d["prs"].([]any)) != 3 {
		t.Errorf("after the last merge: %v %v", d["stale"], d["current_revision"])
	}
}

func TestResultsRoutesPaths(t *testing.T) {
	results := t.TempDir()
	srv, _ := setsServer(t, results, "tok")
	os.WriteFile(filepath.Join(results, "status.json"), []byte(`{"status":"done"}`), 0o644)
	os.WriteFile(filepath.Join(results, "review.json"), []byte(`{"summary":"secret"}`), 0o644)
	for _, p := range []string{"/api/sets/..", "/api/sets/%2e%2e", "/api/sets/..%2f..", "/api/sets/.hidden", "/api/sets/a%00b", "/api/sets/a%2fb",
		"/api/sets/" + strings.Repeat("a", 101), "/api/prs/acme/%2e%2e/7/review", "/api/prs/..%2f/api/7/review", "/api/prs/acme/api/07/review",
		"/api/prs/acme/api/1234567890/review"} {
		rec := getAuth(t, srv, p, "Bearer tok")
		if rec.Code == 200 || rec.Code >= 500 || strings.Contains(rec.Body.String(), "secret") {
			t.Errorf("GET %s: %d %s", p, rec.Code, rec.Body)
		}
	}
	// A tree that is gone is an error: "none" would have everything reviewed again.
	gone, _ := setsServer(t, filepath.Join(results, "gone"), "tok")
	getJSON(t, gone, "/api/sets", 500)
}

// A merge of the default branch moves the head without moving last_commit_at: the set settles when the sync saw it.
func TestSettledAtFollowsTheHead(t *testing.T) {
	srv, store := setsServer(t, t.TempDir(), "tok")
	settled := func() string {
		t.Helper()
		for _, s := range getJSON(t, srv, "/api/sets", 200)["sets"].([]any) {
			if s := s.(map[string]any); s["id"] == "web-21" {
				return s["settled_at"].(string)
			}
		}
		t.Fatal("no web-21")
		return ""
	}
	before := settled()
	prs, err := store.ListPRs()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range prs {
		if p.Repo != "acme/web" || p.Number != 21 {
			continue
		}
		p.SyncedAt = "2026-01-13T09:00:00Z"
		if err := store.UpsertPR(p); err != nil {
			t.Fatal(err)
		}
		if got := settled(); got != before {
			t.Errorf("a sync without a push moved settled_at from %s to %s", before, got)
		}
		head := headB
		p.HeadSHA, p.SyncedAt = &head, "2026-01-13T10:00:00Z"
		if err := store.UpsertPR(p); err != nil {
			t.Fatal(err)
		}
	}
	if got := settled(); got != "2026-01-13T10:00:00Z" {
		t.Errorf("after a push: settled_at %s", got)
	}
}

// The hand-kept list counts as posts from its start date on.
func TestSetsReadThePostedFile(t *testing.T) {
	srv, _ := setsServer(t, t.TempDir(), "tok")
	list := filepath.Join(t.TempDir(), "posted.txt")
	if err := os.WriteFile(list, []byte("acme/cli#5 2026-01-12T17:00:00Z\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv.posted = &postedGate{path: list, since: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	got := getJSON(t, srv, "/api/sets", 200)["sets"].([]any)
	for _, s := range got {
		if s := s.(map[string]any); s["id"] == "ABC-123" && len(s["targets"].([]any)) != 4 {
			t.Errorf("the listed PR isn't a target: %v", s["targets"])
		}
	}
	srv.posted.path = list + ".gone"
	srv.posted.at = nil
	getJSON(t, srv, "/api/sets", 500)
}

// addPR stores one open PR, posted or not.
func addPR(t *testing.T, store *db.Store, repo string, n int, title, head, base, sha string, posted bool) {
	t.Helper()
	at := "2026-01-12T17:00:00Z"
	row := &db.PullRequest{Repo: repo, Number: n, Title: title, Author: "bob", URL: "u", TriageBucket: "needs_review",
		CreatedAt: at, UpdatedAt: at, SyncedAt: at}
	if sha != "" {
		row.HeadSHA = &sha
	}
	if k := reviewsync.TicketKey(title); k != "" {
		row.TicketKey = &k
	}
	if err := store.UpsertPR(row); err != nil {
		t.Fatal(err)
	}
	ref := db.PRRefs{Repo: repo, Number: n, Head: head, Base: base, UpdatedAt: at}
	if base != "main" {
		ref.StackBase = base
	}
	if err := store.UpsertPRRefs([]db.PRRefs{ref}); err != nil {
		t.Fatal(err)
	}
	if posted {
		if err := store.RecordReviewsPosted([]db.ReviewsPosted{{Repo: repo, Number: n, Channel: "C1000001", FirstPostedAt: "2026-01-12T17:00:00.000000Z", TS: "1"}}, "", false); err != nil {
			t.Fatal(err)
		}
	}
}

// setOf is the queue's entry that has repo#number as a target.
func setOf(t *testing.T, srv *Server, repo string, n int) map[string]any {
	t.Helper()
	for _, s := range getJSON(t, srv, "/api/sets", 200)["sets"].([]any) {
		s := s.(map[string]any)
		for _, m := range s["targets"].([]any) {
			if m := m.(map[string]any); m["repo"] == repo && m["number"] == float64(n) {
				return s
			}
		}
	}
	t.Fatalf("no set for %s#%d", repo, n)
	return nil
}

const otherHead = "cccccccccccccccccccccccccccccccccccccccc"

// api#52 is reviewed and current. Nothing about it changes, only another PR appears.
func TestANewIDKeepsTheReview(t *testing.T) {
	for name, add := range map[string]func(*db.Store){
		"an unposted PR with a ticket is stacked on it": func(s *db.Store) {
			addPR(t, s, "acme/api", 60, "XYZ-9: follow up", "bob/next", "carol/429", otherHead, false)
		},
		"an unrelated set has ticket API-52": func(s *db.Store) {
			addPR(t, s, "acme/web", 61, "API-52: other work", "bob/other", "main", otherHead, true)
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv, store := setsServer(t, filepath.Join(sampleDir, "results"), "tok")
			before := setOf(t, srv, "acme/api", 52)
			add(store)
			after := setOf(t, srv, "acme/api", 52)
			st := after["review"].(map[string]any)["status"]
			code := getAuth(t, srv, "/api/prs/acme/api/52/review", "Bearer tok").Code
			if before["revision"] != after["revision"] {
				t.Fatal("revision moved")
			}
			if st != "done" || code != 200 {
				t.Errorf("same revision %v: id %v -> %v, status done -> %v, settled_at %v -> %v, PR review route 200 -> %d", after["revision"], before["id"], after["id"], st, before["settled_at"], after["settled_at"], code)
			}
		})
	}
}

func TestQueueOfAnUnreadableTree(t *testing.T) {
	dir := t.TempDir()
	os.Mkdir(filepath.Join(dir, "sets"), 0)
	srv, _ := setsServer(t, dir, "tok")
	rec := getAuth(t, srv, "/api/sets", "Bearer tok")
	if rec.Code != 500 {
		t.Errorf("sets/ can't be read: %d with %d sets failed", rec.Code, strings.Count(rec.Body.String(), `"status":"failed"`))
	}
}

// bigTree is 600 posted PRs in 200 sets, every set reviewed, one of them with 6,000 chunks.
func bigTree(b *testing.B) (*Server, string) {
	dir := b.TempDir()
	store, err := db.Open(filepath.Join(b.TempDir(), "reviews.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { store.Close() })
	at := "2026-01-12T15:00:00Z"
	var posted []db.ReviewsPosted
	members := map[string][]sets.Member{}
	for n := 1; n <= 600; n++ {
		repo, key, head := fmt.Sprintf("acme/r%d", n%12), fmt.Sprintf("ABC-%d", n%200+1), fmt.Sprintf("%040d", n)
		if err := store.UpsertPR(&db.PullRequest{Repo: repo, Number: n, Title: key + ": t", Author: "alice", URL: "u", TriageBucket: "needs_review",
			CreatedAt: at, UpdatedAt: at, SyncedAt: at, HeadSHA: &head, TicketKey: &key}); err != nil {
			b.Fatal(err)
		}
		posted = append(posted, db.ReviewsPosted{Repo: repo, Number: n, FirstPostedAt: "2026-01-12T15:00:00.000000Z", TS: "1", Channel: "C1000001"})
		members[key] = append(members[key], sets.Member{Repo: repo, Number: n, HeadSHA: head})
	}
	if err := store.RecordReviewsPosted(posted, "", false); err != nil {
		b.Fatal(err)
	}
	put := func(p string, v any) {
		raw, _ := json.Marshal(v)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, raw, 0o644); err != nil {
			b.Fatal(err)
		}
	}
	for key, ms := range members {
		d := filepath.Join(dir, "sets", key, sets.Revision(ms))
		put(filepath.Join(d, "status.json"), map[string]any{"status": "done", "started_at": at, "finished_at": at})
		put(filepath.Join(d, "review.json"), map[string]any{"summary": strings.Repeat("words ", 2000), "verdict": "approve"})
		if key != "ABC-1" {
			continue
		}
		var docs []chunk.Document
		var scores []map[string]any
		for _, m := range ms {
			doc := chunk.Document{Repo: m.Repo, Number: m.Number, HeadSHA: m.HeadSHA}
			for i := range 2000 {
				id := fmt.Sprintf("%040d", i)
				doc.Chunks = append(doc.Chunks, chunk.Chunk{ID: id, Path: fmt.Sprintf("dir/f%d.go", i/10), Kind: "func", New: &[2]int{i * 10, i*10 + 9}, Added: 10, Class: "review"})
				scores = append(scores, map[string]any{"repo": m.Repo, "number": m.Number, "chunk_id": id, "ordinal": 0, "risk": "low", "security": "low",
					"performance": "low", "design": "low", "needs_human": false, "why": "It renames a field."})
			}
			docs = append(docs, doc)
		}
		put(filepath.Join(d, "chunks.json"), map[string]any{"prs": docs, "high_paths": []any{}})
		put(filepath.Join(d, "scores.json"), map[string]any{"scores": scores})
	}
	return New(store, nil, []string{"acme"}, Config{ChunkResultsDir: dir, ResultsAPIToken: "tok"}), dir
}

func BenchmarkSets600PRs(b *testing.B) {
	srv, _ := bigTree(b)
	if n := len(getJSON(b, srv, "/api/sets", 200)["sets"].([]any)); n != 200 {
		b.Fatalf("%d sets", n)
	}
	for b.Loop() {
		getAuth(b, srv, "/api/sets", "Bearer tok")
	}
}

func BenchmarkReview6000Chunks(b *testing.B) {
	srv, _ := bigTree(b)
	if n := len(getJSON(b, srv, "/api/sets/ABC-1", 200)["chunks"].([]any)); n != 6000 {
		b.Fatalf("%d chunks", n)
	}
	for b.Loop() {
		getAuth(b, srv, "/api/sets/ABC-1", "Bearer tok")
	}
}
