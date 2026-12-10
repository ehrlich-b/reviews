package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ehrlich-b/reviews/internal/chunk"
)

var (
	shaRe     = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
	repoArgRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9][A-Za-z0-9_.-]*$`)
)

// chunkCmd prints one PR head's chunk document. Base and head files are read from the git directory; the diff is
// --diff (the runner's diff.patch) or git diff BASE HEAD. Exit 2 on bad arguments; a chunking failure is a
// document with error set and exit 0, so the caller stores it either way.
func chunkCmd(args []string) int {
	fs := flag.NewFlagSet("chunk", flag.ContinueOnError)
	gitDir := fs.String("git-dir", "", "git directory holding both SHAs (a bare clone works)")
	baseSHA := fs.String("base-sha", "", "the merge base of the PR's base branch and its head")
	headSHA := fs.String("head-sha", "", "the PR head")
	diffFile := fs.String("diff", "", "the diff from base to head (default: git diff BASE HEAD)")
	repo := fs.String("repo", "", "owner/name, recorded in the document")
	number := fs.Int("number", 0, "PR number, recorded in the document")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	// The review runner checks a binary for "usage: reviews chunk" before calling it (an older release would start
	// its server on "chunk"), so this line keeps that text.
	usage := func(msg string) int {
		fmt.Fprintf(os.Stderr, "reviews chunk: %s\nusage: reviews chunk --git-dir DIR --base-sha SHA --head-sha SHA [--diff FILE] [--repo OWNER/NAME --number N]\n", msg)
		return 2
	}
	switch {
	case fs.NArg() > 0:
		return usage("unexpected arguments")
	case *gitDir == "":
		return usage("--git-dir is required")
	case !shaRe.MatchString(*baseSHA) || !shaRe.MatchString(*headSHA):
		return usage("--base-sha and --head-sha must be full hex SHAs")
	case *repo != "" && !repoArgRe.MatchString(*repo):
		return usage("--repo must be owner/name")
	case *number < 0:
		return usage("--number must be positive")
	}

	doc := buildChunks(*gitDir, *baseSHA, *headSHA, *diffFile, *repo, *number, time.Now())
	out, err := json.Marshal(doc)
	if err != nil {
		fmt.Fprintf(os.Stderr, "reviews chunk: encode: %v\n", err)
		return 1
	}
	if _, err := os.Stdout.Write(append(out, '\n')); err != nil {
		fmt.Fprintf(os.Stderr, "reviews chunk: write: %v\n", err)
		return 1
	}
	if doc.Error != nil {
		fmt.Fprintf(os.Stderr, "reviews chunk: %s\n", *doc.Error)
	}
	return 0
}

func buildChunks(gitDir, base, head, diffFile, repo string, number int, now time.Time) chunk.Document {
	in := chunk.Input{Repo: repo, Number: number, BaseSHA: base, HeadSHA: head, Now: now}
	fail := func(err error) chunk.Document {
		in.Diff, in.Base, in.Head = "", chunk.Files{}, chunk.Files{}
		doc := chunk.Build(in)
		msg := err.Error()
		doc.Error = &msg
		return doc
	}
	g := &gitRepo{dir: gitDir}
	if diffFile != "" {
		b, err := os.ReadFile(diffFile)
		if err != nil {
			return fail(fmt.Errorf("read diff: %w", err))
		}
		in.Diff = string(b)
	} else {
		b, err := g.run("diff", "--no-color", "--no-ext-diff", "--no-textconv", "--src-prefix=a/", "--dst-prefix=b/", base, head)
		if err != nil {
			return fail(err)
		}
		in.Diff = string(b)
	}
	expected, err := g.numstatLines(base, head)
	if err != nil {
		return fail(err)
	}
	in.ExpectedLines = &expected
	cat, err := g.catFile()
	if err != nil {
		return fail(err)
	}
	defer cat.close()
	in.Base, in.Head = cat.side(base), cat.side(head)
	return chunk.Build(in)
}

type gitRepo struct{ dir string }

func (g *gitRepo) cmd(args ...string) *exec.Cmd {
	c := exec.Command("git", append([]string{"--git-dir=" + g.dir}, args...)...)
	c.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	return c
}

func (g *gitRepo) run(args ...string) ([]byte, error) {
	var stderr bytes.Buffer
	c := g.cmd(args...)
	c.Stderr = &stderr
	out, err := c.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// numstatLines is the diff's additions plus deletions as git counts them, binary files left out.
func (g *gitRepo) numstatLines(base, head string) (int, error) {
	out, err := g.run("diff", "--numstat", "--no-ext-diff", "--no-textconv", "-z", base, head)
	if err != nil {
		return 0, err
	}
	total := 0
	recs := strings.Split(string(out), "\x00")
	for i := 0; i < len(recs); i++ {
		r := recs[i]
		if r == "" {
			continue
		}
		f := strings.SplitN(r, "\t", 3)
		if len(f) < 3 {
			return 0, fmt.Errorf("git diff --numstat: unexpected record")
		}
		if f[2] == "" {
			i += 2 // a rename: the old and new paths follow as their own records
		}
		if f[0] == "-" {
			continue
		}
		a, err1 := strconv.Atoi(f[0])
		d, err2 := strconv.Atoi(f[1])
		if err1 != nil || err2 != nil {
			return 0, fmt.Errorf("git diff --numstat: unexpected counts")
		}
		total += a + d
	}
	return total, nil
}

// catFile reads blobs through one git cat-file --batch process.
type catFile struct {
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Reader
}

func (g *gitRepo) catFile() (*catFile, error) {
	c := g.cmd("cat-file", "--batch")
	in, err := c.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("git cat-file: %w", err)
	}
	out, err := c.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("git cat-file: %w", err)
	}
	c.Stderr = os.Stderr
	if err := c.Start(); err != nil {
		return nil, fmt.Errorf("git cat-file: %w", err)
	}
	return &catFile{cmd: c, in: in, out: bufio.NewReader(out)}, nil
}

func (c *catFile) close() {
	c.in.Close()
	c.cmd.Wait()
}

func (c *catFile) read(rev, path string) ([]byte, error) {
	if strings.ContainsAny(path, "\n") {
		return nil, fmt.Errorf("path with a newline")
	}
	if _, err := fmt.Fprintf(c.in, "%s:%s\n", rev, path); err != nil {
		return nil, fmt.Errorf("git cat-file: %w", err)
	}
	header, err := c.out.ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("git cat-file: %w", err)
	}
	f := strings.Fields(header)
	if len(f) == 2 && f[1] == "missing" {
		return nil, chunk.ErrNotFound
	}
	if len(f) != 3 {
		return nil, fmt.Errorf("git cat-file: unexpected header")
	}
	if f[1] != "blob" {
		// A submodule or a directory: drain it and report it as not a file.
		n, _ := strconv.Atoi(f[2])
		if _, err := io.CopyN(io.Discard, c.out, int64(n)+1); err != nil {
			return nil, fmt.Errorf("git cat-file: %w", err)
		}
		return nil, fmt.Errorf("%s is a %s, not a file", path, f[1])
	}
	n, err := strconv.Atoi(f[2])
	if err != nil {
		return nil, fmt.Errorf("git cat-file: unexpected size")
	}
	buf := make([]byte, n+1)
	if _, err := io.ReadFull(c.out, buf); err != nil {
		return nil, fmt.Errorf("git cat-file: %w", err)
	}
	return buf[:n], nil
}

type catSide struct {
	c   *catFile
	rev string
}

func (s catSide) ReadFile(path string) ([]byte, error) { return s.c.read(s.rev, path) }

func (c *catFile) side(rev string) chunk.Reader { return catSide{c: c, rev: rev} }
