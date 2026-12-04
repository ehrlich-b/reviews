package server

import (
	"strings"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
)

// stackOfKeys is the PRs nagStacks puts in pk's stack, joined, or "" when it is in none.
func stackOfKeys(of map[string]string, keys map[string][]string, pk string) string {
	return strings.Join(keys[of[pk]], ",")
}

// A long-lived or shared base (catalog's shared/base, the head of open catalog#500, with several PRs on it)
// makes each PR on it a layer above catalog#500, not a layer of the others: siblings aren't a stack. A real chain on
// top of one of them still is.
func TestNagStacksSiblingsOnASharedBaseArentLinked(t *testing.T) {
	refs := []db.PRRefs{
		{Repo: "acme/catalog", Number: 500, Head: "shared/base", Base: "main"},
		{Repo: "acme/catalog", Number: 510, Head: "shared/alpha", Base: "shared/base", StackBase: "shared/base"},
		{Repo: "acme/catalog", Number: 520, Head: "shared/beta", Base: "shared/base", StackBase: "shared/base"},
		{Repo: "acme/catalog", Number: 530, Head: "shared/beta-2", Base: "shared/beta", StackBase: "shared/beta"},
	}
	of, keys := nagStacks(refs, nil)
	if got := stackOfKeys(of, keys, "acme/catalog#510"); got != "acme/catalog#500,acme/catalog#510" {
		t.Errorf("catalog#510's stack: %q, want its base's PR only (not its sibling catalog#520)", got)
	}
	if got := stackOfKeys(of, keys, "acme/catalog#530"); got != "acme/catalog#500,acme/catalog#520,acme/catalog#530" {
		t.Errorf("catalog#530's stack: %q, want the chain below it", got)
	}
	if got := stackOfKeys(of, keys, "acme/catalog#500"); got != "acme/catalog#500,acme/catalog#510,acme/catalog#520,acme/catalog#530" {
		t.Errorf("catalog#500's stack: %q, want everything above it", got)
	}
}

// A head branch name reused after its PR closed isn't that PR: catalog#10 (head "fix", merged in September) is no layer
// under catalog#30, opened on "fix" in November on top of catalog#20, which reused the name while open.
func TestNagStacksHeadReusedLaterIsNotALayer(t *testing.T) {
	d := func(m time.Month, day int) time.Time { return time.Date(2026, m, day, 12, 0, 0, 0, time.UTC) }
	refs := []db.PRRefs{
		{Repo: "acme/catalog", Number: 10, Head: "fix", Base: "main"},
		{Repo: "acme/catalog", Number: 11, Head: "fix-2", Base: "main", StackBase: "fix"},
		{Repo: "acme/catalog", Number: 20, Head: "fix", Base: "main"},
		{Repo: "acme/catalog", Number: 30, Head: "fix-3", Base: "main", StackBase: "fix"},
	}
	life := map[string]prLife{
		"acme/catalog#10": {created: d(9, 1), closed: d(9, 5)},
		"acme/catalog#11": {created: d(9, 2), closed: d(9, 8)},
		"acme/catalog#20": {created: d(11, 1)},
		"acme/catalog#30": {created: d(11, 2)},
	}
	of, keys := nagStacks(refs, life)
	if got := stackOfKeys(of, keys, "acme/catalog#30"); got != "acme/catalog#20,acme/catalog#30" {
		t.Errorf("catalog#30's stack: %q, want catalog#20 only (catalog#10 closed before it opened)", got)
	}
	if got := stackOfKeys(of, keys, "acme/catalog#11"); got != "acme/catalog#10,acme/catalog#11" {
		t.Errorf("catalog#11's stack: %q, want catalog#10 only", got)
	}
}

// Cross-repo: the same branch name in another repo is no layer. A cycle (each PR's base is the other's head, after a
// retarget both ways) ends where it started.
func TestNagStacksCrossRepoAndCycle(t *testing.T) {
	refs := []db.PRRefs{
		{Repo: "acme/catalog", Number: 1, Head: "feat", Base: "main"},
		{Repo: "acme/connect", Number: 2, Head: "feat-ui", Base: "feat", StackBase: "feat"},
		{Repo: "acme/bolt", Number: 3, Head: "x", Base: "y", StackBase: "y"},
		{Repo: "acme/bolt", Number: 4, Head: "y", Base: "x", StackBase: "x"},
	}
	done := make(chan struct{})
	var of map[string]string
	var keys map[string][]string
	go func() { of, keys = nagStacks(refs, nil); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("nagStacks didn't return on a cycle")
	}
	if of["acme/connect#2"] != "" || of["acme/catalog#1"] != "" {
		t.Errorf("cross-repo link: %v", of)
	}
	if got := stackOfKeys(of, keys, "acme/bolt#3"); got != "acme/bolt#3,acme/bolt#4" {
		t.Errorf("cycle: %q", got)
	}
}
