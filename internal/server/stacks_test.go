package server

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/giteaapi"
	"github.com/ehrlich-b/reviews/internal/nag"
	reviewsync "github.com/ehrlich-b/reviews/internal/sync"
)

// stackServer: acme/catalog, where xavier has reviewed 6 merged PRs and yara and zane 3 each, so the ranking alone
// gives new work to yara (xavier is over target, under the guard). alice's stack: layer 1 (catalog#60, head alice/l1)
// merged on Monday 11/2 after xavier approved it; layer 2 (catalog#61, head alice/l2) is stacked on it and open.
// title is the PRs' title prefix ("[ABC-7001]" or "[No ticket]").
func stackServer(t *testing.T, title string) *Server {
	t.Helper()
	store, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	for _, l := range []string{"alice", "bob", "xavier", "yara", "zane"} {
		store.SetSlackMapping(l, "U-"+l, "America/New_York")
	}
	var hist []db.StatsPR
	for i, who := range []string{"xavier", "xavier", "xavier", "xavier", "xavier", "xavier", "yara", "yara", "yara", "zane", "zane", "zane"} {
		hist = append(hist, db.StatsPR{Repo: "acme/catalog", Number: 100 + i, Author: "bob", AuthorKind: "human", CreatedAt: "2026-10-19T12:00:00Z",
			ReadyAt: "2026-10-19T12:00:00Z", MergedAt: "2026-10-20T12:00:00Z", MergeKnown: true, Lines: 50, SizeLines: 50, Source: "seed",
			Files:   []string{"lib/a.go"},
			Reviews: []db.StatsReview{{Key: fmt.Sprintf("r%d", i), Reviewer: who, ReviewerKind: "human", State: "APPROVED", SubmittedAt: "2026-10-20T10:00:00Z"}}})
	}
	hist = append(hist, db.StatsPR{Repo: "acme/catalog", Number: 60, Author: "alice", AuthorKind: "human", CreatedAt: "2026-10-26T09:00:00Z",
		ReadyAt: "2026-10-26T09:00:00Z", MergedAt: "2026-11-02T16:00:00Z", ClosedAt: "2026-11-02T16:00:00Z", MergeKnown: true, Lines: 50, SizeLines: 50,
		Source: "gitea", Files: []string{"lib/stack.go"},
		Reviews: []db.StatsReview{{Key: "r60", Reviewer: "xavier", ReviewerKind: "human", State: "APPROVED", SubmittedAt: "2026-11-02T15:00:00Z"}}})
	if err := store.UpsertStatsPRs(hist); err != nil {
		t.Fatal(err)
	}
	mirror(t, store, 1, 60, title+" layer 1", "main", "alice/l1", false)
	mirror(t, store, 2, 61, title+" layer 2", "alice/l1", "alice/l2", true)
	facts := `{"author":"alice","author_kind":"human","created_at":"2026-10-26T09:00:00Z","last_commit_at":"2026-10-26T09:00:00Z","files":["lib/stack.go"]}`
	pr := &db.PullRequest{Repo: "acme/catalog", Number: 61, Title: title + " layer 2", Author: "alice", URL: "https://github.com/acme/catalog/pull/61",
		TriageBucket: "needs_review", CreatedAt: "2026-10-26T09:00:00Z", UpdatedAt: "2026-10-28T00:00:00Z", SyncedAt: "2026-11-03T18:59:00Z", Facts: &facts}
	if k := reviewsync.TicketKey(title); k != "" {
		pr.TicketKey = &k
	}
	if err := store.UpsertPR(pr); err != nil {
		t.Fatal(err)
	}
	if err := reviewsync.New(nil, store, "github", "acme").StoreAllRefs(); err != nil {
		t.Fatal(err)
	}
	return &Server{store: store, nagSettings: liveSettings(), nagThresholdDays: 7, policyRepos: []string{"acme/catalog"}}
}

// mirror stores a mirrored PR's Gitea row as the bridge writes it: "[#N] title", and the header line naming GitHub's
// base and head; the Gitea PR's own base is GitHub's.
func mirror(t *testing.T, store *db.Store, idx, n int, title, base, head string, open bool) {
	t.Helper()
	p := giteaapi.Pull{ID: int64(1000 + idx), Number: idx, Title: fmt.Sprintf("[#%d] %s", n, title), State: "closed",
		Body: fmt.Sprintf("> Mirror of GitHub [catalog#%d](https://github.com/acme/catalog/pull/%d) by @alice (`%s` ← `%s`). The branch and this description follow GitHub.\n\nbody", n, n, base, head),
		User: &giteaapi.User{Login: reviewsync.BridgeName}, CreatedAt: "2026-10-26T09:00:00Z", UpdatedAt: "2026-11-02T16:00:00Z"}
	if open {
		p.State = "open"
	}
	p.Head.Ref = fmt.Sprintf("gh-pr/%d", n)
	p.Base = &struct {
		Ref string `json:"ref"`
	}{base}
	raw, _ := json.Marshal(p)
	if err := store.UpsertGiteaPR(db.GiteaPR{Repo: "acme/catalog", Idx: idx, Open: open, Pull: string(raw), Files: "[]"}); err != nil {
		t.Fatal(err)
	}
}

