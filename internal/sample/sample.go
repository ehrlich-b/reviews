// Package sample fills a database with the made-up pull requests of testdata/sample, so a UI can be built against a
// local server that syncs with nothing.
package sample

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/reviewsposted"
	reviewsync "github.com/ehrlich-b/reviews/internal/sync"
)

// Load stores the PRs of file (testdata/sample/prs.json) in store.
func Load(store *db.Store, file string) error {
	raw, err := os.ReadFile(file)
	if err != nil {
		return fmt.Errorf("sample: %w", err)
	}
	var in struct {
		Tickets       map[string]string `json:"tickets"`
		DefaultBranch string            `json:"default_branch"`
		PRs           []struct {
			Repo     string     `json:"repo"`
			Number   int        `json:"number"`
			Title    string     `json:"title"`
			Author   string     `json:"author"`
			HeadRef  string     `json:"head_ref"`
			BaseRef  string     `json:"base_ref"`
			HeadSHA  string     `json:"head_sha"`
			PushedAt string     `json:"pushed_at"`
			PostedAt *time.Time `json:"posted_at"`
			Draft    bool       `json:"draft"`
		} `json:"prs"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return fmt.Errorf("sample: %w", err)
	}
	var refs []db.PRRefs
	var posted []db.ReviewsPosted
	for _, p := range in.PRs {
		row := &db.PullRequest{Repo: p.Repo, Number: p.Number, Title: p.Title, Author: p.Author, Draft: p.Draft,
			URL: fmt.Sprintf("https://github.com/%s/pull/%d", p.Repo, p.Number), TriageBucket: "needs_review",
			CreatedAt: p.PushedAt, UpdatedAt: p.PushedAt, SyncedAt: p.PushedAt, LastCommitAt: &p.PushedAt, HeadSHA: &p.HeadSHA}
		if key := reviewsync.TicketKey(p.Title); key != "" {
			row.TicketKey = &key
		}
		if err := store.UpsertPR(row); err != nil {
			return fmt.Errorf("sample: %w", err)
		}
		ref := db.PRRefs{Repo: p.Repo, Number: p.Number, Head: p.HeadRef, Base: p.BaseRef, UpdatedAt: p.PushedAt, HeadSHA: p.HeadSHA}
		if p.BaseRef != in.DefaultBranch {
			ref.StackBase = p.BaseRef
		}
		refs = append(refs, ref)
		if p.PostedAt != nil {
			posted = append(posted, db.ReviewsPosted{Repo: strings.ToLower(p.Repo), Number: p.Number, Channel: "C1000001",
				FirstPostedAt: p.PostedAt.UTC().Format(reviewsposted.TimeFormat), TS: reviewsposted.SlackTS(*p.PostedAt)})
		}
	}
	if err := store.UpsertPRRefs(refs); err != nil {
		return fmt.Errorf("sample: %w", err)
	}
	if err := store.RecordReviewsPosted(posted, "", false); err != nil {
		return fmt.Errorf("sample: %w", err)
	}
	for key, title := range in.Tickets {
		if err := store.UpsertJiraIssue(key, title, "In Progress", nil, nil, "2026-01-12T15:00:00Z"); err != nil {
			return fmt.Errorf("sample: %w", err)
		}
	}
	return nil
}
