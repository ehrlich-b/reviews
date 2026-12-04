package sync

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/nag"
)

// A merge of main is not the author answering a review. The last commit the court reads is the newest non-merge
// commit on the head's first-parent line.

// commitJSON is Gitea's /git/commits/{sha}: committer date and parents, first parent first.
func commitJSON(sha, date string, parents ...string) map[string]any {
	var ps []any
	for _, p := range parents {
		ps = append(ps, map[string]any{"sha": p})
	}
	return map[string]any{"sha": sha, "commit": map[string]any{"committer": map[string]any{"date": date}}, "parents": ps}
}

// mergeSkipPR serves one open mirrored PR (catalog#265, Gitea !65, by Quill) with head sha, the given commits and
// review activity, and returns its stored facts after a sync.
func mergeSkipPR(t *testing.T, f *fakeGitea, head string, commits []map[string]any, acts ...map[string]any) {
	t.Helper()
	facts := `{"closed_at":null,"created_at":"2026-11-14T10:00:00Z","draft":false,"merged_at":null,"number":265,"ready_at":"2026-11-14T10:00:00Z","state":"open","v":1}`
	p := pullJSON(65, 265, "Quill", "open", facts, head, "2026-11-19T20:00:00Z")
	p["created_at"] = "2026-11-14T10:00:00Z"
	setJSON(f, "/repos/github/catalog/pulls", []any{p})
	setJSON(f, "/repos/github/catalog/pulls/65", p)
	setJSON(f, "/repos/github/catalog/pulls/65/files", []any{map[string]any{"filename": "slot.go", "additions": 300, "deletions": 40}})
	setJSON(f, "/repos/github/catalog/pulls/65/reviews", []any{})
	for _, c := range commits {
		setJSON(f, "/repos/github/catalog/git/commits/"+c["sha"].(string), c)
	}
	setJSON(f, "/repos/github/catalog/issues/comments", acts)
}

func reviewAct(id int64, key, login, verb, at string) map[string]any {
	a := activity(id, 65, 265, key, "**@"+login+"** "+verb+" on GitHub · "+at, "see the inline threads")
	return a
}

func storedFacts(t *testing.T, store *db.Store) (string, nag.Facts) {
	t.Helper()
	prs, err := store.ListPRs()
	if err != nil {
		t.Fatal(err)
	}
	for _, pr := range prs {
		if pr.Repo == "acme/catalog" && pr.Number == 265 && pr.Facts != nil {
			var f nag.Facts
			if err := json.Unmarshal([]byte(*pr.Facts), &f); err != nil {
				t.Fatal(err)
			}
			return pr.Title, f
		}
	}
	t.Fatalf("catalog#265 not stored: %+v", prs)
	return "", nag.Facts{}
}

// reviewerDM is the nag's plan and the reviewer's DM for the PR at Thu 11/19 4:43 PM ET, a tick after the review.
func reviewerDM(title string, f nag.Facts) ([]nag.Entry, string) {
	now := time.Date(2026, 11, 19, 21, 43, 0, 0, time.UTC)
	ppl := map[string]nag.Person{}
	for _, l := range []string{"beck-m-lane", "Blaze", "carol"} {
		ppl[l] = nag.Person{SlackID: "U-" + l, TZ: "America/New_York"}
	}
	p := &nag.Planner{Now: now, People: ppl}
	es := p.Plan([]nag.PlanPR{{Repo: "acme/catalog", Number: 265, Title: title, URL: "u", Tier: "high", Facts: f}})
	var mine []nag.Entry
	for _, e := range es {
		if e.Recipient == "beck-m-lane" {
			mine = append(mine, e)
		}
	}
	l := nag.Links{BaseURL: "https://r", Secret: "s", Now: now}
	return es, l.RenderDM("beck-m-lane", p.DMView("beck-m-lane", es, mine, nil))
}

const (
	reviewAt   = "2026-11-19T15:53:45Z" // T: the reviewer's COMMENTED review, 5 inline threads
	realCommit = "c3d4e5f6"             // 11/17 19:10Z, the last real commit
)

