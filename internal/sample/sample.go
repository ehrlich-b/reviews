// Package sample fills a database with the made-up pull requests of testdata/sample, so a UI can be built against a
// local server that syncs with nothing.
package sample

import (
	"crypto/sha256"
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

// SignIn puts email on a team and gives it an access token that works for a year, without a sign-in: "rva_" and whatever the
// caller likes.
func SignIn(store *db.Store, email, token string) error {
	hash := func(v string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(v))) }
	now := time.Now()
	later := now.AddDate(1, 0, 0)
	login, _, _ := strings.Cut(email, "@")
	if err := store.CreateTeam("sample"); err != nil {
		return fmt.Errorf("sample: %w", err)
	}
	if err := store.SetIdentity(db.Identity{Login: login, Email: email, SlackUserID: "U1000001", Timezone: "America/New_York"}, nil, "sample", "sample", now); err != nil {
		return fmt.Errorf("sample: %w", err)
	}
	if err := store.SavePerson(db.AuthPerson{Sub: "sample " + email, Email: email, ConfirmedAt: now}); err != nil {
		return fmt.Errorf("sample: %w", err)
	}
	g := db.AuthGrant{ID: token, Sub: "sample " + email, ClientHash: "sample", ClientName: "sample"}
	if err := store.AddGrant(g, hash("code "+token), "", "", now, later); err != nil {
		return fmt.Errorf("sample: %w", err)
	}
	return store.UseCode(hash("code "+token), db.AuthPair{Access: hash(token), Refresh: hash("refresh " + token), AccessExpires: later, RefreshExpires: later}, now)
}
