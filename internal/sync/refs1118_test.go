package sync

import (
	"testing"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/giteaapi"
)

// bridgeHeaderBody is the bridge's header line for a GitHub PR.
func bridgeHeaderBody(repo string, n int, author, base, head string) string {
	return "> Mirror of GitHub [" + repo + "#" + itoa(n) + "](https://github.com/acme/" + repo + "/pull/" + itoa(n) + ") by @" + author +
		" (`" + base + "` ← `" + head + "`). The branch and this description follow GitHub; GitHub's comments and reviews are copied below. " +
		"Comments added here stay in Gitea; they are not posted to GitHub. Merge on GitHub; merging is turned off here.\n>\n> Snapshot: x\n\nbody"
}

func mirrorPull(repo string, n int, author, giteaBase, base, head string) giteaapi.Pull {
	p := giteaapi.Pull{Number: n + 1000, Title: "[#" + itoa(n) + "] t", Body: bridgeHeaderBody(repo, n, author, base, head), User: &giteaapi.User{Login: giteaBot},
		CreatedAt: "2026-11-12T13:00:00Z"}
	p.Head.Ref = "gh-pr/" + itoa(n)
	if giteaBase != "" {
		p.Base = &struct {
			Ref string `json:"ref"`
		}{Ref: giteaBase}
	}
	return p
}

func refsFor(p giteaapi.Pull, repo string) db.PRRefs {
	m := readMirrorPR("acme", repo, p, nil)
	r := &giteaRecord{mirror: m, stats: db.StatsPR{Repo: "acme/" + repo}}
	return r.refsOf("main", "2026-11-18T00:00:00Z")
}

// GitHub and the mirror agree on a stack of three: catalog#101 main ← ABC-11-settings-columns, catalog#102
// ABC-11-settings-columns ← ABC-12-permissions-flag and catalog#103 ABC-12-permissions-flag ← ABC-13-resolver, the
// same refs the bridge headers hold. The parse gives exactly those.
func TestMirrorRefsMatchGitHubOnAStack(t *testing.T) {
	for _, c := range []struct {
		n          int
		base, head string
		stack      string
	}{
		{101, "main", "ABC-11-settings-columns", ""},
		{102, "ABC-11-settings-columns", "ABC-12-permissions-flag", "ABC-11-settings-columns"},
		{103, "ABC-12-permissions-flag", "ABC-13-resolver", "ABC-12-permissions-flag"},
	} {
		r := refsFor(mirrorPull("catalog", c.n, "chet", c.base, c.base, c.head), "catalog")
		if r.Head != c.head || r.Base != c.base || r.StackBase != c.stack || r.Number != c.n {
			t.Errorf("catalog#%d: %+v", c.n, r)
		}
	}
}

// The header is GitHub's base now; the Gitea PR's base is GitHub's when the bridge created it. A PR stacked on
// another after it was mirrored (Gitea base main, header a branch) is a layer, and a PR GitHub retargeted to main
// before this binary first read it (header main, Gitea base the old branch) keeps its stack base.
func TestMirrorStackBaseFromHeaderOrGiteaBase(t *testing.T) {
	r := refsFor(mirrorPull("catalog", 102, "chet", "main", "ABC-11-settings-columns", "ABC-12-permissions-flag"), "catalog")
	if r.Base != "ABC-11-settings-columns" || r.StackBase != "ABC-11-settings-columns" {
		t.Errorf("stacked after mirroring: %+v, want base and stack base from the header", r)
	}
	r = refsFor(mirrorPull("catalog", 102, "chet", "ABC-11-settings-columns", "main", "ABC-12-permissions-flag"), "catalog")
	if r.Base != "main" || r.StackBase != "ABC-11-settings-columns" {
		t.Errorf("retargeted before first read: %+v, want base main and the Gitea base as the stack base", r)
	}
}