// The shape: COMMENTED at T; the head is a merge at T+4m whose first parent is a merge (14:12Z) whose first
// parent is a non-merge before T. Still the author's court ("commented"), and no "(updated after your review)".
func TestMergeOfMainDoesNotAddressAComment(t *testing.T) {
	s, store, f := giteaSyncer(t)
	mergeSkipPR(t, f, "a1b2c3d4", []map[string]any{
		commitJSON("a1b2c3d4", "2026-11-19T15:57:32Z", "b2c3d4e5", "main0002"),
		commitJSON("b2c3d4e5", "2026-11-19T14:12:01Z", realCommit, "main0001"),
		commitJSON(realCommit, "2026-11-17T19:10:03Z", "c0ffee00"),
	}, reviewAct(1, "r9001", "beck-m-lane", "reviewed", reviewAt))
	if _, err := s.Run(false, nil); err != nil {
		t.Fatal(err)
	}
	title, facts := storedFacts(t, store)
	if !facts.LastCommitAt.Equal(time.Date(2026, 11, 17, 19, 10, 3, 0, time.UTC)) {
		t.Fatalf("last commit = %v, want c3d4e5f6's 11/17 19:10:03Z (the two merges of main skipped)", facts.LastCommitAt)
	}
	if c := nag.NagCourtOf(title, false, facts); c.Whose != "author" || c.State != "commented" {
		t.Fatalf("nag court = %+v, want the author's (commented)", c)
	}
	if c := nag.CourtOf(title, false, facts); c.State == "re-review" {
		t.Fatalf("dashboard court = %+v: a merge of main isn't new commits since review", c)
	}
	es, dm := reviewerDM(title, facts)
	if strings.Contains(dm, "updated after your review") || strings.Contains(dm, "catalog#265") {
		t.Fatalf("the reviewer's DM still lists it:\n%s\nplan: %+v", dm, es)
	}
	for _, e := range es {
		if e.Court == "reviewer" {
			t.Fatalf("planned to a reviewer: %+v", e)
		}
	}
}

// A real fix after T, then a merge of main: "comment-addressed", since the fix (not the merge), and the DM says so.
func TestRealFixThenMergeOfMainAddressesAComment(t *testing.T) {
	s, store, f := giteaSyncer(t)
	mergeSkipPR(t, f, "m2", []map[string]any{
		commitJSON("m2", "2026-11-19T17:00:00Z", "fix1", "main0002"),
		commitJSON("fix1", "2026-11-19T16:30:00Z", realCommit),
		commitJSON(realCommit, "2026-11-17T19:10:03Z", "c0ffee00"),
	}, reviewAct(1, "r9001", "beck-m-lane", "reviewed", reviewAt))
	if _, err := s.Run(false, nil); err != nil {
		t.Fatal(err)
	}
	title, facts := storedFacts(t, store)
	fix := time.Date(2026, 11, 19, 16, 30, 0, 0, time.UTC)
	if !facts.LastCommitAt.Equal(fix) {
		t.Fatalf("last commit = %v, want the fix's %v", facts.LastCommitAt, fix)
	}
	c := nag.NagCourtOf(title, false, facts)
	if c.State != "comment-addressed" || len(c.People) != 1 || c.People[0] != "beck-m-lane" || !c.Since.Equal(fix) {
		t.Fatalf("nag court = %+v, want comment-addressed to the reviewer since the fix", c)
	}
	if _, dm := reviewerDM(title, facts); !strings.Contains(dm, "(updated after your review)") {
		t.Fatalf("the reviewer's DM:\n%s", dm)
	}
}

// CHANGES_REQUESTED, then a merge-only push: still "changes-requested", the author's court.
func TestMergeOfMainDoesNotAddressChangesRequested(t *testing.T) {
	s, store, f := giteaSyncer(t)
	mergeSkipPR(t, f, "m1", []map[string]any{
		commitJSON("m1", "2026-11-19T15:57:32Z", realCommit, "main0002"),
		commitJSON(realCommit, "2026-11-17T19:10:03Z", "c0ffee00"),
	}, reviewAct(1, "r9001", "beck-m-lane", "requested changes", reviewAt))
	if _, err := s.Run(false, nil); err != nil {
		t.Fatal(err)
	}
	title, facts := storedFacts(t, store)
	if c := nag.NagCourtOf(title, false, facts); c.Whose != "author" || c.State != "changes-requested" {
		t.Fatalf("nag court = %+v, want changes-requested", c)
	}
	if c := nag.CourtOf(title, false, facts); c.Whose != "author" || c.State != "changes-requested" {
		t.Fatalf("dashboard court = %+v, want changes-requested", c)
	}
	if _, dm := reviewerDM(title, facts); strings.Contains(dm, "updated after your requested changes") {
		t.Fatalf("the reviewer's DM:\n%s", dm)
	}
}

