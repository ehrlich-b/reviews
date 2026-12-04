package server

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/nag"
	"github.com/ehrlich-b/reviews/internal/stats"
	reviewsync "github.com/ehrlich-b/reviews/internal/sync"
)

// nagAuthoredRow is one author's line in /nag's "Open authored PRs": their open, non-draft policy-repo PRs.
type nagAuthoredRow struct {
	Login             string
	Open              int
	Posted            string  // of those, posted in #reviews since the start date; "-" without the gate
	AvgDays           float64 // mean age since opened
	Oldest, OldestURL string
	OldestDays        float64
	Bar               int // AvgDays as a percent of the largest average, for the inline bar
}

// authoredRows is the "Open authored PRs" section: one row per author (LOGIN_ALIASES applied, bots left out) with
// open, non-draft PRs in the policy repos, by average age since opened, oldest first. posted is the #reviews gate,
// nil when it isn't configured or can't be read.
func authoredRows(prs []*db.PullRequest, inPolicy func(string) bool, posted *nag.Posted, now time.Time) []nagAuthoredRow {
	type acc struct {
		n, posted int
		total     float64
		oldest    time.Time
		oldestPR  string
		oldestURL string
	}
	by := map[string]*acc{}
	for _, pr := range prs {
		if !inPolicy(pr.Repo) || pr.Draft {
			continue
		}
		var f nag.Facts
		if pr.Facts != nil {
			_ = json.Unmarshal([]byte(*pr.Facts), &f)
		}
		author := pr.Author
		if f.Author != "" {
			author = f.Author
		}
		author = stats.Canonical(author)
		if author == "" || f.AuthorKind == "bot" || f.AuthorKind == "unknown-author" || reviewsync.ReviewerKind(author, "") != "human" {
			continue
		}
		opened := f.CreatedAt
		if opened.IsZero() {
			opened = parseTime(pr.CreatedAt)
		}
		if opened.IsZero() {
			continue
		}
		a := by[author]
		if a == nil {
			a = &acc{}
			by[author] = a
		}
		a.n++
		a.total += now.Sub(opened).Hours() / 24
		if a.oldest.IsZero() || opened.Before(a.oldest) {
			a.oldest, a.oldestPR, a.oldestURL = opened, fmt.Sprintf("%s#%d", stats.ShortRepo(pr.Repo), pr.Number), pr.URL
		}
		if posted != nil && posted.Allows(fmt.Sprintf("%s#%d", pr.Repo, pr.Number)) {
			a.posted++
		}
	}
	var out []nagAuthoredRow
	var maxAvg float64
	for l, a := range by {
		r := nagAuthoredRow{Login: l, Open: a.n, AvgDays: a.total / float64(a.n), Oldest: a.oldestPR, OldestURL: a.oldestURL,
			OldestDays: now.Sub(a.oldest).Hours() / 24, Posted: "-"}
		if posted != nil {
			r.Posted = fmt.Sprint(a.posted)
		}
		if r.AvgDays > maxAvg {
			maxAvg = r.AvgDays
		}
		out = append(out, r)
	}
	for i := range out {
		if maxAvg > 0 {
			out[i].Bar = int(100*out[i].AvgDays/maxAvg + 0.5)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].AvgDays != out[j].AvgDays {
			return out[i].AvgDays > out[j].AvgDays
		}
		return strings.ToLower(out[i].Login) < strings.ToLower(out[j].Login)
	})
	return out
}
