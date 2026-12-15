package results

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/ehrlich-b/reviews/internal/sets"
)

const (
	rev1 = "111111111111"
	rev2 = "222222222222"
	rev3 = "333333333333"
)

type tree struct {
	t   *testing.T
	dir string
}

func (tr tree) write(name, body string) {
	tr.t.Helper()
	p := filepath.Join(tr.dir, "sets", "ABC-1", name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		tr.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		tr.t.Fatal(err)
	}
}

func (tr tree) link(target string) {
	tr.t.Helper()
	p := filepath.Join(tr.dir, "sets", "ABC-1", "latest")
	os.Remove(p)
	if err := os.Symlink(target, p); err != nil {
		tr.t.Fatal(err)
	}
}

func (tr tree) open() *Store {
	tr.t.Helper()
	s, err := Open(tr.dir)
	if err != nil {
		tr.t.Fatal(err)
	}
	tr.t.Cleanup(func() { s.Close() })
	return s
}

func state(s, started string) string {
	return fmt.Sprintf(`{"status":%q,"started_at":"2026-01-12T%s:00Z","finished_at":null,"error":null}`, s, started)
}

const (
	reviewJSON = `{"summary":"s","verdict":"approve","prs":[{"repo":"api","number":7,"summary":"p"}],
		"findings":[
			{"repo":"api","number":7,"file":"a.go","line":15,"bucket":"Nit","what":"in f"},
			{"repo":"api","number":7,"file":"a.go","line":99,"what":"nowhere"},
			{"repo":"acme/api","number":7,"file":"a_test.go","line":3,"what":"in a folded chunk"},
			{"repo":"api","number":8,"file":"a.go","line":15,"what":"another PR"}],
		"merge_order":[{"repo":"api","number":7,"why":"w"}]}`
	chunksJSON = `{"prs":[{"repo":"acme/api","number":7,"base_sha":"base","head_sha":"head","error":null,
		"totals":{"lines":{"changed":40,"review":30,"fold":10,"exclude":0}},"chunks":[
			{"id":"f","ordinal":0,"path":"a.go","kind":"func","symbol":"f","new":[10,20],"old":null,"hunks":[{"old_start":1,"old_lines":0,"new_start":1,"new_lines":40}],"added":11,"deleted":0,"class":"review","later":"kept"},
			{"id":"g","ordinal":0,"path":"a.go","kind":"func","symbol":"g","new":[22,30],"old":null,"hunks":[],"added":9,"deleted":0,"class":"review"},
			{"id":"h","ordinal":0,"path":"db/x.sql","kind":"hunks","new":[1,50],"hunks":[{"new_start":1,"new_lines":5},{"new_start":40,"new_lines":10}],"added":10,"deleted":0,"class":"review"},
			{"id":"t","ordinal":0,"path":"a_test.go","kind":"func","new":[1,5],"added":5,"deleted":0,"class":"fold"},
			{"id":"u","ordinal":0,"path":"b_test.go","kind":"func","new":[1,5],"added":5,"deleted":0,"class":"fold"}]}],
		"high_paths":[{"repo":"acme/api","number":7,"path":"db/x.sql"}]}`
)

func scoreOf(id, level, needs, why string) string {
	return fmt.Sprintf(`{"repo":"acme/api","number":7,"chunk_id":%q,"ordinal":0,"risk":%q,"security":"low","performance":"low","design":"low","needs_human":%s,"why":%q}`, id, level, needs, why)
}

func scoresOf(s ...string) string {
	return `{"axes":["risk","security","performance","design"],"scorer_model":"m","scores":[` + strings.Join(s, ",") + `]}`
}

func full(t *testing.T) tree {
	tr := tree{t, t.TempDir()}
	tr.write(rev1+"/status.json", state("done", "10:00"))
	tr.write(rev1+"/review.json", reviewJSON)
	tr.write(rev1+"/chunks.json", chunksJSON)
	tr.write(rev1+"/scores.json", scoresOf(scoreOf("f", "low", "false", "fine"), scoreOf("g", "low", "false", "simple"), scoreOf("h", "low", "false", "a column")))
	tr.write(rev1+"/meta.json", `{"review_model":"big","seconds":{"review":10,"score":2.5},"cost_usd":1.5}`)
	tr.link(rev1)
	return tr
}