// mergeChain is n merges of main on top of a real commit at 11/17 19:10Z: head "m<n>" at T+4m, each merge's first
// parent the one below.
func mergeChain(n int) []map[string]any {
	cs := []map[string]any{commitJSON("m0", "2026-11-17T19:10:03Z", "c0ffee00")}
	for i := 1; i <= n; i++ {
		date := time.Date(2026, 11, 19, 15, 57, 32, 0, time.UTC).Add(-time.Duration(n-i) * time.Minute).Format(time.RFC3339)
		cs = append(cs, commitJSON(fmt.Sprintf("m%d", i), date, fmt.Sprintf("m%d", i-1), fmt.Sprintf("main%d", i)))
	}
	return cs
}

func captureLog(t *testing.T) *bytes.Buffer {
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return &buf
}

// The walk is bounded: 50 merges deep still finds the real commit; 51 falls back to the head's date (the older
// rule, "comment-addressed"), logged once for that PR and head, not every sync.
func TestMergeWalkBoundFallsBackToTheHead(t *testing.T) {
	s, store, f := giteaSyncer(t)
	mergeSkipPR(t, f, "m50", mergeChain(50), reviewAct(1, "r9001", "beck-m-lane", "reviewed", reviewAt))
	if _, err := s.Run(false, nil); err != nil {
		t.Fatal(err)
	}
	title, facts := storedFacts(t, store)
	if c := nag.NagCourtOf(title, false, facts); c.State != "commented" {
		t.Fatalf("50 merges: nag court = %+v, want commented (the real commit is within the bound)", c)
	}

	s, store, f = giteaSyncer(t)
	buf := captureLog(t)
	mergeSkipPR(t, f, "m51", mergeChain(51), reviewAct(1, "r9001", "beck-m-lane", "reviewed", reviewAt))
	if _, err := s.Run(false, nil); err != nil {
		t.Fatal(err)
	}
	title, facts = storedFacts(t, store)
	if !facts.LastCommitAt.Equal(time.Date(2026, 11, 19, 15, 57, 32, 0, time.UTC)) {
		t.Fatalf("51 merges: last commit = %v, want the head's", facts.LastCommitAt)
	}
	if c := nag.NagCourtOf(title, false, facts); c.State != "comment-addressed" {
		t.Fatalf("51 merges: nag court = %+v, want today's comment-addressed", c)
	}
	if f.hits["/repos/github/catalog/git/commits/m0"] != 0 || f.hits["/repos/github/catalog/git/commits/m1"] != 1 {
		t.Fatalf("the walk read past its bound: %v", f.hits)
	}
	if n := strings.Count(buf.String(), "no non-merge commit within 50 first parents"); n != 1 {
		t.Fatalf("fallback logged %d times:\n%s", n, buf)
	}
}

