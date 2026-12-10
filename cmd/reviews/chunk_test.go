package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// scratchRepo makes a repo with a base commit and a head commit on top; it returns the git dir and both SHAs.
func scratchRepo(t *testing.T) (gitDir, base, head string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=alice", "-c", "user.email=alice@example.com"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(p, s string) {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, p), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q", "-b", "main")
	write("svc/a.go", "package svc\n\nfunc A() int {\n\treturn 1\n}\n")
	write("go.sum", "example.com/x v1 h1:a\n")
	write("logo.bin", "\x00\x01old")
	git("add", "-A")
	git("commit", "-q", "-m", "base")
	base = git("rev-parse", "HEAD")
	write("svc/a.go", "package svc\n\nfunc A() int {\n\treturn 2\n}\n")
	write("svc/a_test.go", "package svc\n\nfunc TestA() {}\n")
	write("go.sum", "example.com/x v2 h1:b\n")
	write("logo.bin", "\x00\x01new")
	git("add", "-A")
	git("commit", "-q", "-m", "head")
	return filepath.Join(dir, ".git"), base, git("rev-parse", "HEAD")
}

func TestBuildChunksFromGit(t *testing.T) {
	gitDir, base, head := scratchRepo(t)
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	doc := buildChunks(gitDir, base, head, "", "acme/widgets", 12, now)
	if doc.Error != nil {
		t.Fatalf("error: %s", *doc.Error)
	}
	tl := doc.Totals.Lines
	if tl.Changed != 7 || tl.Review != 2 || tl.Fold != 3 || tl.Exclude != 2 || doc.Totals.Chunks.Exclude != 2 {
		t.Errorf("totals: %+v (chunks %+v)", tl, doc.Totals.Chunks)
	}
	if doc.Repo != "acme/widgets" || doc.Number != 12 || doc.BaseSHA != base || doc.HeadSHA != head {
		t.Errorf("document: %+v", doc)
	}

	// The runner's diff.patch gives the same chunks.
	cmd := exec.Command("git", "--git-dir="+gitDir, "diff", "--no-color", base, head)
	patch, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "diff.patch")
	if err := os.WriteFile(p, patch, 0o644); err != nil {
		t.Fatal(err)
	}
	fromFile := buildChunks(gitDir, base, head, p, "acme/widgets", 12, now)
	if fromFile.Error != nil || len(fromFile.Chunks) != len(doc.Chunks) || fromFile.Chunks[0].ContentHash != doc.Chunks[0].ContentHash {
		t.Errorf("--diff: %+v", fromFile)
	}

	// A diff.patch that doesn't match the SHAs fails the invariant against git's own count.
	if err := os.WriteFile(p, patch[:strings.Index(string(patch), "diff --git a/svc/a.go")], 0o644); err != nil {
		t.Fatal(err)
	}
	short := buildChunks(gitDir, base, head, p, "acme/widgets", 12, now)
	if short.Error == nil || !strings.HasPrefix(*short.Error, "line accounting mismatch") || len(short.Chunks) != 0 {
		t.Errorf("a short diff: %+v", short)
	}
}

func TestBuildChunksFailures(t *testing.T) {
	gitDir, base, _ := scratchRepo(t)
	now := time.Now()
	if d := buildChunks(gitDir, base, strings.Repeat("0", 40), "", "", 0, now); d.Error == nil || d.Chunks == nil {
		t.Errorf("unknown head: %+v", d)
	}
	if d := buildChunks(gitDir, base, base, "/nonexistent/diff.patch", "", 0, now); d.Error == nil {
		t.Errorf("unreadable --diff: %+v", d)
	}
	if d := buildChunks(t.TempDir(), base, base, "", "", 0, now); d.Error == nil {
		t.Errorf("not a git dir: %+v", d)
	}
}

func TestChunkCmdUsage(t *testing.T) {
	sha := strings.Repeat("a", 40)
	for _, args := range [][]string{
		{},
		{"--git-dir", "x", "--base-sha", "main", "--head-sha", sha},
		{"--git-dir", "x", "--base-sha", sha, "--head-sha", sha, "--repo", "../etc"},
		{"--git-dir", "x", "--base-sha", sha, "--head-sha", sha, "extra"},
		{"--git-dir", "x", "--base-sha", sha, "--head-sha", sha, "--number", "-1"},
		{"--nope"},
	} {
		if code := chunkCmd(args); code != 2 {
			t.Errorf("chunk %v: exit %d, want 2", args, code)
		}
	}
}