var current = Current{Revision: rev1, Heads: map[string]string{"acme/api#7": "head"},
	Targets: []sets.Member{{Repo: "acme/api", Number: 7, HeadSHA: "head"}}}

// needs is each chunk a person must read, with why.
func needs(d *Document) map[string]string {
	out := map[string]string{}
	for _, c := range d.Chunks {
		if c["needs_human"] == true {
			out[c["id"].(string)] = c["needs_human_why"].(string)
		}
	}
	return out
}

func TestLoadJoinsAndMarks(t *testing.T) {
	d, err := full(t).open().Load("ABC-1", current)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []any{"f", nil, "t", nil} {
		if got := d.Findings[i]["chunk_id"]; got != want {
			t.Errorf("finding %d sits on %v, want %v", i+1, got, want)
		}
	}
	if d.Findings[0]["repo"] != "acme/api" || d.Findings[0]["id"] != "f1" || d.Overview.MergeOrder[0]["repo"] != "acme/api" {
		t.Errorf("short repo names weren't completed: %v %v", d.Findings[0], d.Overview.MergeOrder)
	}
	got := needs(d)
	if len(got) != 3 || !strings.Contains(got["f"], "f1") || !strings.Contains(got["h"], "high-risk path") || !strings.Contains(got["t"], "f3") {
		t.Errorf("for a person: %v", got)
	}
	if d.Chunks[0]["later"] != "kept" || d.Chunks[1]["needs_human_why"] != "simple" {
		t.Errorf("stored fields or the scorer's reason were lost: %v", d.Chunks[:2])
	}
	if d.Stale || len(d.PRs) != 1 || d.PRs[0].Lines.NeedsHuman != 26 || d.PRs[0].Summary != "p" {
		t.Errorf("prs: %+v", d.PRs)
	}
	if *d.Run.Seconds != 12.5 || *d.Run.CostUSD != 1.5 || *d.Run.ReviewModel != "big" || *d.Run.ScorerModel != "m" {
		t.Errorf("run: %+v", d.Run)
	}
}

// Every kind of missing or damaged score still serves the review, and can only add chunks for a person.
func TestScoresMissingOrDamaged(t *testing.T) {
	ok := scoreOf("g", "low", "false", "")
	for name, tc := range map[string]struct {
		body  string
		wantG bool
	}{
		"good":             {scoresOf(ok), false},
		"the scorer asks":  {scoresOf(scoreOf("g", "low", "true", "")), true},
		"absent":           {"", true},
		"corrupt":          {`{"scores":[`, true},
		"not an object":    {`[]`, true},
		"partial":          {scoresOf(scoreOf("f", "low", "false", "")), true},
		"unknown level":    {scoresOf(scoreOf("g", "extreme", "false", "")), true},
		"needs_human null": {scoresOf(scoreOf("g", "low", "null", "")), true},
		"scored twice":     {scoresOf(ok, scoreOf("g", "high", "false", "")), true},
		"one bad entry":    {scoresOf(`7`, `{"chunk_id":3}`, ok), false},
		"another ordinal":  {scoresOf(strings.Replace(ok, `"ordinal":0`, `"ordinal":1`, 1)), true},
	} {
		t.Run(name, func(t *testing.T) {
			tr := full(t)
			if tc.body == "" {
				os.Remove(filepath.Join(tr.dir, "sets", "ABC-1", rev1, "scores.json"))
			} else {
				tr.write(rev1+"/scores.json", tc.body)
			}
			d, err := tr.open().Load("ABC-1", current)
			if err != nil {
				t.Fatal(err)
			}
			got := needs(d)
			if _, marked := got["g"]; marked != tc.wantG {
				t.Errorf("g for a person: %v, want %v (%v)", marked, tc.wantG, got)
			}
			if got["h"] == "" || got["f"] == "" || len(d.Findings) != 4 {
				t.Errorf("lost a mark or a finding: %v", got)
			}
		})
	}
}