// A failed parent read falls back to the head's date, logged once per PR and head; a failed head read marks the
// repo incomplete, as before.
func TestMergeWalkFetchErrorFallsBackToTheHead(t *testing.T) {
	s, store, f := giteaSyncer(t)
	buf := captureLog(t)
	mergeSkipPR(t, f, "a1b2c3d4", []map[string]any{
		commitJSON("a1b2c3d4", "2026-11-19T15:57:32Z", "b2c3d4e5", "main0002"),
		commitJSON("b2c3d4e5", "2026-11-19T14:12:01Z", realCommit, "main0001"),
		commitJSON(realCommit, "2026-11-17T19:10:03Z", "c0ffee00"),
	}, reviewAct(1, "r9001", "beck-m-lane", "reviewed", reviewAt))
	f.fail["/repos/github/catalog/git/commits/b2c3d4e5"] = true
	sum, err := s.Run(false, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range sum.Truncated {
		if r == "acme/catalog" {
			t.Fatalf("a failed parent read marked the repo incomplete: %+v", sum)
		}
	}
	title, facts := storedFacts(t, store)
	if !facts.LastCommitAt.Equal(time.Date(2026, 11, 19, 15, 57, 32, 0, time.UTC)) {
		t.Fatalf("last commit = %v, want the head's", facts.LastCommitAt)
	}
	if c := nag.NagCourtOf(title, false, facts); c.State != "comment-addressed" {
		t.Fatalf("nag court = %+v, want today's comment-addressed", c)
	}
	if !strings.Contains(buf.String(), "gitea catalog!65: last commit: reading b2c3d4e5") {
		t.Fatalf("fallback not logged:\n%s", buf)
	}
	// The read works again: the next sync walks it again, though the head hasn't moved, and it's the author's again.
	delete(f.fail, "/repos/github/catalog/git/commits/b2c3d4e5")
	if _, err := s.Run(false, nil); err != nil {
		t.Fatal(err)
	}
	title, facts = storedFacts(t, store)
	if c := nag.NagCourtOf(title, false, facts); c.State != "commented" {
		t.Fatalf("after the read recovered: nag court = %+v (last commit %v), want commented", c, facts.LastCommitAt)
	}
	reads := f.hits["/repos/github/catalog/git/commits/a1b2c3d4"]
	if _, err := s.Run(false, nil); err != nil {
		t.Fatal(err)
	}
	if f.hits["/repos/github/catalog/git/commits/a1b2c3d4"] != reads {
		t.Fatalf("walked again after it recovered: %v", f.hits)
	}

	// The head can't be read at all: the repo is incomplete, as before the rule.
	s, _, f = giteaSyncer(t)
	mergeSkipPR(t, f, "a1b2c3d4", nil, reviewAct(1, "r9001", "beck-m-lane", "reviewed", reviewAt))
	f.fail["/repos/github/catalog/git/commits/a1b2c3d4"] = true
	// The fixture's other repo always fails, so catalog failing too is "every repo failed".
	if sum, err = s.Run(false, nil); err == nil && !strings.Contains(strings.Join(sum.Truncated, ","), "acme/catalog") {
		t.Fatalf("a failed head read must leave the repo incomplete: %+v", sum)
	}
}

// The walk runs only when the head moves: an unchanged head costs no commit read, and another merge of main on top
// of a head already walked costs one read (its first parent is the cached old head). Rows stored before the rule
// are recomputed once, on the first sync of the new binary.
func TestMergeWalkCachedByHead(t *testing.T) {
	s, store, f := giteaSyncer(t)
	commits := []map[string]any{
		commitJSON("a1b2c3d4", "2026-11-19T15:57:32Z", "b2c3d4e5", "main0002"),
		commitJSON("b2c3d4e5", "2026-11-19T14:12:01Z", realCommit, "main0001"),
		commitJSON(realCommit, "2026-11-17T19:10:03Z", "c0ffee00"),
	}
	mergeSkipPR(t, f, "a1b2c3d4", commits, reviewAct(1, "r9001", "beck-m-lane", "reviewed", reviewAt))
	reads := func() int {
		n := 0
		for p, h := range f.hits {
			if strings.Contains(p, "/git/commits/") {
				n += h
			}
		}
		return n
	}
	if _, err := s.Run(false, nil); err != nil {
		t.Fatal(err)
	}
	if reads() != 3 {
		t.Fatalf("first walk: %d commit reads, want 3 (head, merge, real)", reads())
	}
	if _, err := s.Run(false, nil); err != nil {
		t.Fatal(err)
	}
	if reads() != 3 {
		t.Fatalf("unchanged head re-walked: %d reads", reads())
	}
	// Another merge of main on top.
	commits = append(commits, commitJSON("aaaa0003", "2026-11-19T21:00:00Z", "a1b2c3d4", "main0003"))
	mergeSkipPR(t, f, "aaaa0003", commits, reviewAct(1, "r9001", "beck-m-lane", "reviewed", reviewAt))
	if _, err := s.Run(false, nil); err != nil {
		t.Fatal(err)
	}
	if reads() != 4 {
		t.Fatalf("a merge on a walked head: %d reads, want 4 (one more)", reads())
	}
	title, facts := storedFacts(t, store)
	if c := nag.NagCourtOf(title, false, facts); c.State != "commented" {
		t.Fatalf("nag court = %+v", c)
	}

	// A row the old binary stored (the head's date, no rule mark) with an unchanged head: recomputed once.
	rows, _ := store.ListGiteaPRs("acme/catalog")
	for _, r := range rows {
		if r.Idx == 65 {
			r.LastCommitAt = "2026-11-19T21:00:00Z"
			if err := store.UpsertGiteaPR(r); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := store.SetConfig(commitRuleKey+"acme/catalog", ""); err != nil {
		t.Fatal(err)
	}
	s2 := New(s.gt, store, "github", "acme") // a new process: empty cache
	s2.SetHistoryRepos([]string{"acme/catalog"})
	if _, err := s2.Run(false, nil); err != nil {
		t.Fatal(err)
	}
	if reads() != 8 {
		t.Fatalf("recompute of a pre-rule row: %d reads, want 8 (head + 3 down)", reads())
	}
	title, facts = storedFacts(t, store)
	if c := nag.NagCourtOf(title, false, facts); c.State != "commented" {
		t.Fatalf("pre-rule row not recomputed: %+v (last commit %v)", c, facts.LastCommitAt)
	}
	if _, err := s2.Run(false, nil); err != nil {
		t.Fatal(err)
	}
	if reads() != 8 {
		t.Fatalf("recomputed twice: %d reads", reads())
	}
}
