package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
)

// kickServer serves a copy of the sample's results with both tokens, at a fixed time that tests can move.
func kickServer(t *testing.T) (*Server, *db.Store, string, *time.Time) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "results")
	copyTree(t, filepath.Join(sampleDir, "results"), dir)
	srv, store := setsServer(t, dir, "tok")
	srv.kickToken = "kick-tok"
	at := time.Date(2026, 1, 12, 17, 0, 0, 0, time.UTC)
	srv.clock = func() time.Time { return at }
	return srv, store, dir, &at
}

func copyTree(t *testing.T, from, to string) {
	t.Helper()
	err := filepath.Walk(from, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(from, p)
		dst := filepath.Join(to, rel)
		if info.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(link, dst)
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(dst, raw, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func postKick(srv *Server, path, token, body string) (int, map[string]any) {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	var out map[string]any
	json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func kickIt(t *testing.T, srv *Server, path string, want int) map[string]any {
	t.Helper()
	code, out := postKick(srv, path, "kick-tok", `{"by":"alice"}`)
	if code != want {
		t.Fatalf("POST %s: %d, want %d: %v", path, code, want, out)
	}
	return out
}

// writeStopped is the file of a scheduler that was switched off for good.
func writeStopped(t *testing.T, dir string) {
	t.Helper()
	raw := `{"updated_at": "1970-01-01T00:00:00Z", "enabled": false, "stopped": true, "sets": {}}`
	if err := os.WriteFile(filepath.Join(dir, "queue.json"), []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeQueue(t *testing.T, dir string, at time.Time, enabled bool, sets map[string]map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"updated_at": at, "enabled": enabled, "sets": sets})
	if err := os.WriteFile(filepath.Join(dir, "queue.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

// inQueue is a set's entry in GET /api/sets.
func inQueue(t *testing.T, srv *Server, id string) map[string]any {
	t.Helper()
	for _, s := range getJSON(t, srv, "/api/sets", 200)["sets"].([]any) {
		if s.(map[string]any)["id"] == id {
			return s.(map[string]any)
		}
	}
	t.Fatalf("set %s is not in the queue", id)
	return nil
}

func next(doc map[string]any) map[string]any { return doc["next"].(map[string]any) }

func push(t *testing.T, store *db.Store, repo string, number int, head string) {
	t.Helper()
	res, err := store.DB().Exec(`UPDATE pull_requests SET head_sha = ? WHERE repo = ? AND number = ?`, head, repo, number)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("no PR %s#%d", repo, number)
	}
}

func TestKickTokens(t *testing.T) {
	srv, store, _, _ := kickServer(t)
	for _, path := range []string{"/api/sets/web-21/kick", "/api/prs/acme/web/21/kick"} {
		for token, want := range map[string]int{"": 401, "nope": 401, "tok": 403} {
			if code, _ := postKick(srv, path, token, `{"by":"alice"}`); code != want {
				t.Errorf("%s with %q: %d, want %d", path, token, code, want)
			}
		}
	}
	if rec := getAuth(t, srv, "/api/sets", "Bearer kick-tok"); rec.Code != 401 {
		t.Errorf("the kick token reads: %d", rec.Code)
	}
	if kicks, _ := store.Kicks(time.Time{}); len(kicks) != 0 {
		t.Errorf("a refused kick was stored: %v", kicks)
	}
	srv.kickToken = ""
	if code, _ := postKick(srv, "/api/sets/web-21/kick", "tok", `{"by":"alice"}`); code != 404 {
		t.Errorf("without a kick token: %d, want 404", code)
	}
}

func TestOneTokenForBothTakesNoKicks(t *testing.T) {
	_, store, dir, _ := kickServer(t)
	srv := New(store, nil, []string{"acme"}, Config{ChunkResultsDir: dir, ResultsAPIToken: "tok", ResultsKickToken: " tok\n"})
	if code, _ := postKick(srv, "/api/sets/web-21/kick", "tok", `{"by":"alice"}`); code != 404 {
		t.Errorf("%d, want 404", code)
	}
}

func TestKickNeedsAName(t *testing.T) {
	srv, _, _, _ := kickServer(t)
	for _, body := range []string{"", "{}", `{"by":" "}`, `{"by":7}`, `{"by":"a\nb"}`, `{"by":"` + strings.Repeat("a", 5000) + `"}`} {
		if code, _ := postKick(srv, "/api/sets/web-21/kick", "kick-tok", body); code != 400 {
			t.Errorf("%.40s: %d, want 400", body, code)
		}
	}
}

func TestKickLifecycle(t *testing.T) {
	srv, store, dir, at := kickServer(t)
	// The sample's web-21 has no review, and no scheduler wrote a file.
	set := inQueue(t, srv, "web-21")
	if next(set)["state"] != "none" || next(set)["reason"] != "unknown" {
		t.Fatalf("before: %v", next(set))
	}
	out := kickIt(t, srv, "/api/prs/acme/web/21/kick", 202)
	if next(out)["state"] != "pending" || next(out)["reason"] != "unknown" || next(out)["kicked_at"] != "2026-01-12T17:00:00Z" {
		t.Fatalf("kicked: %v", next(out))
	}
	*at = at.Add(time.Minute)
	again := kickIt(t, srv, "/api/sets/web-21/kick", 202)
	if next(again)["kicked_at"] != "2026-01-12T17:00:00Z" {
		t.Errorf("a second kick moved the first: %v", next(again))
	}
	if set = inQueue(t, srv, "web-21"); set["review"].(map[string]any)["status"] != "pending" {
		t.Errorf("review is %v, want pending", set["review"])
	}
	miss := getJSON(t, srv, "/api/sets/web-21", 404)
	if miss["status"] != "pending" || next(miss)["state"] != "pending" {
		t.Errorf("the result's 404: %v", miss)
	}

	// A push doesn't lose it.
	push(t, store, "acme/web", 21, strings.Repeat("b", 40))
	set = inQueue(t, srv, "web-21")
	if next(set)["kicked_at"] != "2026-01-12T17:00:00Z" {
		t.Errorf("after a push: %v", next(set))
	}
	rev := set["revision"].(string)

	// A run takes it. Kicking now answers with the run and stores nothing.
	writeQueue(t, dir, *at, true, map[string]map[string]any{"web-21": {"revision": rev, "state": "running",
		"kicked_at": "2026-01-12T17:00:00.000Z", "kicks_used": []string{"2026-01-12T17:00:00.000Z"}}})
	if out = kickIt(t, srv, "/api/sets/web-21/kick", 202); next(out)["state"] != "running" {
		t.Errorf("while running: %v", next(out))
	}
	if kicks, _ := store.Kicks(time.Time{}); len(kicks) != 1 || !kicks[0].Used {
		t.Errorf("stored: %+v, want one kick, taken", kicks)
	}

	// It stays taken when the file is lost.
	os.Remove(filepath.Join(dir, "queue.json"))
	if n := next(inQueue(t, srv, "web-21")); n["kicked_at"] != nil || n["state"] != "none" {
		t.Errorf("a taken kick came back: %v", n)
	}
}

func TestAKickDuringARunOnOlderCommitsIsKept(t *testing.T) {
	srv, _, dir, at := kickServer(t)
	writeQueue(t, dir, *at, true, map[string]map[string]any{"web-21": {"revision": "000000000000", "state": "running",
		"kicked_at": "2026-01-12T16:50:00.000Z", "kicks_used": []string{"2026-01-12T16:50:00.000Z"}}})
	out := kickIt(t, srv, "/api/sets/web-21/kick", 202)
	if next(out)["state"] != "pending" || next(out)["kicked_at"] != "2026-01-12T17:00:00Z" {
		t.Errorf("%v", next(out))
	}
}

func TestACurrentReviewIsNotKicked(t *testing.T) {
	srv, store, _, _ := kickServer(t)
	out := kickIt(t, srv, "/api/sets/api-52/kick", 200)
	if next(out)["state"] != "none" || out["review"].(map[string]any)["status"] != "done" {
		t.Errorf("%v", out)
	}
	if kicks, _ := store.Kicks(time.Time{}); len(kicks) != 0 {
		t.Errorf("stored %v", kicks)
	}
	// A stale one is: the old review stays up, with a new one to come.
	kickIt(t, srv, "/api/sets/ABC-123/kick", 202)
	doc := getJSON(t, srv, "/api/sets/ABC-123", 200)
	if doc["stale"] != true || next(doc)["state"] != "pending" {
		t.Errorf("stale %v, next %v", doc["stale"], next(doc))
	}
	if md := getAuth(t, srv, "/api/sets/ABC-123?format=md", "Bearer tok").Body.String(); !strings.Contains(md, "A newer review is pending") {
		t.Errorf("the Markdown doesn't say so: %.600s", md)
	}
}

func TestKickWhatIsNotPosted(t *testing.T) {
	srv, _, _, _ := kickServer(t)
	for _, path := range []string{"/api/sets/NOPE-1/kick", "/api/prs/acme/web/999/kick"} {
		if out := kickIt(t, srv, path, 404); !strings.Contains(out["error"].(string), "review channel") {
			t.Errorf("%s: %v", path, out)
		}
	}
}

func TestKickLimit(t *testing.T) {
	srv, store, dir, at := kickServer(t)
	for i := 1; i <= 3; i++ {
		kickIt(t, srv, "/api/sets/web-21/kick", 202)
		rev := inQueue(t, srv, "web-21")["revision"]
		writeQueue(t, dir, *at, true, map[string]map[string]any{"web-21": {"revision": rev, "state": "none", "reason": nil, "kicks_used": []any{*at}}})
		inQueue(t, srv, "web-21")
		*at = at.Add(time.Minute)
		push(t, store, "acme/web", 21, strings.Repeat(string(rune('a'+i)), 40)) // new commits don't start the count again
	}
	out := kickIt(t, srv, "/api/sets/web-21/kick", 429)
	if next(out)["kicked_at"] != nil {
		t.Errorf("%v", next(out))
	}
	kickIt(t, srv, "/api/sets/ABC-123/kick", 202) // another set has its own
	*at = time.Date(2026, 1, 13, 0, 0, 0, 0, time.UTC)
	kickIt(t, srv, "/api/sets/web-21/kick", 202)
}

func TestKicksAtOnceStoreOne(t *testing.T) {
	srv, store, _, _ := kickServer(t)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			postKick(srv, "/api/sets/web-21/kick", "kick-tok", `{"by":"alice"}`)
		}()
	}
	wg.Wait()
	if kicks, _ := store.Kicks(time.Time{}); len(kicks) != 1 || kicks[0].By != "alice" || kicks[0].PRs[0] != "acme/web#21" {
		t.Errorf("%+v", kicks)
	}
}

func TestSetsByTicket(t *testing.T) {
	srv, _, _, _ := kickServer(t)
	for q, want := range map[string]int{"?ticket=ABC-123": 1, "?ticket=abc-123": 1, "?ticket=ABC-12": 0, "?ticket=": 0, "": 4} {
		if got := len(getJSON(t, srv, "/api/sets"+q, 200)["sets"].([]any)); got != want {
			t.Errorf("%q: %d sets, want %d", q, got, want)
		}
	}
}

func TestOffKeepsTheKick(t *testing.T) {
	srv, _, dir, at := kickServer(t)
	writeQueue(t, dir, *at, false, nil)
	if n := next(inQueue(t, srv, "web-21")); n["state"] != "none" || n["reason"] != "off" {
		t.Errorf("off: %v", n)
	}
	if n := next(kickIt(t, srv, "/api/sets/web-21/kick", 202)); n["state"] != "pending" || n["reason"] != "off" {
		t.Errorf("off and kicked: %v", n)
	}
}

// A kick waits (budget, off) and the set's review becomes current without a run: a push is undone, or the PR that moved merges.
// The next push, days later, isn't a kicked one.
func TestKickEndsWhenTheReviewIsCurrentAgain(t *testing.T) {
	srv, store, _, at := kickServer(t)
	push(t, store, "acme/api", 52, strings.Repeat("a", 40))
	kickIt(t, srv, "/api/sets/api-52/kick", 202)
	push(t, store, "acme/api", 52, "8f8b1e4cf64f8d51663162743ba288cee5c8ffdf")
	inQueue(t, srv, "api-52")
	*at = at.Add(72 * time.Hour)
	push(t, store, "acme/api", 52, strings.Repeat("c", 40))
	if n := next(inQueue(t, srv, "api-52")); n["kicked_at"] != nil {
		t.Errorf("a push nobody kicked is served as kicked: %v", n)
	}
}

// Two kicked sets became one. Only the kick a run took is over.
func TestAnOlderKickIsKeptWhenANewerOneWasUsed(t *testing.T) {
	srv, _, dir, at := kickServer(t)
	rev := inQueue(t, srv, "web-21")["revision"]
	kickIt(t, srv, "/api/sets/web-21/kick", 202)
	used := at.Add(5 * time.Minute)
	*at = at.Add(10 * time.Minute)
	writeQueue(t, dir, *at, true, map[string]map[string]any{"web-21": {"revision": rev, "state": "none", "reason": "off", "kicks_used": []time.Time{used}}})
	if n := next(inQueue(t, srv, "web-21")); n["kicked_at"] == nil || n["state"] != "pending" {
		t.Errorf("the older kick is lost: %v", n)
	}
}

// A run that was killed outright leaves "running" behind, and nothing else is coming.
func TestRunningEndsWhenNoRunTakesThatLong(t *testing.T) {
	srv, _, dir, at := kickServer(t)
	rev := inQueue(t, srv, "web-21")["revision"].(string)
	started := at.UTC().Format(time.RFC3339)
	run := filepath.Join(dir, "sets", "web-21", rev)
	if err := os.MkdirAll(run, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(run, "status.json"), []byte(`{"status":"running","started_at":"`+started+`","finished_at":null,"error":null}`), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		after time.Duration
		want  string
	}{{time.Hour, "running"}, {5 * time.Hour, "failed"}} {
		now := at.Add(c.after)
		srv.clock = func() time.Time { return now }
		writeQueue(t, dir, now, true, map[string]map[string]any{"web-21": {"revision": rev, "state": "none", "reason": "off"}})
		if got := inQueue(t, srv, "web-21")["review"].(map[string]any)["status"]; got != c.want {
			t.Errorf("after %s: status %v, want %s", c.after, got, c.want)
		}
	}
}

// Switched off for good, nothing writes the file again: it still says off, and a kick is kept.
func TestStoppedIsOffForAsLongAsTheFileSaysSo(t *testing.T) {
	srv, _, dir, at := kickServer(t)
	writeStopped(t, dir)
	*at = at.Add(48 * time.Hour)
	if n := next(inQueue(t, srv, "web-21")); n["state"] != "none" || n["reason"] != "off" {
		t.Errorf("next %v, want none, off", n)
	}
	if n := next(kickIt(t, srv, "/api/sets/web-21/kick", 202)); n["state"] != "pending" || n["reason"] != "off" || n["kicked_at"] == nil {
		t.Errorf("kicked: %v, want pending, off", n)
	}
}