func TestDamagedChunks(t *testing.T) {
	tr := full(t)
	tr.write(rev1+"/chunks.json", `{"prs":[`)
	d, err := tr.open().Load("ABC-1", current)
	if err != nil || len(d.Findings) != 4 || len(d.Warnings) == 0 || d.PRs[0].ChunkError == nil || d.PRs[0].Repo != "acme/api" {
		t.Fatalf("a review without chunks: %v %+v", err, d)
	}
	tr.write(rev1+"/chunks.json", strings.Replace(chunksJSON, `"high_paths"`, `"other"`, 1))
	if d, err = tr.open().Load("ABC-1", current); err != nil || needs(d)["g"] == "" {
		t.Errorf("no high-path list: g must go to a person (%v)", err)
	}
	tr.write(rev1+"/review.json", `{`)
	if _, err = tr.open().Load("ABC-1", current); err == nil || errors.Is(err, ErrNoReview) {
		t.Errorf("a corrupt review: %v", err)
	}
}

// Files that parse but are damaged may add marks and warnings, never take a mark away.
func TestDamageNeverClears(t *testing.T) {
	one := func(f string) string { return `{"verdict":"approve","findings":[` + f + `]}` }
	for name, tc := range map[string]struct {
		review, chunks string
		want           string // chunks that must go to a person
	}{
		"empty review":         {`{}`, chunksJSON, "fgh"},
		"null review":          {`null`, chunksJSON, "fgh"},
		"no findings list":     {`{"verdict":"approve"}`, chunksJSON, "fgh"},
		"a line as text":       {one(`{"repo":"api","number":7,"file":"a.go","line":"15"}`), chunksJSON, "fgh"},
		"no line":              {one(`{"repo":"api","number":7,"file":"a.go","line":null}`), chunksJSON, "fgh"},
		"a number as text":     {one(`{"repo":"api","number":"7","file":"a.go","line":15}`), chunksJSON, "fgh"},
		"not an object":        {one(`7`), chunksJSON, "fgh"},
		"a null high path":     {one(``), strings.Replace(chunksJSON, `"high_paths":[`, `"high_paths":[null,`, 1), "fgh"},
		"a nameless high path": {one(``), strings.Replace(chunksJSON, `"path":"db/x.sql"}]`, `"file":"db/x.sql"}]`, 1), "fgh"},
		"lost chunks":          {one(``), strings.Replace(chunksJSON, `"changed":40`, `"changed":41`, 1), "h"},
	} {
		t.Run(name, func(t *testing.T) {
			tr := full(t)
			tr.write(rev1+"/review.json", tc.review)
			tr.write(rev1+"/chunks.json", tc.chunks)
			d, err := tr.open().Load("ABC-1", current)
			if err != nil {
				t.Fatal(err)
			}
			got := needs(d)
			for _, id := range tc.want {
				if got[string(id)] == "" {
					t.Errorf("%c isn't for a person: %v", id, got)
				}
			}
			if len(d.Warnings) == 0 || (name == "lost chunks") != (d.PRs[0].ChunkError != nil) {
				t.Errorf("warnings %v, chunk error %v", d.Warnings, d.PRs[0].ChunkError)
			}
		})
	}
}

func TestPRsComeFromEverySource(t *testing.T) {
	cur := current
	cur.Targets = append([]sets.Member{{Repo: "acme/web", Number: 3}}, cur.Targets...)
	d, err := full(t).open().Load("ABC-1", cur)
	if err != nil || len(d.PRs) != 2 || d.PRs[1].Repo != "acme/web" || d.PRs[1].ChunkError == nil || len(d.Warnings) == 0 {
		t.Errorf("a target the files forgot: %v %+v", err, d.PRs)
	}
	// The owner was renamed after the review.
	cur.Targets = []sets.Member{{Repo: "newco/api", Number: 7}}
	cur.Revision = rev2
	if d, err = full(t).open().Load("ABC-1", cur); err != nil || len(d.PRs) != 1 || d.Findings[0]["chunk_id"] != "f" {
		t.Errorf("a renamed owner: %v %+v", err, d.PRs)
	}
	// The set is gone, but its PR is open elsewhere with a newer head.
	d, err = full(t).open().Load("ABC-1", Current{Heads: map[string]string{"acme/api#7": "newer"}})
	if err != nil || !d.Stale || !strings.Contains(d.Markdown(), "**Out of date:**") {
		t.Errorf("a moved PR of a closed set isn't stale: %v", err)
	}
}

