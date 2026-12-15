package sync

import (
	"strings"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/sets"
)

// catalog#2410 and #2411 are a posted stack. #2410 merges and GitHub retargets #2411 to main; in the same run one
// other closed PR can't be read, so the repo is incomplete.
func TestIncompleteSyncKeepsAStackWhole(t *testing.T) {
	s, store, f := giteaSyncer(t)
	setJSON(f, "/orgs/github/repos", []any{map[string]any{"id": 1, "name": "catalog", "default_branch": "main"}, map[string]any{"id": 2, "name": "broken"}})
	delete(f.fail, "/repos/github/broken/pulls")
	setJSON(f, "/repos/github/broken/issues/comments", []any{})
	setJSON(f, "/repos/github/catalog/issues/comments", []any{})
	pull := func(idx, n int, base, head, state, updated string) map[string]any {
		p := pullJSON(idx, n, "alice", state, "", "sha"+itoa(n), updated)
		p["body"] = strings.Replace(p["body"].(string), "(`main` ← `x`)", "(`"+base+"` ← `"+head+"`)", 1)
		p["base"] = map[string]any{"ref": base}
		i := itoa(idx)
		setJSON(f, "/repos/github/catalog/pulls/"+i, p)
		setJSON(f, "/repos/github/catalog/pulls/"+i+"/files", []any{})
		setJSON(f, "/repos/github/catalog/pulls/"+i+"/reviews", []any{})
		setJSON(f, "/repos/github/catalog/git/commits/sha"+itoa(n), map[string]any{"commit": map[string]any{"committer": map[string]any{"date": "2026-10-21T09:59:00Z"}}})
		return p
	}
	queue := func() map[string]string {
		prs, _ := store.ListPRs()
		refs, _ := store.ListPRRefs()
		post := time.Date(2026, 10, 21, 11, 0, 0, 0, time.UTC)
		in := sets.Input{Posted: map[string]time.Time{}, Now: time.Now()}
		for _, p := range prs {
			sp := sets.PR{Repo: p.Repo, Number: p.Number, Title: p.Title, HeadSHA: *p.HeadSHA}
			for _, r := range refs {
				if r.Repo == p.Repo && r.Number == p.Number {
					sp.HeadRef, sp.BaseRef, sp.DefaultBase = r.Head, r.Base, r.Base == "main"
				}
			}
			in.Posted[sp.Key()] = post
			in.PRs = append(in.PRs, sp)
		}
		out := map[string]string{}
		for _, s := range sets.Build(in) {
			var ns []string
			for _, m := range s.Targets {
				ns = append(ns, itoa(m.Number))
			}
			out[s.ID] = strings.Join(ns, "+") + "@" + s.Revision
		}
		return out
	}
	u := "2026-10-21T13:00:00Z"
	setJSON(f, "/repos/github/catalog/pulls", []any{pull(240, 2410, "main", "alice/l1", "open", u), pull(241, 2411, "alice/l1", "alice/l2", "open", u)})
	if _, err := s.Run(false, nil); err != nil {
		t.Fatal(err)
	}
	before := queue()
	v := time.Now().UTC().Format(time.RFC3339)
	setJSON(f, "/repos/github/catalog/pulls", []any{pull(241, 2411, "main", "alice/l2", "open", v)})
	setJSON(f, "/repos/github/catalog/pulls?closed", []any{pull(240, 2410, "main", "alice/l1", "closed", v), pull(242, 2412, "main", "z", "closed", v)})
	f.fail["/repos/github/catalog/pulls/242"] = true
	if _, err := s.Run(false, nil); err != nil {
		t.Fatal(err)
	}
	during := queue()
	delete(f.fail, "/repos/github/catalog/pulls/242")
	if _, err := s.Run(false, nil); err != nil {
		t.Fatal(err)
	}
	after := queue()
	for id, v := range during {
		if before[id] != v && after[id] != v {
			t.Errorf("set %s %s exists only while the repo is half synced (before %v, after %v)", id, v, before, after)
		}
	}
}
