package sync

import (
	"encoding/json"
	"fmt"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/giteaapi"
)

// StoredPR is what the stored Gitea rows say about one GitHub PR: its title and each changed file's lines
// (additions + deletions), as of the head the files were last read at.
type StoredPR struct {
	Title     string
	FileLines map[string]int
}

// StoredPRs reads the stored Gitea rows of repos ("owner/name") back into GitHub's numbering, the way the sync
// does (a native PR wins over its mirror, an open row over a closed one), keyed "owner/name#123". It reads only
// the database: no Gitea call.
func StoredPRs(store *db.Store, repos []string) (map[string]StoredPR, error) {
	out := map[string]StoredPR{}
	native, open := map[string]bool{}, map[string]bool{}
	for _, full := range repos {
		rows, err := store.ListGiteaPRs(full)
		if err != nil {
			return nil, fmt.Errorf("stored PRs %s: %w", full, err)
		}
		name := full
		if i := len(full) - len(shortRepo(full)); i > 0 {
			name = full[i:]
		}
		for _, row := range rows {
			var p giteaapi.Pull
			if json.Unmarshal([]byte(row.Pull), &p) != nil {
				continue
			}
			var acts []db.GiteaActivity
			if p.User == nil || p.User.Login != giteaBot {
				if acts, err = store.ListGiteaActivity(row.Repo, row.Idx); err != nil {
					return nil, fmt.Errorf("stored PRs %s!%d: %w", full, row.Idx, err)
				}
			}
			m := readMirrorPR("", name, p, acts)
			if m.Number == 0 {
				continue
			}
			key := fmt.Sprintf("%s#%d", full, m.Number)
			var files []giteaapi.File
			json.Unmarshal([]byte(row.Files), &files)
			// One row per PR: a row with files wins over one without; otherwise as storeRecords keeps one.
			if prev, dup := out[key]; dup {
				had, has := len(prev.FileLines) > 0, len(files) > 0
				if had && !has || had == has && (native[key] || !m.Native && open[key]) {
					continue
				}
			}
			sp := StoredPR{Title: m.Title, FileLines: map[string]int{}}
			for _, f := range files {
				sp.FileLines[f.Filename] += f.Additions + f.Deletions
			}
			out[key], native[key], open[key] = sp, m.Native, row.Open
		}
	}
	return out, nil
}

func shortRepo(full string) string {
	for i := len(full) - 1; i >= 0; i-- {
		if full[i] == '/' {
			return full[i+1:]
		}
	}
	return full
}