func TestBadStatusFiles(t *testing.T) {
	tr := full(t)
	tr.write(rev1+"/status.json", `{"status":"done","started_at":7,"finished_at":""}`)
	if st, err := tr.open().Status("ABC-1", Current{Revision: rev1}); err != nil || st.Status != Done || st.FinishedAt != nil {
		t.Errorf("a bad time: %+v %v", st, err)
	}
	p := filepath.Join(tr.dir, "sets", "ABC-1", rev1, "status.json")
	os.Remove(p)
	os.Mkdir(p, 0o755)
	if st, err := tr.open().Status("ABC-1", Current{Revision: rev1}); err != nil || st.Status != Failed {
		t.Errorf("an unreadable status: %+v %v", st, err)
	}
}

func TestPlace(t *testing.T) {
	file := strings.Replace(chunksJSON, `"path":"a.go","kind":"func","symbol":"f","new":[10,20],"old":null,"hunks":[{"old_start":1,"old_lines":0,"new_start":1,"new_lines":40}]`,
		`"path":"gone.go","kind":"func","symbol":"f","new":null,"old":[10,20],"hunks":[{"old_start":10,"old_lines":11,"new_start":0,"new_lines":0}]`, 1)
	gone := strings.Replace(chunksJSON, `"symbol":"g","new":[22,30],"old":null,"hunks":[]`,
		`"symbol":"g","new":null,"old":[22,30],"hunks":[{"old_start":20,"old_lines":12,"new_start":21,"new_lines":4}]`, 1)
	mode := strings.Replace(chunksJSON, `{"id":"u","ordinal":0,`, `{"id":"m","ordinal":0,"path":"run.sh","kind":"mode","hunks":[],"class":"review"},{"id":"u","ordinal":0,`, 1)
	for _, tc := range []struct {
		chunks, file string
		line         any
		want         any
	}{
		{chunksJSON, "a.go", 10, "f"},
		{chunksJSON, "a.go", 21, nil},
		{chunksJSON, "a.go", nil, nil},        // two chunks in the file: no telling which
		{chunksJSON, "db/x.sql", nil, "h"},    // the file's only chunk
		{chunksJSON, "db/x.sql", 45, "h"},     // the second hunk
		{chunksJSON, "db/x.sql", 20, nil},     // between two hunks: unchanged code
		{chunksJSON, "other/a.go", 12, nil},   // another file
		{chunksJSON, "a.go", `"twelve"`, nil}, // not a line
		{gone, "a.go", 22, "g"},               // a deleted function, at the head lines of its hunk
		{mode, "run.sh", 1, "m"},              // a chunk without lines
		{file, "gone.go", 12, "f"},            // a deleted file has only old lines
	} {
		tr := full(t)
		line := "null"
		if tc.line != nil {
			line = fmt.Sprint(tc.line)
		}
		tr.write(rev1+"/chunks.json", tc.chunks)
		tr.write(rev1+"/review.json", fmt.Sprintf(`{"findings":[{"repo":"api","number":7,"file":%q,"line":%s}]}`, tc.file, line))
		d, err := tr.open().Load("ABC-1", current)
		if err != nil {
			t.Fatal(err)
		}
		if got := d.Findings[0]["chunk_id"]; got != tc.want {
			t.Errorf("%s:%s sits on %v, want %v", tc.file, line, got, tc.want)
		}
	}
}

