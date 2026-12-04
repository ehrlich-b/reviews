package sync

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/giteaapi"
	"github.com/ehrlich-b/reviews/internal/nag"
	"github.com/ehrlich-b/reviews/internal/stats"
)

// fakeGitea serves the bridge's mirror as it really reads: mirrored PRs by the bridge's login with "[#N]" titles and a
// "by @login" first line, GitHub activity as the bridge's comments with the login and time in the text.
type fakeGitea struct {
	mu     sync.Mutex
	routes map[string]string // path without query -> JSON
	hits   map[string]int
	fail   map[string]bool
}

func (f *fakeGitea) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "token t" {
		http.Error(w, `{"message":"Only signed in user is allowed to call APIs."}`, 403)
		return
	}
	p := strings.TrimPrefix(r.URL.Path, "/api/v1")
	f.hits[p]++
	if f.fail[p] {
		http.Error(w, "boom", 502)
		return
	}
	if r.URL.Query().Get("state") == "closed" {
		p += "?closed"
	}
	body, ok := f.routes[p]
	if !ok && strings.HasSuffix(p, "?closed") {
		body, ok = "[]", true
	}
	if !ok {
		http.Error(w, `{"message":"not found"}`, 404)
		return
	}
	if r.URL.Query().Get("page") != "" && r.URL.Query().Get("page") != "1" {
		body = "[]"
	}
	io.WriteString(w, body)
}

func mirrorBody(n int, login, facts string) string {
	b := "> Mirror of GitHub [catalog#" + itoa(n) + "](https://github.com/acme/catalog/pull/" + itoa(n) + ") by @" + login +
		" (`main` ← `x`). The branch and this description follow GitHub.\n>\n> Snapshot: s\n\nThe description."
	if facts != "" {
		b += "\n\n<!-- " + BridgeName + ":pr-facts " + facts + " -->"
	}
	return b
}

func writeFile(path string, b []byte) error { return os.WriteFile(path, b, 0o644) }

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func pullJSON(idx, n int, login, state, facts, head, updated string) map[string]any {
	return map[string]any{"id": 1000 + idx, "number": idx, "title": "[#" + itoa(n) + "] Fix the thing", "state": state,
		"body": mirrorBody(n, login, facts), "user": map[string]any{"login": BridgeName},
		"created_at": "2026-10-21T10:02:00Z", "updated_at": updated, "closed_at": nil,
		"head": map[string]any{"ref": "gh-pr/" + itoa(n), "sha": head}, "labels": []any{map[string]any{"name": "risk-tier-high"}},
		"additions": 93, "deletions": 19, "changed_files": 2}
}

func activity(id int64, idx, n int, key, header, text string) map[string]any {
	body := header + "\n\n"
	if text != "" {
		body += text + "\n\n"
	}
	body += "[View on GitHub](https://github.com/acme/catalog/pull/" + itoa(n) + ")\n\n<!-- " + BridgeName + ":github-activity:catalog:" + itoa(n) + ":" + key + " -->"
	return map[string]any{"id": id, "issue_url": "", "pull_request_url": "https://git.example/github/catalog/pulls/" + itoa(idx),
		"user": map[string]any{"login": BridgeName}, "body": body, "created_at": "2026-10-21T12:00:00Z"}
}

func setJSON(f *fakeGitea, path string, v any) {
	raw, _ := json.Marshal(v)
	f.routes[path] = string(raw)
}