// plan61 is who the planner gives catalog#61 to on Tuesday 11/3, 2 PM New York, and that entry.
func plan61(t *testing.T, s *Server) nag.Entry {
	t.Helper()
	people, err := s.nagPeople()
	if err != nil {
		t.Fatal(err)
	}
	p, prs, err := s.planner(tuesday2pm, nag.Live, false, people)
	if err != nil {
		t.Fatal(err)
	}
	p.Shadow = true
	for _, e := range p.Plan(prs) {
		if e.Court == "reviewer" && e.Number == 61 {
			return e
		}
	}
	t.Fatal("no reviewer entry for catalog#61")
	return nag.Entry{}
}

// A same-ticket stack: xavier approved layer 1, layer 1 merged, layer 2 arrives: it goes to xavier,
// through the stored refs (the bridge's header and the Gitea base) and stats_reviews.
func TestStackSameTicketGoesToEarlierReviewer(t *testing.T) {
	s := stackServer(t, "[ABC-7001]")
	e := plan61(t, s)
	if e.Recipient != "xavier" || e.Earlier != "you reviewed catalog#60 in this stack" ||
		!strings.HasPrefix(e.Why, "earlier reviewer: approved catalog#60 Mon Nov 2 (same stack)") {
		t.Fatalf("catalog#61 to %s, why %q, note %q: want xavier", e.Recipient, e.Why, e.Earlier)
	}
	// The same ticket alone makes him an earlier reviewer too (the batch), with no refs at all.
	s.store.DB().Exec(`DELETE FROM pr_refs`)
	if e := plan61(t, s); e.Recipient != "xavier" || e.Earlier != "you reviewed catalog#60 in this batch" {
		t.Fatalf("batch only: %s %q", e.Recipient, e.Earlier)
	}
}

// A [No ticket] stack, retargeted: GitHub moved layer 2's base to main when layer 1 merged and its branch was
// deleted, and the bridge's header now says main. The first non-default base stays in pr_refs, so it is still
// xavier's. Without that base it would go by the ranking, to yara.
func TestStackRetargetedToMainStillGoesToEarlierReviewer(t *testing.T) {
	s := stackServer(t, "[No ticket]")
	mirror(t, s.store, 2, 61, "[No ticket] layer 2", "main", "alice/l2", true)
	if err := reviewsync.New(nil, s.store, "github", "acme").StoreAllRefs(); err != nil {
		t.Fatal(err)
	}
	refs, _ := s.store.ListPRRefs()
	var r61 db.PRRefs
	for _, r := range refs {
		if r.Number == 61 {
			r61 = r
		}
	}
	if r61.Head != "alice/l2" || r61.Base != "main" || r61.StackBase != "alice/l1" {
		t.Fatalf("refs after the retarget: %+v", r61)
	}
	if e := plan61(t, s); e.Recipient != "xavier" || e.Earlier != "you reviewed catalog#60 in this stack" {
		t.Fatalf("retargeted: %s %q, want xavier", e.Recipient, e.Earlier)
	}
	s.store.DB().Exec(`UPDATE pr_refs SET stack_base = ''`)
	if e := plan61(t, s); e.Recipient != "yara" {
		t.Fatalf("no stack, no ticket: %s, want yara by the ranking", e.Recipient)
	}
}

// nagStacks chains transitively, both ways, and a PR on the default branch alone is in no stack.
func TestNagStacks(t *testing.T) {
	refs := []db.PRRefs{
		{Repo: "acme/catalog", Number: 1, Head: "a", Base: "main"},
		{Repo: "acme/catalog", Number: 2, Head: "b", Base: "main", StackBase: "a"},
		{Repo: "acme/catalog", Number: 3, Head: "c", Base: "b", StackBase: "b"},
		{Repo: "acme/catalog", Number: 4, Head: "d", Base: "main"},
		{Repo: "acme/bolt", Number: 5, Head: "e", Base: "a", StackBase: "a"}, // another repo's "a"
		{Repo: "acme/catalog", Number: 6, Head: "f", Base: "release", StackBase: "release"},
	}
	of, keys := nagStacks(refs, nil)
	for _, k := range []string{"acme/catalog#1", "acme/catalog#2", "acme/catalog#3"} {
		if strings.Join(keys[of[k]], ",") != "acme/catalog#1,acme/catalog#2,acme/catalog#3" {
			t.Fatalf("%s: stacks %v %v", k, of, keys)
		}
	}
	if of["acme/catalog#4"] != "" || of["acme/bolt#5"] != "" || of["acme/catalog#6"] != "" || len(keys) != 3 {
		t.Fatalf("stacks %v %v", of, keys)
	}
}