func TestWhichRevision(t *testing.T) {
	tr := full(t)
	s := tr.open()
	check := func(what, cur, status, rev string, stale bool) {
		t.Helper()
		st, err := s.Status("ABC-1", Current{Revision: cur})
		got := ""
		if st.Revision != nil {
			got = *st.Revision
		}
		if err != nil || st.Status != status || got != rev || st.Stale != stale {
			t.Errorf("%s: %s %s stale=%v (%v), want %s %s stale=%v", what, st.Status, got, st.Stale, err, status, rev, stale)
		}
	}
	check("current", rev1, Done, rev1, false)
	check("moved on", rev2, Done, rev1, true)
	check("closed", "", Done, rev1, false)
	tr.write(rev2+"/status.json", state("running", "11:00"))
	check("the new revision is running", rev2, Running, rev2, false)
	if d, err := s.Load("ABC-1", Current{Revision: rev2}); err != nil || d.Revision != rev1 || !d.Stale {
		t.Errorf("while it runs, the old review is served as stale: %v", err)
	}
	tr.write(rev2+"/status.json", `{"status":`)
	check("damaged status", rev2, Failed, rev2, false)

	// Pushed back to an earlier head: that revision's review is current again, whatever latest says.
	tr.write(rev2+"/status.json", state("done", "11:00"))
	tr.write(rev2+"/review.json", `{}`)
	tr.link(rev2)
	if d, err := s.Load("ABC-1", current); err != nil || d.Revision != rev1 || d.Stale {
		t.Errorf("back to rev1: %v", err)
	}
	// Without a usable latest, the newest finished one.
	for _, target := range []string{"../../../elsewhere/" + rev1, "/elsewhere/" + rev1, rev3, "../XYZ-9/" + rev1} {
		tr.link(target)
		if d, err := s.Load("ABC-1", Current{Revision: rev3}); err != nil || d.Revision != rev2 {
			t.Errorf("latest -> %s: %v", target, err)
		}
	}
	tr.link(filepath.Join(tr.dir, "sets", "ABC-1", rev1))
	if d, err := s.Load("ABC-1", Current{Revision: rev3}); err != nil || d.Revision != rev1 {
		t.Errorf("an absolute link to a revision beside it: %v", err)
	}
	if st, err := s.Status("XYZ-9", Current{Revision: rev1}); err != nil || st.Status != None {
		t.Errorf("an unknown set: %v %v", st, err)
	}
}

func TestNothingOutsideTheTree(t *testing.T) {
	outside := tree{t, t.TempDir()}
	outside.write(rev1+"/status.json", state("done", "10:00"))
	outside.write(rev1+"/review.json", `{"summary":"secret"}`)
	secret := filepath.Join(outside.dir, "sets", "ABC-1")

	tr := tree{t, t.TempDir()}
	if err := os.MkdirAll(filepath.Join(tr.dir, "sets"), 0o755); err != nil {
		t.Fatal(err)
	}
	// The whole set directory is a link out of the tree.
	if err := os.Symlink(secret, filepath.Join(tr.dir, "sets", "ABC-1")); err != nil {
		t.Fatal(err)
	}
	if d, err := tr.open().Load("ABC-1", current); err == nil {
		t.Errorf("followed a set directory out of the tree: %+v", d.Overview)
	}
	// One file is a link out of the tree, or a pipe that nobody writes.
	tr = full(t)
	p := filepath.Join(tr.dir, "sets", "ABC-1", rev1, "review.json")
	os.Remove(p)
	if err := os.Symlink(filepath.Join(secret, rev1, "review.json"), p); err != nil {
		t.Fatal(err)
	}
	if d, err := tr.open().Load("ABC-1", current); err == nil {
		t.Errorf("followed review.json out of the tree: %+v", d.Overview)
	}
	os.Remove(p)
	if err := syscall.Mkfifo(p, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.open().Load("ABC-1", current); err == nil {
		t.Error("read a pipe")
	}
	for _, id := range []string{"..", ".", "", "a/b", "../sets/ABC-1", "ABC-1/" + rev1, strings.Repeat("a", 101)} {
		if _, err := full(t).open().Load(id, current); !errors.Is(err, ErrNoReview) {
			t.Errorf("id %q: %v", id, err)
		}
	}
	if _, err := Open(filepath.Join(tr.dir, "missing")); err == nil {
		t.Error("a missing tree opened")
	}
}

func TestMarkdownEscapes(t *testing.T) {
	tr := full(t)
	tr.write(rev1+"/chunks.json", strings.ReplaceAll(chunksJSON, "db/x.sql", "db/a (1)#`x`.md"))
	tr.write(rev1+"/review.json", `{"summary":"s","findings":[{"repo":"api","number":7,"file":"a.go","line":15,"what":"one\n## two"}]}`)
	d, err := tr.open().Load("ABC-1", current)
	if err != nil {
		t.Fatal(err)
	}
	md := d.Markdown()
	for _, want := range []string{"[`db/a (1)#x.md`](https://github.com/acme/api/blob/head/db/a%20%281%29%23%60x%60.md?plain=1#L1-L50)", "- What: one ## two\n"} {
		if !strings.Contains(md, want) {
			t.Errorf("no %q in:\n%s", want, md)
		}
	}
}
