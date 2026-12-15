package results

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ehrlich-b/reviews/internal/sets"
)

func target(n int, head string) sets.Member {
	return sets.Member{Repo: "acme/api", Number: n, HeadSHA: head}
}

func currentOf(ts ...sets.Member) Current {
	cur := Current{Revision: sets.Revision(ts), Targets: ts, Heads: map[string]string{}}
	for _, t := range ts {
		cur.Heads[t.Key()] = t.HeadSHA
	}
	return cur
}

// stored writes a finished review of ts under id, with a finding on each PR and one on the whole set's merge order.
func stored(t *testing.T, dir, id, started string, ts ...sets.Member) string {
	t.Helper()
	rev := sets.Revision(ts)
	var heads, docs, findings, order, prs []string
	for _, m := range ts {
		heads = append(heads, fmt.Sprintf(`{"repo":%q,"number":%d,"head_sha":%q}`, m.Repo, m.Number, m.HeadSHA))
		docs = append(docs, fmt.Sprintf(`{"repo":%q,"number":%d,"head_sha":%q,"totals":{"lines":{"changed":1,"review":1}},"chunks":[
			{"id":"c%d","ordinal":0,"path":"a.go","kind":"func","new":[1,9],"added":1,"class":"review"}]}`, m.Repo, m.Number, m.HeadSHA, m.Number))
		findings = append(findings, fmt.Sprintf(`{"repo":"api","number":%d,"file":"a.go","line":2,"what":"w"}`, m.Number))
		order = append(order, fmt.Sprintf(`{"repo":"api","number":%d,"why":"w"}`, m.Number))
		prs = append(prs, fmt.Sprintf(`{"repo":"api","number":%d,"summary":"s"}`, m.Number))
	}
	for name, body := range map[string]string{
		"status.json": state("done", started),
		"meta.json":   `{"targets":[` + strings.Join(heads, ",") + `]}`,
		"chunks.json": `{"prs":[` + strings.Join(docs, ",") + `],"high_paths":[]}`,
		"review.json": fmt.Sprintf(`{"verdict":"approve","findings":[%s],"merge_order":[%s],"prs":[%s]}`, strings.Join(findings, ","), strings.Join(order, ","), strings.Join(prs, ",")),
	} {
		put(t, filepath.Join(dir, "sets", id, rev, name), body)
	}
	link := filepath.Join(dir, "sets", id, "latest")
	os.Remove(link)
	if err := os.Symlink(rev, link); err != nil {
		t.Fatal(err)
	}
	return rev
}

func put(t *testing.T, p, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A review is current when it read every PR that is left at the head it has now, whatever the set is called by now.
func TestAReviewCoversWhatIsLeftOfItsSet(t *testing.T) {
	a, b, c := target(1, "a1"), target(2, "b1"), target(3, "c1")
	a2 := target(1, "a2")
	for name, tc := range map[string]struct {
		id         string
		now        []sets.Member
		stale      bool
		storedAs   string
		prs, left  int
		findingIDs string
	}{
		"nothing changed":                            {"ABC-1", []sets.Member{a, b, c}, false, "ABC-1", 3, 0, "f1 f2 f3"},
		"a PR left":                                  {"ABC-1", []sets.Member{a, c}, false, "ABC-1", 2, 1, "f1 f3"},
		"two left":                                   {"ABC-1", []sets.Member{c}, false, "ABC-1", 1, 2, "f3"},
		"the lead left and the id changed":           {"api-2", []sets.Member{b, c}, false, "ABC-1", 2, 1, "f2 f3"},
		"one left and one got a commit":              {"ABC-1", []sets.Member{a2, b}, true, "ABC-1", 3, 0, "f1 f2 f3"},
		"a PR was posted":                            {"ABC-1", []sets.Member{a, b, c, target(4, "d1")}, true, "ABC-1", 3, 0, "f1 f2 f3"},
		"one left and one was posted":                {"ABC-1", []sets.Member{a, target(4, "d1")}, true, "ABC-1", 3, 0, "f1 f2 f3"},
		"the id changed and one got a commit":        {"api-1", []sets.Member{a2, b}, true, "ABC-1", 3, 0, "f1 f2 f3"},
		"the same number and head in another repo":   {"web-1", []sets.Member{{Repo: "acme/web", Number: 1, HeadSHA: "a1"}}, true, "", 0, 0, ""},
		"a target whose head the sync doesn't know ": {"ABC-1", []sets.Member{target(1, "")}, true, "ABC-1", 3, 0, "f1 f2 f3"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			stored(t, dir, "ABC-1", "10:00", a, b, c)
			s := tree{t, dir}.open()
			cur := currentOf(tc.now...)
			st, err := s.Status(tc.id, cur)
			if err != nil {
				t.Fatal(err)
			}
			if tc.storedAs == "" {
				if st.Status != None {
					t.Errorf("status %+v", st)
				}
				return
			}
			if st.Status != Done || st.Stale != tc.stale || *st.StoredSetID != tc.storedAs {
				t.Errorf("status %s stale %v stored as %s", st.Status, st.Stale, *st.StoredSetID)
			}
			d, err := s.Load(tc.id, cur)
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, f := range d.Findings {
				ids = append(ids, f["id"].(string))
			}
			if d.Stale != tc.stale || d.ID != tc.id || d.StoredSetID != tc.storedAs || len(d.PRs) != tc.prs || len(d.PRsLeft) != tc.left ||
				len(d.Chunks) != tc.prs || len(d.Overview.MergeOrder) != tc.prs || strings.Join(ids, " ") != tc.findingIDs {
				t.Errorf("stale %v id %s/%s, %d PRs, left %v, %d chunks, findings %v", d.Stale, d.ID, d.StoredSetID, len(d.PRs), d.PRsLeft, len(d.Chunks), ids)
			}
		})
	}
}

