package chunk

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// change is one made-up PR: files at base and at head (absent = no file), and paths made executable at head.
type change struct {
	base, head map[string]string
	exec       []string
}

// gitDiff commits base and head in a scratch repo and returns git diff base head as the runner writes it, so hunk
// headers carry git's own context lines.
func gitDiff(t *testing.T, c change) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=alice", "-c", "user.email=alice@example.com",
			"-c", "core.autocrlf=false", "-c", "core.fileMode=true"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	write := func(files map[string]string) {
		for p, s := range files {
			full := filepath.Join(dir, p)
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(s), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	git("init", "-q", "-b", "main")
	write(c.base)
	git("add", "-A")
	git("commit", "-q", "--allow-empty", "-m", "base")
	for p := range c.base {
		if _, ok := c.head[p]; !ok {
			git("rm", "-q", p)
		}
	}
	write(c.head)
	for _, p := range c.exec {
		if err := os.Chmod(filepath.Join(dir, p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	git("add", "-A")
	git("commit", "-q", "--allow-empty", "-m", "head")
	return git("diff", "--no-color", "HEAD~1", "HEAD")
}

func build(t *testing.T, c change) Document {
	t.Helper()
	return Build(Input{Repo: "acme/widgets", Number: 7, BaseSHA: strings.Repeat("a", 40), HeadSHA: strings.Repeat("b", 40),
		Diff: gitDiff(t, c), Base: Files(c.base), Head: Files(c.head), Now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)})
}

func mustOK(t *testing.T, d Document) {
	t.Helper()
	if d.Error != nil {
		t.Fatalf("error: %s", *d.Error)
	}
}

// find returns the chunks of path with this kind and symbol ("" matches a null symbol).
func find(d Document, path, kind, symbol string) []Chunk {
	var out []Chunk
	for _, c := range d.Chunks {
		s := ""
		if c.Symbol != nil {
			s = *c.Symbol
		}
		if c.Path == path && c.Kind == kind && s == symbol {
			out = append(out, c)
		}
	}
	return out
}

func one(t *testing.T, d Document, path, kind, symbol string) Chunk {
	t.Helper()
	cs := find(d, path, kind, symbol)
	if len(cs) != 1 {
		t.Fatalf("want one %s chunk %q in %s, got %d: %s", kind, symbol, path, len(cs), dump(d))
	}
	return cs[0]
}

func dump(d Document) string {
	b, _ := json.MarshalIndent(d.Chunks, "", " ")
	return string(b)
}

const serverBase = `// Package srv serves widgets.
package srv

import "fmt"

// Server holds the widgets.
type Server struct {
	name string
}

// handle answers one request.
func (s *Server) handle() string {
	a := 1
	b := 2
	return fmt.Sprint(a + b)
}

// List is a generic list.
type List[T any] struct{ items []T }

func (l *List[T]) Push(v T) {
	l.items = append(l.items, v)
}

var (
	limit = 10
	floor = 1
)

const greeting = "hi"

func init() {
	limit++
}

func helper() int { return 1 }

func init() {
	floor++
}

// Gone is deleted by the PR.
func Gone() int {
	return 42
}
`

func TestGoBoundaries(t *testing.T) {
	head := serverBase
	head = strings.Replace(head, `import "fmt"`, "import (\n\t\"fmt\"\n\t\"strings\"\n)", 1)                   // file-level
	head = strings.Replace(head, "// handle answers one request.", "// handle answers one request, twice.", 1) // doc comment
	head = strings.Replace(head, "\tb := 2\n", "\tb := 3\n", 1)                                                // method body
	head = strings.Replace(head, "l.items = append(l.items, v)", "l.items = append(l.items, v, v)", 1)         // generic method
	head = strings.Replace(head, "\tfloor = 1\n", "\tfloor = 2\n", 1)                                          // var block
	head = strings.Replace(head, "\tlimit++\n", "\tlimit += 2\n", 1)                                           // first init
	head = strings.Replace(head, "\tfloor++\n", "\tfloor += 2\n", 1)                                           // second init
	head = strings.Replace(head, "// Gone is deleted by the PR.\nfunc Gone() int {\n\treturn 42\n}\n", "", 1)  // deleted func
	head += "\nfunc Added() string { return strings.ToUpper(\"x\") }\n"
	d := build(t, change{base: map[string]string{"srv/server.go": serverBase}, head: map[string]string{"srv/server.go": head}})
	mustOK(t, d)

	m := one(t, d, "srv/server.go", "method", "(*Server).handle")
	if m.Added != 2 || m.Deleted != 2 || m.Class != ClassReview || m.Reason != "code" || *m.Lang != "go" {
		t.Errorf("method with its doc comment: %+v", m)
	}
	if m.Old == nil || m.New == nil || m.Old[0] != 11 || m.New[0] != 14 {
		t.Errorf("method extents start at the doc comment: old %v new %v", m.Old, m.New)
	}
	if g := one(t, d, "srv/server.go", "method", "(*List).Push"); g.Added != 1 || g.Deleted != 1 {
		t.Errorf("generic receiver: %+v", g)
	}
	if v := one(t, d, "srv/server.go", "decl", "limit"); v.Added != 1 || v.Deleted != 1 {
		t.Errorf("var block, named by its first name: %+v", v)
	}
	// The import block (4 lines for 1) and the blank line before Added.
	if f := one(t, d, "srv/server.go", "file", ""); f.Added != 5 || f.Deleted != 1 || f.New != nil || f.Symbol != nil {
		t.Errorf("imports are file-level, not folded: %+v", f)
	}
	g := one(t, d, "srv/server.go", "func", "Gone")
	if g.New != nil || g.Old == nil || g.Deleted != 4 || g.Added != 0 || g.Class != ClassReview {
		t.Errorf("deleted func: old range only: %+v", g)
	}
	if a := one(t, d, "srv/server.go", "func", "Added"); a.Old != nil || a.New == nil || a.Added != 1 {
		t.Errorf("added func: new range only: %+v", a)
	}
	inits := find(d, "srv/server.go", "func", "init")
	if len(inits) != 2 || inits[0].ID != inits[1].ID || inits[0].Ordinal != 1 || inits[1].Ordinal != 2 ||
		inits[0].ContentHash == inits[1].ContentHash {
		t.Fatalf("two inits: same id, ordinals 1 and 2, different content: %s", dump(d))
	}
	if m.Ordinal != 0 {
		t.Errorf("a unique id has ordinal 0, got %d", m.Ordinal)
	}
	if d.Totals.Lines.Changed != d.Totals.Lines.Review || d.Totals.Lines.Changed == 0 {
		t.Errorf("totals: %+v", d.Totals)
	}
}

// A name added to a const block keeps the block one chunk, with both extents and the id it had.
func TestGoBlockKeepsItsIdentity(t *testing.T) {
	base := "package flags\n\nconst (\n\tAlpha = \"a\"\n\tBeta = \"b\"\n)\n\nfunc Use() {}\n"
	head := strings.Replace(base, "\tBeta = \"b\"\n", "\tBeta = \"b\"\n\t// Gamma is new.\n\tGamma = \"g\"\n", 1)
	d := build(t, change{base: map[string]string{"flags/f.go": base}, head: map[string]string{"flags/f.go": head}})
	mustOK(t, d)
	c := one(t, d, "flags/f.go", "decl", "Alpha")
	if c.Old == nil || c.New == nil || c.Added != 2 || c.ID != idOf("flags/f.go", "decl", "Alpha") {
		t.Errorf("const block: %+v", c)
	}
	if len(d.Chunks) != 1 {
		t.Errorf("one chunk: %s", dump(d))
	}
}

func TestGoParseErrorFallsBackToHunks(t *testing.T) {
	base := "package srv\n\nfunc A() int {\n\treturn 1\n}\n\nfunc B() int {\n\treturn 2\n}\n"
	head := "package srv\n\nfunc A() int {\n\treturn 1 +\n}\n\nfunc B() int {\n\treturn zebraCanary\n}\n"
	d := build(t, change{base: map[string]string{"srv/a.go": base}, head: map[string]string{"srv/a.go": head}})
	mustOK(t, d)
	if len(d.Chunks) == 0 {
		t.Fatal("no chunks")
	}
	for _, c := range d.Chunks {
		if c.Kind != "hunks" || !strings.Contains(c.Reason, "go parse error on head: line ") ||
			!strings.HasPrefix(c.Reason, "code; ") || c.Class != ClassReview {
			t.Errorf("fallback chunk: %+v", c)
		}
	}
	b, _ := json.Marshal(d)
	if strings.Contains(string(b), "zebraCanary") || strings.Contains(string(b), "return 1 +") {
		t.Errorf("code text in the document: %s", b)
	}
}

func TestNoCodeTextInGoChunks(t *testing.T) {
	base := "package srv\n\nfunc A() string {\n\treturn \"x\"\n}\n"
	head := "package srv\n\nfunc A() string {\n\treturn \"zebra-canary\"\n}\n"
	d := build(t, change{base: map[string]string{"a.go": base}, head: map[string]string{"a.go": head}})
	mustOK(t, d)
	b, _ := json.Marshal(d)
	if strings.Contains(string(b), "zebra-canary") {
		t.Errorf("code text in the document: %s", b)
	}
}

func TestContentHashCoversTheWholeDeclaration(t *testing.T) {
	base := "package srv\n\nfunc A() int {\n\tx := 1\n\ty := 2\n\treturn x + y\n}\n"
	head1 := strings.Replace(base, "y := 2", "y := 3", 1)
	head2 := strings.Replace(head1, "x := 1", "x := 5", 1) // same changed line, the rest of the function moved too
	d1 := build(t, change{base: map[string]string{"a.go": base}, head: map[string]string{"a.go": head1}})
	d2 := build(t, change{base: map[string]string{"a.go": base}, head: map[string]string{"a.go": head2}})
	mustOK(t, d1)
	mustOK(t, d2)
	c1, c2 := one(t, d1, "a.go", "func", "A"), one(t, d2, "a.go", "func", "A")
	if c1.ID != c2.ID || c1.ContentHash == c2.ContentHash {
		t.Errorf("same declaration, different text: ids %s %s hashes %s %s", c1.ID, c2.ID, c1.ContentHash, c2.ContentHash)
	}
	again := build(t, change{base: map[string]string{"a.go": base}, head: map[string]string{"a.go": head1}})
	if one(t, again, "a.go", "func", "A").ContentHash != c1.ContentHash {
		t.Error("content_hash is not deterministic")
	}
}

func TestHunkGroupsByContext(t *testing.T) {
	var base strings.Builder
	base.WriteString("def first():\n")
	for i := 0; i < 20; i++ {
		fmt.Fprintf(&base, "    a%d = 1\n", i)
	}
	base.WriteString("\ndef second():\n")
	for i := 0; i < 20; i++ {
		fmt.Fprintf(&base, "    b%d = 1\n", i)
	}
	lines := strings.Split(base.String(), "\n")
	lines[9] = "    a8 = 2"   // in first(): context is "def first():"
	lines[19] = "    a18 = 2" // also first(), a separate hunk
	lines[37] = "    b14 = 2" // second()
	head := strings.Join(lines, "\n")
	d := build(t, change{base: map[string]string{"py/app.py": base.String()}, head: map[string]string{"py/app.py": head}})
	mustOK(t, d)
	hs := find(d, "py/app.py", "hunks", "")
	if len(hs) != 2 {
		t.Fatalf("two contexts are two chunks: %s", dump(d))
	}
	first := hs[0]
	if len(first.Hunks) != 2 || first.Added != 2 || first.Deleted != 2 || *first.Lang != "python" {
		t.Errorf("two hunks with one context are one chunk: %+v", first)
	}
	if first.New == nil || first.New[0] != first.Hunks[0].NewStart {
		t.Errorf("extent spans the hunks: %+v", first)
	}
	if s := hs[1]; s.Added != 1 || s.ID == first.ID {
		t.Errorf("second: %+v", s)
	}
	if first.ID != idOf("py/app.py", "def first():") || first.Ordinal != 0 {
		t.Errorf("the id still comes from the header context: %+v", first)
	}
}

func TestHunksWithoutContextStandAlone(t *testing.T) {
	var base strings.Builder
	for i := 0; i < 30; i++ {
		fmt.Fprintf(&base, "  - item%d\n", i)
	}
	lines := strings.Split(base.String(), "\n")
	lines[1] = "  - first"
	lines[25] = "  - last"
	d := build(t, change{base: map[string]string{"list.yaml": base.String()}, head: map[string]string{"list.yaml": strings.Join(lines, "\n")}})
	mustOK(t, d)
	cs := find(d, "list.yaml", "hunks", "")
	if len(cs) != 2 || cs[0].ID != cs[1].ID || cs[0].Ordinal != 1 || cs[1].Ordinal != 2 || len(cs[0].Hunks) != 1 {
		t.Errorf("hunks with no context: one chunk each, ordinals on the shared id: %s", dump(d))
	}
}

func TestRenameAndMode(t *testing.T) {
	body := "#!/bin/sh\necho one\necho two\necho three\necho four\necho five\n"
	d := build(t, change{
		base: map[string]string{"old/run.sh": body, "tool.sh": "#!/bin/sh\necho hi\n", "x.go": "package x\n\nfunc F() int { return 1 }\n\nfunc G() {}\n"},
		head: map[string]string{"new/run.sh": body, "tool.sh": "#!/bin/sh\necho hi\n", "x_test.go": "package x\n\nfunc F() int { return 1 }\n\nfunc G() { _ = 1 }\n"},
		exec: []string{"tool.sh"},
	})
	mustOK(t, d)
	r := one(t, d, "new/run.sh", "rename", "")
	if r.Class != ClassReview || r.Added+r.Deleted != 0 || r.OldPath == nil || *r.OldPath != "old/run.sh" ||
		r.Reason != "renamed old/run.sh → new/run.sh" {
		t.Errorf("rename with no line changes: %+v", r)
	}
	m := one(t, d, "tool.sh", "mode", "")
	if m.Class != ClassReview || m.Reason != "mode 100644 → 100755" || m.Added+m.Deleted != 0 {
		t.Errorf("mode change: %+v", m)
	}
	// A rename into a test file keeps a review chunk for the move; its edits follow the test rules.
	if r := one(t, d, "x_test.go", "rename", ""); r.Class != ClassReview || *r.OldPath != "x.go" {
		t.Errorf("x.go → x_test.go: %+v", r)
	}
	g := one(t, d, "x_test.go", "func", "G")
	if g.OldPath == nil || *g.OldPath != "x.go" || g.Old == nil || g.New == nil {
		t.Errorf("a renamed file's chunks carry old_path and both extents: %+v", g)
	}
}

func TestTestFolding(t *testing.T) {
	code := map[string]string{"a.go": "package a\n\nfunc A() int { return 1 }\n"}
	codeHead := map[string]string{"a.go": "package a\n\nfunc A() int { return 2 }\n"}
	testBase := "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {\n\tt.Log(1)\n}\n"
	addOnly := testBase + "\nfunc TestB(t *testing.T) {\n\tt.Log(2)\n}\n"
	withDelete := strings.Replace(addOnly, "t.Log(1)", "t.Log(3)", 1)
	merge := func(a, b map[string]string) map[string]string {
		out := map[string]string{}
		for k, v := range a {
			out[k] = v
		}
		for k, v := range b {
			out[k] = v
		}
		return out
	}

	// Additions only, in a PR with review-class code: fold.
	d := build(t, change{base: merge(code, map[string]string{"a_test.go": testBase}), head: merge(codeHead, map[string]string{"a_test.go": addOnly})})
	mustOK(t, d)
	if c := one(t, d, "a_test.go", "func", "TestB"); c.Class != ClassFold || c.Reason != "new test code" {
		t.Errorf("a new test function: %+v", c)
	}
	// A test chunk that deletes a line: review. The new function beside it still folds.
	d = build(t, change{base: merge(code, map[string]string{"a_test.go": testBase}), head: merge(codeHead, map[string]string{"a_test.go": withDelete})})
	mustOK(t, d)
	if c := one(t, d, "a_test.go", "func", "TestA"); c.Class != ClassReview || c.Reason != "change to existing test code" {
		t.Errorf("test deletion: %+v", c)
	}
	if c := one(t, d, "a_test.go", "func", "TestB"); c.Class != ClassFold {
		t.Errorf("a new test beside a changed one: %+v", c)
	}
	// A test-only PR: review, even for additions.
	d = build(t, change{base: merge(code, map[string]string{"a_test.go": testBase}), head: merge(code, map[string]string{"a_test.go": addOnly})})
	mustOK(t, d)
	if c := one(t, d, "a_test.go", "func", "TestB"); c.Class != ClassReview || c.Reason != "test change in a PR with no review-class code" {
		t.Errorf("test-only PR: %+v", c)
	}
	// Docs don't count as review-class code: a docs-and-tests PR keeps its tests review.
	d = build(t, change{base: map[string]string{"a_test.go": testBase, "README.md": "x\n"}, head: map[string]string{"a_test.go": addOnly, "README.md": "y\n"}})
	mustOK(t, d)
	if c := one(t, d, "a_test.go", "func", "TestB"); c.Class != ClassReview {
		t.Errorf("tests with only docs beside them: %+v", c)
	}
}

func TestGeneratedHeader(t *testing.T) {
	gen := "// Code generated by widgetgen. DO NOT EDIT.\n\npackage api\n\nfunc A() int { return 1 }\n"
	plain := "package api\n\nfunc A() int { return 1 }\n"
	d := build(t, change{
		base: map[string]string{"api/a_gen.go": gen, "api/b.go": plain},
		head: map[string]string{"api/a_gen.go": strings.Replace(gen, "1", "2", 1), "api/b.go": strings.Replace(gen, "1", "2", 1),
			"api/c_gen.go": gen},
	})
	mustOK(t, d)
	if c := one(t, d, "api/a_gen.go", "func", "A"); c.Class != ClassExclude || c.Reason != "generated header on base" {
		t.Errorf("header on base: %+v", c)
	}
	for _, c := range d.Chunks {
		if c.Path == "api/b.go" && c.Class != ClassReview {
			t.Errorf("a PR that adds the header itself is not excluded: %+v", c)
		}
		if c.Path == "api/c_gen.go" && (c.Class != ClassFold || c.Reason != "generated header on a new file") {
			t.Errorf("a new file with the header folds: %+v", c)
		}
	}
}

func TestBinaryAndEmptyFiles(t *testing.T) {
	d := build(t, change{
		base: map[string]string{"img/logo.dat": "\x00\x01\x02old", "a.go": "package a\n"},
		head: map[string]string{"img/logo.dat": "\x00\x01\x02new", "pkg/__init__.py": "", "a.go": "package a\n\nvar X = 1\n"},
	})
	mustOK(t, d)
	b := one(t, d, "img/logo.dat", "file", "")
	if b.Class != ClassExclude || b.Reason != "binary" || b.Added+b.Deleted != 0 {
		t.Errorf("binary: %+v", b)
	}
	if e := one(t, d, "pkg/__init__.py", "file", ""); e.Reason != "code; empty file added" || e.Class != ClassReview {
		t.Errorf("empty file added: %+v", e)
	}
	d = build(t, change{base: map[string]string{"gone.txt": "", "a.go": "package a\n"}, head: map[string]string{"a.go": "package b\n"}})
	mustOK(t, d)
	if e := one(t, d, "gone.txt", "file", ""); e.Reason != "docs; empty file deleted" {
		t.Errorf("empty file deleted: %+v", e)
	}
}

func TestInvariant(t *testing.T) {
	c := change{base: map[string]string{"a.go": "package a\n"}, head: map[string]string{"a.go": "package a\n\nvar X = 1\n"}}
	diff := gitDiff(t, c)
	in := Input{Diff: diff, Base: Files(c.base), Head: Files(c.head)}
	right := 2
	in.ExpectedLines = &right
	if d := Build(in); d.Error != nil || d.Totals.Lines.Changed != 2 {
		t.Fatalf("matching count: %+v", d)
	}
	wrong := 3
	in.ExpectedLines = &wrong
	d := Build(in)
	if d.Error == nil || !strings.HasPrefix(*d.Error, "line accounting mismatch: ") || len(d.Chunks) != 0 ||
		d.Totals.Lines.Changed != 0 {
		t.Fatalf("a mismatch emits no chunks and sets error: %+v", d)
	}
	b, _ := json.Marshal(d)
	if !strings.Contains(string(b), `"chunks":[]`) {
		t.Errorf("chunks must be an empty list, not null: %s", b)
	}
}

func TestFailures(t *testing.T) {
	for name, in := range map[string]Input{
		"diff past the file": {Diff: "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1,2 @@\n package a\n+var X = 1\n",
			Base: Files{"a.go": "package a\n"}, Head: Files{"a.go": "package a\n"}},
		"missing head file": {Diff: "diff --git a/a.txt b/a.txt\n--- a/a.txt\n+++ b/a.txt\n@@ -1 +1 @@\n-x\n+y\n",
			Base: Files{"a.txt": "x\n"}, Head: Files{}},
		"short hunk": {Diff: "diff --git a/a.txt b/a.txt\n--- a/a.txt\n+++ b/a.txt\n@@ -1,3 +1,3 @@\n-x\n+y\n",
			Base: Files{"a.txt": "x\n"}, Head: Files{"a.txt": "y\n"}},
		"no readers": {Diff: ""},
	} {
		if d := Build(in); d.Error == nil || len(d.Chunks) != 0 {
			t.Errorf("%s: want an error document, got %+v", name, d)
		}
	}
	if d := Build(Input{Diff: "", Base: Files{}, Head: Files{}}); d.Error != nil || len(d.Chunks) != 0 {
		t.Errorf("an empty diff is no chunks and no error: %+v", d)
	}
}

func TestDocumentShape(t *testing.T) {
	d := build(t, change{base: map[string]string{"a.go": "package a\n"}, head: map[string]string{"a.go": "package a\n\nvar X = 1\n"}})
	mustOK(t, d)
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"chunker_version", "repo", "number", "base_sha", "head_sha", "diff_source", "computed_at", "totals", "chunks", "error"} {
		if _, ok := m[k]; !ok {
			t.Errorf("document has no %s", k)
		}
	}
	if m["diff_source"] != "git merge-base" || m["computed_at"] != "2026-01-02T03:04:05Z" || m["repo"] != "acme/widgets" {
		t.Errorf("document: %s", b)
	}
	c := m["chunks"].([]any)[0].(map[string]any)
	for _, k := range []string{"id", "ordinal", "content_hash", "path", "old_path", "lang", "kind", "symbol", "new", "old", "hunks", "added", "deleted", "class", "reason"} {
		if _, ok := c[k]; !ok {
			t.Errorf("chunk has no %s", k)
		}
	}
	h := c["hunks"].([]any)[0].(map[string]any)
	for _, k := range []string{"old_start", "old_lines", "new_start", "new_lines"} {
		if _, ok := h[k]; !ok {
			t.Errorf("hunk has no %s", k)
		}
	}
}

// A test chunk folds only when it has no base side. Add-only edits to an existing test change what it checks.
func TestTestFoldNeedsNoBaseSide(t *testing.T) {
	code := "package a\n\nfunc A() int { return 1 }\n"
	codeHead := "package a\n\nfunc A() int { return 2 }\n"
	testBase := "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {\n\tt.Log(1)\n}\n\nfunc TestGone(t *testing.T) {\n\tt.Log(9)\n}\n"
	// TestA gains a skip (nothing deleted), TestGone is deleted, TestB is new; the file gains a build constraint.
	testHead := "//go:build ignore\n\n" + strings.Replace(strings.Replace(testBase, "\tt.Log(1)\n", "\tt.Skip()\n\tt.Log(1)\n", 1),
		"\nfunc TestGone(t *testing.T) {\n\tt.Log(9)\n}\n", "", 1) + "\nfunc TestB(t *testing.T) {\n\tt.Log(2)\n}\n" +
		"\nfunc TestMain(m *testing.M) {}\n\nfunc init() {}\n"
	newTest := "package a\n\nimport \"testing\"\n\nfunc TestN(t *testing.T) {\n\tt.Log(3)\n}\n"
	tsBase := "it('a', () => {\n  expect(1).toBe(1);\n});\n"
	tsHead := "it('a', () => {\n  return;\n  expect(1).toBe(1);\n});\n"
	brokenNew := "package a\n\nfunc TestBroken( {\n"
	brokenBase := "package a\n\nfunc X() {}\n"
	d := build(t, change{
		base: map[string]string{"a.go": code, "a_test.go": testBase, "web/a.test.ts": tsBase, "old_test.go": brokenBase},
		head: map[string]string{"a.go": codeHead, "a_test.go": testHead, "web/a.test.ts": tsHead, "new_test.go": newTest,
			"web/b.test.ts": tsBase, "broken_test.go": brokenNew, "old_test.go": brokenBase + "func Y( {\n"},
	})
	mustOK(t, d)
	const existing = "change to existing test code"
	if c := one(t, d, "a_test.go", "func", "TestA"); c.Class != ClassReview || c.Reason != existing || c.Deleted != 0 {
		t.Errorf("an added t.Skip() in an existing test: %+v", c)
	}
	if c := one(t, d, "a_test.go", "file", ""); c.Class != ClassReview || c.Reason != existing {
		t.Errorf("an added build constraint in an existing test file: %+v", c)
	}
	if c := one(t, d, "a_test.go", "func", "TestGone"); c.Class != ClassReview || c.Reason != existing || c.New != nil {
		t.Errorf("a deleted test: %+v", c)
	}
	if c := one(t, d, "a_test.go", "func", "TestB"); c.Class != ClassFold || c.Reason != "new test code" || c.Old != nil {
		t.Errorf("a new test in an existing file: %+v", c)
	}
	for _, name := range []string{"TestMain", "init"} {
		if c := one(t, d, "a_test.go", "func", name); c.Class != ClassReview || c.Reason != existing || c.Old != nil {
			t.Errorf("a new %s changes every test in the package: %+v", name, c)
		}
	}
	for _, c := range d.Chunks {
		switch c.Path {
		case "new_test.go", "web/b.test.ts", "broken_test.go":
			if c.Class != ClassFold || !strings.HasPrefix(c.Reason, "new test code") {
				t.Errorf("a whole new test file folds: %+v", c)
			}
		case "web/a.test.ts", "old_test.go":
			if c.Class != ClassReview || !strings.HasPrefix(c.Reason, existing) {
				t.Errorf("outside Go declarations, only a whole new file folds: %+v", c)
			}
		}
	}
	if len(find(d, "new_test.go", "file", "")) != 1 || len(find(d, "broken_test.go", "hunks", "")) != 1 ||
		len(find(d, "old_test.go", "hunks", "")) != 1 {
		t.Errorf("missing chunks: %s", dump(d))
	}
}

func TestGeneratedHeaderRemoved(t *testing.T) {
	gen := "// Code generated by widgetgen. DO NOT EDIT.\n\npackage api\n\nfunc A() int { return 1 }\n"
	d := build(t, change{
		base: map[string]string{"api/a_gen.go": gen, "api/b_gen.go": gen, "api/c_gen.go": gen, "api/code.go": "package api\n"},
		head: map[string]string{
			"api/a_gen.go": strings.Replace(strings.Replace(gen, "// Code generated by widgetgen. DO NOT EDIT.\n\n", "", 1), "1", "2", 1),
			"api/b_gen.go": strings.Replace(gen, "1", "2", 1),
			"api/code.go":  "package api\n",
		},
	})
	mustOK(t, d)
	var removed, kept, deleted int
	for _, c := range d.Chunks {
		switch c.Path {
		case "api/a_gen.go":
			removed++
			if c.Class != ClassReview || c.Reason != "generated header removed" {
				t.Errorf("header on base only: %+v", c)
			}
		case "api/b_gen.go":
			kept++
			if c.Class != ClassExclude || c.Reason != "generated header on base" {
				t.Errorf("header on both sides: %+v", c)
			}
		case "api/c_gen.go":
			deleted++
			if c.Class != ClassExclude || c.Reason != "generated header on base" {
				t.Errorf("a deleted generated file: %+v", c)
			}
		}
	}
	if removed == 0 || kept == 0 || deleted == 0 {
		t.Errorf("missing chunks: %s", dump(d))
	}
}

// A hunk group's context is a source line (in YAML, often key: value): it must not reach the document.
func TestNoCodeTextInHunkChunks(t *testing.T) {
	var base strings.Builder
	base.WriteString("token: zebra-canary-secret\n")
	for i := 0; i < 20; i++ {
		fmt.Fprintf(&base, "  - item%d\n", i)
	}
	head := strings.Replace(base.String(), "  - item15\n", "  - item15b\n", 1)
	in := change{base: map[string]string{"conf.yaml": base.String()}, head: map[string]string{"conf.yaml": head}}
	diff := gitDiff(t, in)
	if !strings.Contains(diff, "@@ token: zebra-canary-secret") {
		t.Fatalf("the test needs git to write the key line as hunk context:\n%s", diff)
	}
	d := build(t, in)
	mustOK(t, d)
	c := one(t, d, "conf.yaml", "hunks", "")
	if c.Symbol != nil || c.ID != idOf("conf.yaml", "token: zebra-canary-secret") {
		t.Errorf("symbol must be null, id still from the context: %+v", c)
	}
	b, _ := json.Marshal(d)
	if strings.Contains(string(b), "zebra-canary") {
		t.Errorf("code text in the document: %s", b)
	}
}