func giteaSyncer(t *testing.T) (*Syncer, *db.Store, *fakeGitea) {
	t.Helper()
	f := &fakeGitea{routes: map[string]string{}, hits: map[string]int{}, fail: map[string]bool{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	store, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	s := New(giteaapi.NewClient(srv.URL, "t"), store, "github", "acme")
	s.SetHistoryRepos([]string{"acme/catalog"})
	setJSON(f, "/orgs/github/repos", []any{
		map[string]any{"id": 1, "name": "catalog"}, map[string]any{"id": 2, "name": "broken"},
		map[string]any{"id": 3, "name": "old", "archived": true}, map[string]any{"id": 4, "name": "pr-snapshots"}})
	f.routes["/repos/github/broken/pulls"] = "[]"
	f.fail["/repos/github/broken/pulls"] = true
	return s, store, f
}

const openFacts = `{"closed_at":null,"created_at":"2026-10-21T10:00:00Z","draft":false,"merged_at":null,"number":2410,"ready_at":"2026-10-21T10:00:00Z","state":"open","v":1}`

// One mirrored PR end to end: its GitHub number, real author and facts come from the mirror's text, its reviews
// from the bridge's comments (bots and the author's own left out at read time), and the dashboard row replaces
// the GitHub sync's stale one only for a repo whose fetch succeeded.
func TestGiteaSyncMirroredPR(t *testing.T) {
	s, store, f := giteaSyncer(t)
	for _, stale := range []string{"acme/catalog", "acme/broken"} {
		if err := store.UpsertPR(&db.PullRequest{Repo: stale, Number: 999, Title: "stale since 10/12", Author: "a", URL: "u",
			TriageBucket: "needs_review", CreatedAt: "2026-10-01T00:00:00Z", UpdatedAt: "2026-10-12T00:00:00Z", SyncedAt: "2026-10-12T00:00:00Z"}); err != nil {
			t.Fatal(err)
		}
	}
	setJSON(f, "/repos/github/catalog/pulls", []any{pullJSON(234, 2410, "Sable", "open", openFacts, "abc", "2026-10-21T13:00:00Z")})
	setJSON(f, "/repos/github/catalog/pulls/234", pullJSON(234, 2410, "Sable", "open", openFacts, "abc", "2026-10-21T13:00:00Z"))
	setJSON(f, "/repos/github/catalog/pulls/234/files", []any{
		map[string]any{"filename": "main.go", "additions": 90, "deletions": 19}, map[string]any{"filename": "go.sum", "additions": 3, "deletions": 0}})
	setJSON(f, "/repos/github/catalog/pulls/234/reviews", []any{})
	setJSON(f, "/repos/github/catalog/git/commits/abc", map[string]any{"commit": map[string]any{"committer": map[string]any{"date": "2026-10-21T09:59:00Z"}}})
	setJSON(f, "/repos/github/catalog/issues/comments", []any{
		activity(1, 234, 2410, "r501", "**@coderabbitai[bot]** reviewed on GitHub · 2026-10-21T10:05:00Z", "Walkthrough..."),
		activity(2, 234, 2410, "rc601", "**@carol** commented on `main.go:12` on GitHub · 2026-10-21T11:00:00Z", "nit"),
		activity(3, 234, 2410, "rc602", "**@carol** commented on `main.go:40` on GitHub · 2026-10-21T11:10:00Z", "why?"),
		activity(4, 234, 2410, "r502", "**@bob** approved on GitHub · 2026-10-21T12:00:00Z", ""),
		activity(5, 234, 2410, "c701", "**@Sable** commented on GitHub · 2026-10-21T12:30:00Z", "thanks"),
	})

	sum, err := s.Run(false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(sum.Truncated) != 1 || sum.Truncated[0] != "acme/broken" || sum.Total != 1 {
		t.Fatalf("summary = %+v", sum)
	}
	prs, _ := store.ListPRs()
	var catalog, broken int
	for _, p := range prs {
		switch {
		case p.Repo == "acme/catalog" && p.Number == 2410:
			catalog++
			if p.Author != "Sable" || p.Title != "Fix the thing" || p.URL != "https://github.com/acme/catalog/pull/2410" || p.TriageBucket != "approved" {
				t.Errorf("dashboard row = %+v", p)
			}
		case p.Repo == "acme/catalog":
			t.Errorf("stale row kept after a good fetch: %+v", p)
		case p.Repo == "acme/broken":
			broken++
		}
	}
	if catalog != 1 || broken != 1 {
		t.Fatalf("catalog %d broken %d: want the new row, and the failed repo's stale row kept", catalog, broken)
	}
	if fresh, _ := store.ListSyncedRepos(); len(fresh) != 1 || fresh[0] != "acme/catalog" {
		t.Fatalf("fresh repos = %v; the failed repo must stay stale for the nag's gate", fresh)
	}

	rows, _ := store.ListStatsPRs("2026-10-01T00:00:00Z", "2026-11-01T00:00:00Z")
	if len(rows) != 1 {
		t.Fatalf("stats rows = %+v", rows)
	}
	p := rows[0]
	if p.Number != 2410 || p.CreatedAt != "2026-10-21T10:00:00Z" || p.Draft == nil || *p.Draft || p.Lines != 112 || p.SizeLines != 109 || p.Tier != "high" {
		t.Fatalf("stats row = %+v", p)
	}
	got := map[string]db.StatsReview{}
	for _, r := range p.Reviews {
		got[r.Key] = r
	}
	if len(p.Reviews) != 3 || got["r501"].ReviewerKind != "bot" || got["r501"].Reviewer != "coderabbitai" ||
		got["r502"].State != "APPROVED" || got["r502"].Commented || got["rc601"].State != "COMMENTED" || got["rc601"].SubmittedAt != "2026-10-21T11:10:00Z" {
		t.Fatalf("reviews = %+v (want bot review, bare approval, carol's two inline comments as one review)", p.Reviews)
	}
	r := stats.Compute(rows, stats.Options{From: time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC), To: time.Date(2026, 10, 27, 0, 0, 0, 0, time.UTC),
		AsOf: time.Date(2026, 10, 27, 0, 0, 0, 0, time.UTC), HumanOnly: true})
	if len(r.FirstReview) != 1 || r.FirstReview[0] != 1+10.0/60 || r.People["bob"].ApprovalsNoComment != 1 {
		t.Fatalf("first review %v, bob %+v: want carol's inline review at 11:10, bob's bare approval", r.FirstReview, r.People["bob"])
	}

	// Second run: nothing moved, so no single GET, files or commit read; then the PR merges on GitHub and the
	// bridge's close marker says so.
	single := f.hits["/repos/github/catalog/pulls/234"]
	if _, err := s.Run(false, nil); err != nil {
		t.Fatal(err)
	}
	if f.hits["/repos/github/catalog/pulls/234"] != single || f.hits["/repos/github/catalog/pulls/234/files"] != 1 || f.hits["/repos/github/catalog/git/commits/abc"] != 1 {
		t.Fatalf("an unchanged PR was re-read: %v", f.hits)
	}
	merged := `{"closed_at":"2026-10-22T08:00:00Z","created_at":"2026-10-21T10:00:00Z","draft":false,"merged_at":"2026-10-22T08:00:00Z","number":2410,"ready_at":"2026-10-21T10:00:00Z","state":"merged","v":1}`
	setJSON(f, "/repos/github/catalog/pulls", []any{})
	setJSON(f, "/repos/github/catalog/pulls/234", pullJSON(234, 2410, "Sable", "closed", merged, "abc", "2026-10-22T08:01:00Z"))
	if _, err := s.Run(false, nil); err != nil {
		t.Fatal(err)
	}
	if prs, _ := store.ListPRs(); len(prs) != 1 || prs[0].Repo != "acme/broken" {
		t.Fatalf("closed PR still on the dashboard: %+v", prs)
	}
	rows, _ = store.ListStatsPRs("2026-10-01T00:00:00Z", "2026-11-01T00:00:00Z")
	if rows[0].MergedAt != "2026-10-22T08:00:00Z" || !rows[0].MergeKnown {
		t.Fatalf("merged row = %+v", rows[0])
	}
	if h, _ := store.ListReviewHistory(""); len(h) != 2 || h[0].Reviewer != "carol" || h[1].Reviewer != "bob" {
		t.Fatalf("router history = %+v (carol, bob; not the bot)", h)
	}
	if n, _ := store.MergedPRCountsByAuthor(); n["Sable"] != 1 {
		t.Fatalf("merged counter = %v", n)
	}
}

// Until the bridge's marker is live a mirrored PR's draft state and merge are unknown: counted, never guessed.
func TestGiteaSyncWithoutMarkerIsUnknown(t *testing.T) {
	s, store, f := giteaSyncer(t)
	setJSON(f, "/repos/github/catalog/pulls", []any{pullJSON(230, 2234, "blair", "open", "", "def", "2026-10-21T13:00:00Z")})
	setJSON(f, "/repos/github/catalog/pulls/230", pullJSON(230, 2234, "blair", "open", "", "def", "2026-10-21T13:00:00Z"))
	setJSON(f, "/repos/github/catalog/pulls/230/files", []any{})
	setJSON(f, "/repos/github/catalog/pulls/230/reviews", []any{})
	setJSON(f, "/repos/github/catalog/git/commits/def", map[string]any{"commit": map[string]any{"committer": map[string]any{"date": "2026-10-21T09:59:00Z"}}})
	setJSON(f, "/repos/github/catalog/issues/comments", []any{})
	if _, err := s.Run(false, nil); err != nil {
		t.Fatal(err)
	}
	rows, _ := store.ListStatsPRs("2026-10-01T00:00:00Z", "2026-11-01T00:00:00Z")
	if len(rows) != 1 || rows[0].Draft != nil || rows[0].CreatedAt != "2026-10-21T10:02:00Z" {
		t.Fatalf("rows = %+v (want draft unknown, the mirror's created time)", rows)
	}
	now := time.Date(2026, 10, 27, 0, 0, 0, 0, time.UTC)
	if r := stats.Compute(rows, stats.Options{From: now.AddDate(0, 0, -7), To: now, AsOf: now}); r.UnknownDraft != 1 || len(r.Waiting) != 0 {
		t.Fatalf("unknown %d waiting %d", r.UnknownDraft, len(r.Waiting))
	}
	setJSON(f, "/repos/github/catalog/pulls", []any{})
	setJSON(f, "/repos/github/catalog/pulls/230", pullJSON(230, 2234, "blair", "closed", "", "def", "2026-10-22T13:00:00Z"))
	if _, err := s.Run(false, nil); err != nil {
		t.Fatal(err)
	}
	rows, _ = store.ListStatsPRs("2026-10-01T00:00:00Z", "2026-11-01T00:00:00Z")
	if r := stats.Compute(rows, stats.Options{From: now.AddDate(0, 0, -7), To: now, AsOf: now}); r.UnknownMerge != 1 || r.NeedsReview != 0 {
		t.Fatalf("closed without marker: unknown merge %d, needs review %d", r.UnknownMerge, r.NeedsReview)
	}
}

// The seed holds GitHub's facts before the mirror began; Gitea's created time for a PR mirrored late, and a close
// it can't read, don't overwrite them, and reviews the seed already has aren't counted twice.
func TestSeedThenGitea(t *testing.T) {
	s, store, f := giteaSyncer(t)
	no := false
	seed := map[string]any{"cut": "2026-11-04T19:00:00Z", "prs": []db.StatsPR{{Repo: "acme/catalog", Number: 2234, Author: "blair",
		AuthorKind: "human", CreatedAt: "2026-10-15T10:00:00Z", ReadyAt: "2026-10-16T10:00:00Z", Draft: &no, MergeKnown: true,
		Lines: 10, SizeLines: 10, Reviews: []db.StatsReview{
			{Key: "r900", Reviewer: "carol", ReviewerKind: "human", State: "APPROVED", SubmittedAt: "2026-10-21T11:00:00Z", Commented: true}}}}}
	raw, _ := json.Marshal(seed)
	path := filepath.Join(t.TempDir(), "seed.json")
	if err := writeFile(path, raw); err != nil {
		t.Fatal(err)
	}
	if n, err := ImportSeed(store, path, []string{"acme/catalog"}); err != nil || n != 1 {
		t.Fatalf("import: %d %v", n, err)
	}
	setJSON(f, "/repos/github/catalog/pulls", []any{pullJSON(230, 2234, "blair", "open", "", "def", "2026-10-21T13:00:00Z")})
	setJSON(f, "/repos/github/catalog/pulls/230", pullJSON(230, 2234, "blair", "open", "", "def", "2026-10-21T13:00:00Z"))
	setJSON(f, "/repos/github/catalog/pulls/230/files", []any{})
	setJSON(f, "/repos/github/catalog/pulls/230/reviews", []any{})
	setJSON(f, "/repos/github/catalog/git/commits/def", map[string]any{"commit": map[string]any{"committer": map[string]any{"date": "2026-10-21T09:59:00Z"}}})
	setJSON(f, "/repos/github/catalog/issues/comments", []any{
		activity(1, 230, 2234, "r900", "**@carol** approved on GitHub · 2026-10-21T11:00:00Z", "LGTM"),
		activity(2, 230, 2234, "rc950", "**@carol** commented on `a.go:1` on GitHub · 2026-10-21T10:59:00Z", "nit"),
	})
	if _, err := s.Run(false, nil); err != nil {
		t.Fatal(err)
	}
	rows, _ := store.ListStatsPRs("2026-10-01T00:00:00Z", "2026-11-01T00:00:00Z")
	if len(rows) != 1 || rows[0].CreatedAt != "2026-10-15T10:00:00Z" || rows[0].ReadyAt != "2026-10-16T10:00:00Z" || rows[0].Draft == nil || len(rows[0].Reviews) != 1 {
		t.Fatalf("rows = %+v", rows)
	}
}

// A merge nobody commented on is still seen: the closed list is read back to the cursor every sync.
func TestGiteaSyncFindsSilentMerge(t *testing.T) {
	s, store, f := giteaSyncer(t)
	merged := `{"closed_at":"2026-10-21T10:30:00Z","created_at":"2026-10-21T10:00:00Z","draft":false,"merged_at":"2026-10-21T10:30:00Z","number":2411,"ready_at":"2026-10-21T10:00:00Z","state":"merged","v":1}`
	pr := pullJSON(235, 2411, "Sable", "closed", merged, "fed", "2026-10-21T10:31:00Z")
	setJSON(f, "/repos/github/catalog/pulls", []any{})
	setJSON(f, "/repos/github/catalog/pulls?closed", []any{pr})
	setJSON(f, "/repos/github/catalog/pulls/235", pr)
	setJSON(f, "/repos/github/catalog/pulls/235/files", []any{})
	setJSON(f, "/repos/github/catalog/pulls/235/reviews", []any{})
	setJSON(f, "/repos/github/catalog/issues/comments", []any{})
	if _, err := s.Run(false, nil); err != nil {
		t.Fatal(err)
	}
	rows, _ := store.ListStatsPRs("2026-10-01T00:00:00Z", "2026-11-01T00:00:00Z")
	now := time.Date(2026, 10, 27, 0, 0, 0, 0, time.UTC)
	if r := stats.Compute(rows, stats.Options{From: now.AddDate(0, 0, -7), To: now, AsOf: now}); r.Unreviewed["catalog"] != 1 {
		t.Fatalf("rows %+v: want one unreviewed merge", rows)
	}
}

// A native PR closed on Gitea says nothing about whether its GitHub PR merged; the seed's GitHub merge stands
// instead of turning the PR into "merge unknown".
func TestSeedKeepsNativePRMerge(t *testing.T) {
	s, store, f := giteaSyncer(t)
	no := false
	seed := map[string]any{"cut": "2026-11-04T18:46:35Z", "prs": []db.StatsPR{{Repo: "acme/catalog", Number: 2420, Author: "admin-login",
		AuthorKind: "bridge", CreatedAt: "2026-10-22T13:41:16Z", ReadyAt: "2026-10-22T13:41:16Z", Draft: &no, MergeKnown: true,
		MergedAt: "2026-10-22T15:28:00Z", ClosedAt: "2026-10-22T15:28:00Z", Lines: 10, SizeLines: 10}}}
	raw, _ := json.Marshal(seed)
	path := filepath.Join(t.TempDir(), "seed.json")
	if err := writeFile(path, raw); err != nil {
		t.Fatal(err)
	}
	if _, err := ImportSeed(store, path, []string{"acme/catalog"}); err != nil {
		t.Fatal(err)
	}
	pr := map[string]any{"id": 1240, "number": 240, "title": "Fix the thing", "state": "closed", "body": "Native.",
		"user": map[string]any{"login": "giteauser"}, "created_at": "2026-10-22T13:41:00Z", "updated_at": "2026-10-22T15:31:05Z",
		"closed_at": "2026-10-22T15:31:05Z", "draft": false, "head": map[string]any{"ref": "b", "sha": "abc"}}
	setJSON(f, "/repos/github/catalog/pulls", []any{})
	setJSON(f, "/repos/github/catalog/pulls?closed", []any{pr})
	setJSON(f, "/repos/github/catalog/pulls/240", pr)
	setJSON(f, "/repos/github/catalog/pulls/240/files", []any{})
	setJSON(f, "/repos/github/catalog/pulls/240/reviews", []any{})
	setJSON(f, "/repos/github/catalog/issues/comments", []any{map[string]any{"id": 7, "issue_url": "",
		"pull_request_url": "https://git.example/github/catalog/pulls/240", "user": map[string]any{"login": BridgeName},
		"body": "Shipped. <!-- " + BridgeName + `:shipped:{"number":2420} -->`, "created_at": "2026-10-22T13:41:20Z"}})
	if _, err := s.Run(false, nil); err != nil {
		t.Fatal(err)
	}
	rows, _ := store.ListStatsPRs("2026-10-01T00:00:00Z", "2026-11-01T00:00:00Z")
	if len(rows) != 1 || !rows[0].MergeKnown || rows[0].MergedAt != "2026-10-22T15:28:00Z" || rows[0].AuthorKind != "bridge" {
		t.Fatalf("rows = %+v (want the seed's merge on the native record)", rows)
	}
	now := time.Date(2026, 10, 27, 0, 0, 0, 0, time.UTC)
	if r := stats.Compute(rows, stats.Options{From: now.AddDate(0, 0, -7), To: now, AsOf: now}); r.UnknownMerge != 0 || r.Merged["catalog"] != 1 {
		t.Fatalf("unknown merge %d, merged %d", r.UnknownMerge, r.Merged["catalog"])
	}
}

// One closed PR that can't be read keeps the repo incomplete, but the other closed PRs are still stored: the first
// failure must not drop every PR after it, run after run.
func TestGiteaSyncStoresOtherClosedPRsPastAFailure(t *testing.T) {
	s, store, f := giteaSyncer(t)
	merged := func(n int) string {
		return `{"closed_at":"2026-10-21T10:30:00Z","created_at":"2026-10-21T10:00:00Z","draft":false,"merged_at":"2026-10-21T10:30:00Z","number":` +
			itoa(n) + `,"ready_at":"2026-10-21T10:00:00Z","state":"merged","v":1}`
	}
	var closed []any
	for i, n := range []int{2411, 2412, 2413} {
		idx := 235 + i
		pr := pullJSON(idx, n, "Sable", "closed", merged(n), "fed"+itoa(i), "2026-10-21T10:31:00Z")
		closed = append(closed, pr)
		setJSON(f, "/repos/github/catalog/pulls/"+itoa(idx), pr)
		setJSON(f, "/repos/github/catalog/pulls/"+itoa(idx)+"/files", []any{})
		setJSON(f, "/repos/github/catalog/pulls/"+itoa(idx)+"/reviews", []any{})
	}
	setJSON(f, "/repos/github/catalog/pulls", []any{})
	setJSON(f, "/repos/github/catalog/pulls?closed", closed)
	setJSON(f, "/repos/github/catalog/issues/comments", []any{})
	f.fail["/repos/github/catalog/pulls/236"] = true
	delete(f.fail, "/repos/github/broken/pulls") // one healthy repo, so the run itself succeeds
	setJSON(f, "/repos/github/broken/issues/comments", []any{})
	sum, err := s.Run(false, nil)
	if err != nil {
		t.Fatal(err)
	}
	rows, _ := store.ListStatsPRs("2026-10-01T00:00:00Z", "2026-11-01T00:00:00Z")
	got := map[int]bool{}
	for _, r := range rows {
		got[r.Number] = r.MergedAt != ""
	}
	if !got[2411] || !got[2413] || len(rows) != 2 {
		t.Fatalf("rows %+v: want 2411 and 2413 stored past 2412's failure", rows)
	}
	if v, _ := store.GetConfig("gitea_comments_since:acme/catalog"); v != "" || !strings.Contains(strings.Join(sum.Truncated, ","), "acme/catalog") {
		t.Fatalf("cursor %q truncated %v: the repo must stay incomplete", v, sum.Truncated)
	}
}

// A stacked PR whose base branch was deleted fails its files read for good: the repo must still complete, or it never
// gets fresh rows and the nag's gate stays shut.
func TestGiteaSyncCompletesPastAFilesReadFailure(t *testing.T) {
	s, store, f := giteaSyncer(t)
	facts := `{"closed_at":"2026-10-21T10:30:00Z","created_at":"2026-10-21T10:00:00Z","draft":false,"merged_at":"2026-10-21T10:30:00Z","number":2411,"ready_at":"2026-10-21T10:00:00Z","state":"merged","v":1}`
	pr := pullJSON(235, 2411, "Sable", "closed", facts, "fed0", "2026-10-21T10:31:00Z")
	setJSON(f, "/repos/github/catalog/pulls", []any{})
	setJSON(f, "/repos/github/catalog/pulls?closed", []any{pr})
	setJSON(f, "/repos/github/catalog/issues/comments", []any{})
	setJSON(f, "/repos/github/catalog/pulls/235", pr)
	setJSON(f, "/repos/github/catalog/pulls/235/reviews", []any{})
	f.fail["/repos/github/catalog/pulls/235/files"] = true
	delete(f.fail, "/repos/github/broken/pulls")
	setJSON(f, "/repos/github/broken/issues/comments", []any{})
	sum, err := s.Run(false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(sum.Truncated, ","), "acme/catalog") {
		t.Fatalf("truncated %v: a failed files read must not mark the repo incomplete", sum.Truncated)
	}
	if v, _ := store.GetConfig("gitea_comments_since:acme/catalog"); v == "" {
		t.Fatal("the cursor must advance")
	}
	rows, _ := store.ListStatsPRs("2026-10-01T00:00:00Z", "2026-11-01T00:00:00Z")
	if len(rows) != 1 || rows[0].Number != 2411 || rows[0].MergedAt == "" || len(rows[0].Files) != 0 {
		t.Fatalf("rows %+v: want 2411 stored, merged, with no files", rows)
	}
}

// An open PR's files read fails on one run (Gitea hides why): the repo still completes and the PR is stored with no
// files, not the previous head's list. The next run reads them again and they fill in.
func TestGiteaSyncOpenPRFilesFailThenFill(t *testing.T) {
	s, store, f := giteaSyncer(t)
	commit := map[string]any{"commit": map[string]any{"committer": map[string]any{"date": "2026-10-21T09:59:00Z"}}}
	open := func(head, updated string) {
		setJSON(f, "/repos/github/catalog/pulls", []any{pullJSON(234, 2410, "Sable", "open", openFacts, head, updated)})
		setJSON(f, "/repos/github/catalog/pulls/234", pullJSON(234, 2410, "Sable", "open", openFacts, head, updated))
	}
	open("abc", "2026-10-21T13:00:00Z")
	setJSON(f, "/repos/github/catalog/pulls/234/files", []any{map[string]any{"filename": "old.go", "additions": 1, "deletions": 0}})
	setJSON(f, "/repos/github/catalog/pulls/234/reviews", []any{})
	setJSON(f, "/repos/github/catalog/git/commits/abc", commit)
	setJSON(f, "/repos/github/catalog/git/commits/def", commit)
	setJSON(f, "/repos/github/catalog/issues/comments", []any{})
	delete(f.fail, "/repos/github/broken/pulls")
	setJSON(f, "/repos/github/broken/issues/comments", []any{})
	if _, err := s.Run(false, nil); err != nil {
		t.Fatal(err)
	}
	stored := func() (db.GiteaPR, []string) {
		t.Helper()
		rows, _ := store.ListGiteaPRs("acme/catalog")
		all, _ := store.ListPRs()
		var prs []*db.PullRequest
		for _, p := range all {
			if p.Repo == "acme/catalog" {
				prs = append(prs, p)
			}
		}
		if len(rows) != 1 || len(prs) != 1 || prs[0].Facts == nil {
			t.Fatalf("gitea rows %d, open rows %d: want one each, with facts", len(rows), len(prs))
		}
		var facts struct {
			Files []string `json:"files"`
		}
		json.Unmarshal([]byte(*prs[0].Facts), &facts)
		return rows[0], facts.Files
	}

	open("def", "2026-10-22T13:00:00Z")
	f.fail["/repos/github/catalog/pulls/234/files"] = true
	sum, err := s.Run(false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(sum.Truncated) != 0 {
		t.Fatalf("truncated %v: a failed files read must not stop the repo", sum.Truncated)
	}
	row, files := stored()
	if row.Files != "[]" || len(files) != 0 || row.DetailHead == "def" {
		t.Fatalf("files %s, facts files %v, detail head %q: want no files and the head left to read again", row.Files, files, row.DetailHead)
	}

	delete(f.fail, "/repos/github/catalog/pulls/234/files")
	setJSON(f, "/repos/github/catalog/pulls/234/files", []any{map[string]any{"filename": "new.go", "additions": 93, "deletions": 19}})
	if _, err := s.Run(false, nil); err != nil {
		t.Fatal(err)
	}
	row, files = stored()
	if row.DetailHead != "def" || strings.Join(files, ",") != "new.go" {
		t.Fatalf("detail head %q, facts files %v: want new.go read on the next run", row.DetailHead, files)
	}
}

// The mirror starts on 10/20, so an open PR reviewed before then has those reviews only in the seed. The court must
// see a human non-author's review from there; bots and the author's own stay out.
func TestPreMirrorReviewsReachTheCourt(t *testing.T) {
	commented := nag.CourtOf("[#2234] Fix the thing", false, nag.Facts{Author: "blair", AuthorKind: "human",
		CreatedAt: parseTime("2026-07-30T10:00:00Z"), LastCommitAt: parseTime("2026-07-30T09:59:00Z"),
		Reviews: []nag.Review{{Login: "carol", State: "COMMENTED", At: parseTime("2026-07-30T11:00:00Z")}}})
	for _, tc := range []struct {
		name, reviewer, kind, state string
		want                        string // whose/state
		reviews                     int
	}{
		{"approval", "carol", "human", "APPROVED", "author/approved", 1},
		{"comment only", "carol", "human", "COMMENTED", commented.Whose + "/" + commented.State, 1},
		{"bot approval", "coderabbitai", "bot", "APPROVED", "reviewer/first-review", 0},
		{"author's own", "blair", "human", "APPROVED", "reviewer/first-review", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, store, f := giteaSyncer(t)
			no := false
			seed := map[string]any{"cut": "2026-11-04T19:00:00Z", "prs": []db.StatsPR{{Repo: "acme/catalog", Number: 2234,
				Author: "blair", AuthorKind: "human", CreatedAt: "2026-07-30T10:00:00Z", ReadyAt: "2026-07-30T10:00:00Z",
				Draft: &no, MergeKnown: true, Lines: 10, SizeLines: 10, Reviews: []db.StatsReview{{Key: "r900",
					Reviewer: tc.reviewer, ReviewerKind: tc.kind, State: tc.state, SubmittedAt: "2026-07-30T11:00:00Z"}}}}}
			raw, _ := json.Marshal(seed)
			path := filepath.Join(t.TempDir(), "seed.json")
			if err := writeFile(path, raw); err != nil {
				t.Fatal(err)
			}
			if _, err := ImportSeed(store, path, []string{"acme/catalog"}); err != nil {
				t.Fatal(err)
			}
			pr := pullJSON(230, 2234, "blair", "open", "", "def", "2026-10-21T13:00:00Z")
			setJSON(f, "/repos/github/catalog/pulls", []any{pr})
			setJSON(f, "/repos/github/catalog/pulls/230", pr)
			setJSON(f, "/repos/github/catalog/pulls/230/files", []any{})
			setJSON(f, "/repos/github/catalog/pulls/230/reviews", []any{})
			setJSON(f, "/repos/github/catalog/git/commits/def", map[string]any{"commit": map[string]any{"committer": map[string]any{"date": "2026-07-30T09:59:00Z"}}})
			setJSON(f, "/repos/github/catalog/issues/comments", []any{})
			if _, err := s.Run(false, nil); err != nil {
				t.Fatal(err)
			}
			all, _ := store.ListPRs()
			var facts nag.Facts
			var title string
			for _, p := range all {
				if p.Repo == "acme/catalog" && p.Number == 2234 && p.Facts != nil {
					json.Unmarshal([]byte(*p.Facts), &facts)
					title = p.Title
				}
			}
			if len(facts.Reviews) != tc.reviews {
				t.Fatalf("facts reviews %+v: want %d", facts.Reviews, tc.reviews)
			}
			c := nag.CourtOf(title, false, facts)
			if got := c.Whose + "/" + c.State; got != tc.want {
				t.Fatalf("court %s, want %s", got, tc.want)
			}
		})
	}
}

func TestWithStoredReviewsKeepsAReReview(t *testing.T) {
	have := []db.StatsReview{{Key: "g1", Reviewer: "bob", ReviewerKind: "human", State: "APPROVED", SubmittedAt: "2026-11-02T10:00:00Z"}}
	stored := []db.StatsReview{
		{Key: "r8", Reviewer: "bob", ReviewerKind: "human", State: "APPROVED", SubmittedAt: "2026-11-02T10:20:00Z"}, // the mirror's copy of g1
		{Key: "r9", Reviewer: "bob", ReviewerKind: "human", State: "APPROVED", SubmittedAt: "2026-11-02T15:59:00Z"}, // a real re-approval
	}
	got := withStoredReviews(have, stored, "alice")
	if len(got) != 2 || got[0].Key != "g1" || got[1].Key != "r9" {
		t.Fatalf("got %+v: want g1 and r9", got)
	}
}

// A PR marked ready days after it was opened, through the real sync: the bridge's pr-facts marker carries GitHub's
// ready_at, the record's node turns it into a ReadyForReviewEvent, FactsOf into Facts.ReadyAt, and the stored facts
// the nag plans from have it, so the author gets no open-too-long line until 7 days after ready.
func TestGiteaReadyAtReachesTheNag(t *testing.T) {
	s, store, f := giteaSyncer(t)
	facts := `{"closed_at":null,"created_at":"2026-11-08T14:55:13Z","draft":false,"merged_at":null,"number":2450,"ready_at":"2026-11-17T16:55:25Z","state":"open","v":1}`
	pull := pullJSON(301, 2450, "scout-dev", "open", facts, "abc", "2026-11-17T16:56:00Z")
	pull["created_at"] = "2026-11-08T14:56:00Z"
	setJSON(f, "/repos/github/catalog/pulls", []any{pull})
	setJSON(f, "/repos/github/catalog/pulls/301", pull)
	setJSON(f, "/repos/github/catalog/pulls/301/files", []any{map[string]any{"filename": "main.go", "additions": 10, "deletions": 1}})
	setJSON(f, "/repos/github/catalog/pulls/301/reviews", []any{})
	setJSON(f, "/repos/github/catalog/git/commits/abc", map[string]any{"commit": map[string]any{"committer": map[string]any{"date": "2026-11-17T16:00:00Z"}}})
	setJSON(f, "/repos/github/catalog/issues/comments", []any{})
	if _, err := s.Run(false, nil); err != nil {
		t.Fatal(err)
	}
	prs, _ := store.ListPRs()
	var pp *nag.PlanPR
	for _, p := range prs {
		if p.Repo == "acme/catalog" && p.Number == 2450 && p.Facts != nil {
			pp = &nag.PlanPR{Repo: p.Repo, Number: p.Number, Title: p.Title, URL: p.URL, Draft: p.Draft}
			if err := json.Unmarshal([]byte(*p.Facts), &pp.Facts); err != nil {
				t.Fatal(err)
			}
		}
	}
	if pp == nil {
		t.Fatalf("no stored facts for catalog#2450: %+v", prs)
	}
	ready := time.Date(2026, 11, 17, 16, 55, 25, 0, time.UTC)
	if !pp.Facts.ReadyAt.Equal(ready) || !pp.Facts.CreatedAt.Equal(time.Date(2026, 11, 8, 14, 55, 13, 0, time.UTC)) || pp.Draft {
		t.Fatalf("stored facts: created %v ready %v draft %v; want GitHub's created and ready_at, not a draft", pp.Facts.CreatedAt, pp.Facts.ReadyAt, pp.Draft)
	}
	plan := func(now time.Time) bool {
		p := &nag.Planner{Now: now, People: map[string]nag.Person{"scout-dev": {SlackID: "U1", TZ: "America/New_York"}}, OpenDays: 7, Shadow: true}
		for _, e := range p.Plan([]nag.PlanPR{*pp}) {
			if e.Court == "author" {
				return true
			}
		}
		return false
	}
	if plan(time.Date(2026, 11, 17, 18, 59, 0, 0, time.UTC)) {
		t.Fatal("11/17 18:59Z: an open-too-long line for a PR ready two hours")
	}
	if !plan(ready.Add(7*24*time.Hour + time.Minute)) {
		t.Fatal("7 days after ready: no open-too-long line")
	}
}

// Stacks: the sync stores each PR's refs in pr_refs. A mirrored PR's head is GitHub's, from the bridge's
// header line (its Gitea head is gh-pr/<N>); its base is the Gitea PR's. catalog#2411 is stacked on catalog#2410's
// branch; when catalog#2410 merges GitHub retargets catalog#2411 to the default branch (develop here, from discovery), and
// the first non-default base stays.
func TestGiteaSyncStoresStackRefs(t *testing.T) {
	s, store, f := giteaSyncer(t)
	setJSON(f, "/orgs/github/repos", []any{map[string]any{"id": 1, "name": "catalog", "default_branch": "develop"}})
	pull := func(idx, n int, base, head string) map[string]any {
		p := pullJSON(idx, n, "alice", "open", "", "sha"+itoa(n), "2026-10-21T13:00:00Z")
		p["body"] = strings.Replace(p["body"].(string), "(`main` ← `x`)", "(`"+base+"` ← `"+head+"`)", 1)
		p["base"] = map[string]any{"ref": base}
		return p
	}
	serve := func(base string) {
		ps := []any{pull(240, 2410, "develop", "alice/l1"), pull(241, 2411, base, "alice/l2")}
		setJSON(f, "/repos/github/catalog/pulls", ps)
		for i, p := range ps {
			idx := 240 + i
			setJSON(f, "/repos/github/catalog/pulls/"+itoa(idx), p)
			setJSON(f, "/repos/github/catalog/pulls/"+itoa(idx)+"/files", []any{})
			setJSON(f, "/repos/github/catalog/pulls/"+itoa(idx)+"/reviews", []any{})
			setJSON(f, "/repos/github/catalog/git/commits/sha"+itoa(2410+i), map[string]any{"commit": map[string]any{"committer": map[string]any{"date": "2026-10-21T09:59:00Z"}}})
		}
		setJSON(f, "/repos/github/catalog/issues/comments", []any{})
	}
	refs := func() map[int]db.PRRefs {
		rs, err := store.ListPRRefs()
		if err != nil {
			t.Fatal(err)
		}
		out := map[int]db.PRRefs{}
		for _, r := range rs {
			out[r.Number] = r
		}
		return out
	}
	serve("alice/l1")
	if _, err := s.Run(false, nil); err != nil {
		t.Fatal(err)
	}
	r := refs()
	if r[2410].Head != "alice/l1" || r[2410].Base != "develop" || r[2410].StackBase != "" ||
		r[2411].Head != "alice/l2" || r[2411].Base != "alice/l1" || r[2411].StackBase != "alice/l1" {
		t.Fatalf("refs = %+v", r)
	}
	serve("develop") // retargeted after catalog#2410 merged
	if _, err := s.Run(false, nil); err != nil {
		t.Fatal(err)
	}
	if r := refs(); r[2411].Base != "develop" || r[2411].StackBase != "alice/l1" {
		t.Fatalf("after the retarget: %+v", r[2411])
	}
}