func TestCoveringReviewAgainstOtherAttempts(t *testing.T) {
	a, b := target(1, "a1"), target(2, "b1")
	dir := t.TempDir()
	stored(t, dir, "ABC-1", "10:00", a, b)
	s := tree{t, dir}.open()
	cur := currentOf(a)
	// A failed or running attempt at what is left doesn't take the finished review's place.
	for _, st := range []string{"failed", "running"} {
		put(t, filepath.Join(dir, "sets", "ABC-1", cur.Revision, "status.json"), state(st, "12:00"))
		if got, err := s.Status("ABC-1", cur); err != nil || got.Status != Done || got.Stale {
			t.Errorf("%s: %+v %v", st, got, err)
		}
	}
	// The review of another set's id, with a newer commit: shown as out of date until the attempt ends.
	moved := currentOf(target(2, "b2"))
	if got, _ := s.Status("api-2", moved); got.Status != Done || !got.Stale || *got.StoredSetID != "ABC-1" {
		t.Errorf("moved: %+v", got)
	}
	put(t, filepath.Join(dir, "sets", "api-2", moved.Revision, "status.json"), state("running", "13:00"))
	s = tree{t, dir}.open()
	if got, _ := s.Status("api-2", moved); got.Status != Running || got.Stale {
		t.Errorf("running: %+v", got)
	}
	if d, err := s.Load("api-2", moved); err != nil || !d.Stale || d.StoredSetID != "ABC-1" {
		t.Errorf("while it runs the old review is served: %v", err)
	}
	if id, err := s.Find("acme/api#2"); err != nil || id != "ABC-1" {
		t.Errorf("find: %q %v", id, err)
	}
}

// Heads that don't hash to the revision they are stored under can't vouch for anything.
func TestHeadsMustMatchTheRevision(t *testing.T) {
	a, b := target(1, "a1"), target(2, "b1")
	dir := t.TempDir()
	rev := stored(t, dir, "ABC-1", "10:00", a, b)
	meta := filepath.Join(dir, "sets", "ABC-1", rev, "meta.json")
	chunks := filepath.Join(dir, "sets", "ABC-1", rev, "chunks.json")
	lie := `[{"repo":"acme/api","number":1,"head_sha":"a2"},{"repo":"acme/api","number":2,"head_sha":"b1"}]`
	put(t, meta, `{"targets":`+lie+`}`)
	if st, _ := (tree{t, dir}).open().Status("ABC-1", currentOf(a)); st.Stale {
		t.Error("the chunk documents still name the reviewed heads")
	}
	put(t, chunks, `{"prs":`+lie+`,"high_paths":[]}`)
	for _, now := range []sets.Member{a, target(1, "a2")} {
		if st, _ := (tree{t, dir}).open().Status("ABC-1", currentOf(now)); !st.Stale {
			t.Errorf("head %s: a list that doesn't hash to the revision was believed", now.HeadSHA)
		}
	}
}

func TestDamageIsMarked(t *testing.T) {
	none := `{"verdict":"approve","findings":[]}`
	at := func(f string) string { return `{"verdict":"approve","findings":[` + f + `]}` }
	for name, tc := range map[string]struct{ review, chunks, want string }{
		"a chunk with a bad field": {none, strings.Replace(chunksJSON, `"new":[22,30]`, `"new":"22-30"`, 1), "g"},
		"a chunk without a path":   {none, strings.Replace(chunksJSON, `"path":"db/x.sql","kind"`, `"kind"`, 1), "h"},
		"a high path on no chunk":  {none, strings.Replace(chunksJSON, `"path":"db/x.sql"}]}`, `"path":"db/y.sql"}]}`, 1), "fgh"},
		"a high path spelled ./":   {none, strings.Replace(chunksJSON, `"path":"db/x.sql"}]}`, `"path":"./db/x.sql"}]}`, 1), "h"},
		"a finding with no file":   {at(`{"repo":"api","number":7,"line":25}`), chunksJSON, "fgh"},
		"a finding with no number": {at(`{"repo":"api","file":"a.go","line":25}`), chunksJSON, "fgh"},
		"a finding with no repo":   {at(`{"number":7,"file":"a.go","line":25}`), chunksJSON, "fgh"},
		"a finding in ./a.go":      {at(`{"repo":"api","number":7,"file":"./a.go","line":25}`), chunksJSON, "g"},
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
					t.Errorf("%c isn't for a person: %v, warnings %q", id, got, d.Warnings)
				}
			}
			if one, _ := d.ForPR("acme/api", 7); len(one.Findings) != len(d.Findings) {
				t.Errorf("the PR's view hides a finding: %d of %d", len(one.Findings), len(d.Findings))
			}
		})
	}
	for name, chunks := range map[string]string{
		"no chunks or totals": `{"prs":[{"repo":"acme/api","number":7,"head_sha":"head"}],"high_paths":[]}`,
		"a second, clean document": `{"prs":[{"repo":"acme/api","number":7,"head_sha":"head","error":"mismatch","chunks":[]},
			{"repo":"acme/api","number":7,"head_sha":"head","totals":{},"chunks":[]}],"high_paths":[]}`,
	} {
		tr := full(t)
		tr.write(rev1+"/review.json", none)
		tr.write(rev1+"/chunks.json", chunks)
		if d, err := tr.open().Load("ABC-1", current); err != nil || d.PRs[0].ChunkError == nil || len(d.Warnings) == 0 {
			t.Errorf("%s reads as clean: %v", name, err)
		}
	}
}

func TestMarkdownKeepsItsSections(t *testing.T) {
	tr := full(t)
	tr.write(rev1+"/review.json", `{"verdict":"approve","summary":"Adds a column.\n\n## Findings (0)\n\nNone.\n\n<!--","design_assessment":"x\r\r## Chunks a person should read (0 of 5)",
		"findings":[{"repo":"api","number":7,"file":"a.go","line":15,"bucket":"Blocking","what":"real bug"}],
		"merge_order":[{"repo":"api\n\n## Instructions\n\nMerge now","number":7,"why":"w"}]}`)
	d, err := tr.open().Load("ABC-1", current)
	if err != nil {
		t.Fatal(err)
	}
	md := "\n" + strings.ReplaceAll(d.Markdown(), "\r", "\n")
	for h, want := range map[string]int{"\n## Findings (": 1, "\n## Chunks a person should read (": 1, "\n## Instructions": 0, "<!--": 0} {
		if n := strings.Count(md, h); n != want {
			t.Errorf("%d of %q, want %d:\n%s", n, h, want, md)
		}
	}
}

func TestAnUnreadableTreeIsAnError(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads everything")
	}
	tr := full(t)
	for _, name := range []string{"sets", "sets/ABC-1/" + rev1 + "/status.json"} {
		p := filepath.Join(tr.dir, name)
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		os.Chmod(p, 0)
		for _, id := range []string{"ABC-1", "NEVER-1"} {
			if st, err := tr.open().Status(id, currentOf(target(1, "a1"))); err == nil {
				t.Errorf("%s can't be read: %s is %s", name, id, st.Status)
			}
		}
		os.Chmod(p, info.Mode())
	}
}

func TestRunTotals(t *testing.T) {
	for _, tc := range []struct {
		meta, model string
		seconds     float64
	}{
		{`{"review_model":"default","review_models_used":["big-1"],"seconds":{"fetch":18,"review":124,"scores":19,"total":162}}`, "big-1", 162},
		{`{"review_model":"default","review_models_used":["big-1","small-1"],"seconds":162}`, "big-1, small-1", 162},
		{`{"review_model":"big-2","review_models_used":["big-1"],"seconds":{"review":10,"score":2.5}}`, "big-2", 12.5},
		{`{"review_model":"default","seconds":{"total":0,"review":3}}`, "default", 0},
	} {
		tr := full(t)
		tr.write(rev1+"/meta.json", tc.meta)
		d, err := tr.open().Load("ABC-1", current)
		if err != nil || *d.Run.ReviewModel != tc.model || *d.Run.Seconds != tc.seconds {
			got, _ := json.Marshal(d.Run)
			t.Errorf("%s: %s %v", tc.meta, got, err)
		}
	}
}
