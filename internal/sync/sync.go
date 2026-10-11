package sync

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/github"
	"github.com/ehrlich-b/reviews/internal/jira"
)

var ticketRe = regexp.MustCompile(`[A-Z]+-\d+`)

type Syncer struct {
	gh    githubSource
	store *db.Store
	jira  *jira.Client
}

type githubSource interface {
	ViewerLogin() (string, error)
	IsPullRequestOpen(repo string, number int) (bool, error)
	DiscoverRepos([]string) ([]string, error)
	FetchRepoPRs([]string) (map[string]github.RepoSnapshot, error)
	FetchMergedPRs([]string) (map[string][]github.MergedPRNode, error)
}

func New(gh githubSource, store *db.Store) *Syncer {
	return &Syncer{gh: gh, store: store}
}

func (s *Syncer) SetJiraClient(c *jira.Client) {
	s.jira = c
}

// IsPullRequestOpen checks the current GitHub state for a reminder candidate.
func (s *Syncer) IsPullRequestOpen(repo string, number int) (bool, error) {
	open, err := s.gh.IsPullRequestOpen(repo, number)
	if err != nil {
		return false, fmt.Errorf("check pull request %s#%d: %w", repo, number, err)
	}
	return open, nil
}

type Summary struct {
	Repos       int
	Total       int
	NeedsReview int
	AuthorCourt int
	Approved    int
	Skipped     int
	Complete    int
	Partial     int
	Unavailable int
}

func (s *Syncer) Run(verbose bool, orgs []string) (*Summary, error) {
	prev, err := s.store.ListSyncedRepos()
	if err != nil {
		return nil, fmt.Errorf("list synced repos: %w", err)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	viewer, err := s.gh.ViewerLogin()
	if err != nil {
		return nil, errors.Join(fmt.Errorf("get viewer: %w", err), s.markUnavailable(prev, now, err))
	}
	log.Printf("syncing as %s", viewer)

	repos, err := s.gh.DiscoverRepos(orgs)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("discover repos: %w", err), s.markUnavailable(prev, now, err))
	}

	// Discovery only lists repos with open PRs and can lose visibility. Re-fetch
	// tracked repos directly; disappearance alone is never evidence of closure.
	seen := map[string]bool{}
	var requested []string
	for _, r := range repos {
		if !seen[r] {
			requested = append(requested, r)
			seen[r] = true
		}
	}
	for _, r := range prev {
		if !seen[r] {
			requested = append(requested, r)
			seen[r] = true
		}
	}
	repos = requested

	if len(repos) == 0 {
		log.Printf("no repos to sync")
		return &Summary{}, nil
	}
	log.Printf("syncing %d repos", len(repos))

	snapshots, fetchErr := s.gh.FetchRepoPRs(repos)
	sum := &Summary{Repos: len(repos)}

	for _, repo := range repos {
		snapshot, ok := snapshots[repo]
		if !ok {
			snapshot = github.RepoSnapshot{Status: github.SnapshotUnavailable, Err: fmt.Errorf("snapshot omitted")}
			fetchErr = errors.Join(fetchErr, fmt.Errorf("%s: %w", repo, snapshot.Err))
		}
		var rows []*db.PullRequest
		for _, pr := range snapshot.PRs {
			row := classify(pr, "", repo, now)
			rows = append(rows, row)
		}
		var fetchError *string
		if snapshot.Err != nil {
			message := snapshot.Err.Error()
			fetchError = &message
		}
		if err := s.store.ApplyRepoSnapshot(repo, rows, string(snapshot.Status), now, fetchError); err != nil {
			return nil, fmt.Errorf("save snapshot %s: %w", repo, err)
		}
		for _, row := range rows {
			// Track everyone who's authored or engaged on a PR we've seen
			if row.Author != "" {
				s.store.AddKnownAuthor(row.Author)
			}
			if row.EngagedUsers != nil {
				var engaged []string
				if err := json.Unmarshal([]byte(*row.EngagedUsers), &engaged); err == nil {
					for _, u := range engaged {
						s.store.AddKnownAuthor(u)
					}
				}
			}
		}
		switch snapshot.Status {
		case github.SnapshotComplete:
			sum.Complete++
		case github.SnapshotPartial:
			sum.Partial++
		case github.SnapshotUnavailable:
			sum.Unavailable++
		}

		if verbose {
			log.Printf("  %s: %s snapshot, %d observed PRs", repo, snapshot.Status, len(snapshot.PRs))
		}
	}

	stored, err := s.store.ListPRs()
	if err != nil {
		return nil, fmt.Errorf("list saved PRs: %w", err)
	}
	for _, row := range stored {
		sum.Total++
		switch row.TriageBucket {
		case "needs_review":
			sum.NeedsReview++
		case "author_court":
			sum.AuthorCourt++
		case "approved":
			sum.Approved++
		case "skipped":
			sum.Skipped++
		}
	}

	// Throughput: record merged PRs (cumulative, never pruned). Best-effort —
	// a failure here must not break the open-PR sync.
	if merged, err := s.gh.FetchMergedPRs(repos); err != nil {
		log.Printf("fetch merged PRs: %v", err)
	} else {
		for repo, prs := range merged {
			for _, m := range prs {
				if m.Author == nil || m.Author.Login == "" || m.MergedAt == "" {
					continue
				}
				if err := s.store.UpsertMergedPR(repo, m.Number, m.Author.Login, m.MergedAt); err != nil {
					log.Printf("upsert merged %s#%d: %v", repo, m.Number, err)
					continue
				}
				s.store.AddKnownAuthor(m.Author.Login)
			}
		}
	}

	// Jira enrichment (best-effort)
	if s.jira != nil {
		s.syncJira(now)
	}

	return sum, fetchErr
}

func (s *Syncer) markUnavailable(repos []string, attemptedAt string, cause error) error {
	message := cause.Error()
	var failures []error
	for _, repo := range repos {
		if err := s.store.ApplyRepoSnapshot(repo, nil, "unavailable", attemptedAt, &message); err != nil {
			failures = append(failures, fmt.Errorf("mark %s unavailable: %w", repo, err))
		}
	}
	return errors.Join(failures...)
}

func (s *Syncer) syncJira(syncedAt string) {
	prs, err := s.store.ListPRs()
	if err != nil {
		log.Printf("jira sync: list PRs: %v", err)
		return
	}
	keySet := map[string]bool{}
	for _, pr := range prs {
		if pr.TicketKey != nil {
			keySet[*pr.TicketKey] = true
		}
	}
	if len(keySet) == 0 {
		return
	}
	var keys []string
	for k := range keySet {
		keys = append(keys, k)
	}
	issues, err := s.jira.FetchIssues(keys)
	if err != nil {
		log.Printf("jira sync: fetch: %v", err)
		return
	}
	for _, issue := range issues {
		var epicKey, epicSummary *string
		if issue.EpicKey != "" {
			epicKey = &issue.EpicKey
			epicSummary = &issue.EpicSummary
		}
		if err := s.store.UpsertJiraIssue(issue.Key, issue.Summary, issue.Status, epicKey, epicSummary, syncedAt); err != nil {
			log.Printf("jira sync: upsert %s: %v", issue.Key, err)
		}
	}
	log.Printf("jira sync: updated %d issues", len(issues))
}

func classify(pr github.PullRequestNode, viewer, repo, syncedAt string) *db.PullRequest {
	author := ""
	var authorAvatar *string
	if pr.Author != nil {
		author = pr.Author.Login
		if pr.Author.AvatarUrl != "" {
			authorAvatar = &pr.Author.AvatarUrl
		}
	}

	row := &db.PullRequest{
		Repo:         repo,
		Number:       pr.Number,
		Title:        pr.Title,
		Author:       author,
		AuthorAvatar: authorAvatar,
		URL:          pr.URL,
		Draft:        pr.IsDraft,
		CommentCount: len(pr.Comments.Nodes),
		Additions:    pr.Additions,
		Deletions:    pr.Deletions,
		CreatedAt:    pr.CreatedAt,
		UpdatedAt:    pr.UpdatedAt,
		SyncedAt:     syncedAt,
	}
	if pr.HeadRefOid != "" {
		row.HeadSHA = &pr.HeadRefOid
	}

	// Ticket key
	if m := ticketRe.FindString(pr.Title); m != "" {
		row.TicketKey = &m
	}

	// Last commit
	if len(pr.Commits.Nodes) > 0 {
		c := pr.Commits.Nodes[0]
		row.LastCommitAt = &c.Commit.CommittedDate
		if c.Commit.StatusCheckRollup != nil {
			st := strings.ToLower(c.Commit.StatusCheckRollup.State)
			row.CIStatus = &st
		}
	}

	// Review decision
	if pr.ReviewDecision != nil {
		rd := strings.ToLower(*pr.ReviewDecision)
		row.ReviewStatus = &rd
	}

	// Approvers
	var approvers []string
	for _, r := range pr.LatestReviews.Nodes {
		if r.Author != nil && r.State == "APPROVED" && r.Author.Login != author {
			approvers = append(approvers, r.Author.Login)
		}
	}
	if len(approvers) > 0 {
		b, _ := json.Marshal(approvers)
		s := string(b)
		row.Approvers = &s
	}

	// Engaged users (reviewed or commented, excluding author and bots)
	engagedSeen := map[string]bool{}
	var engaged []string
	for _, r := range pr.Reviews.Nodes {
		if r.Author != nil && r.Author.Login != author && !isBot(r.Author.Login) && !engagedSeen[r.Author.Login] {
			engagedSeen[r.Author.Login] = true
			engaged = append(engaged, r.Author.Login)
		}
	}
	for _, c := range pr.Comments.Nodes {
		if c.Author != nil && c.Author.Login != author && !isBot(c.Author.Login) && !engagedSeen[c.Author.Login] {
			engagedSeen[c.Author.Login] = true
			engaged = append(engaged, c.Author.Login)
		}
	}
	if len(engaged) > 0 {
		b, _ := json.Marshal(engaged)
		s := string(b)
		row.EngagedUsers = &s
	}

	// Last reviewer activity
	lastActivity := lastReviewerActivity(pr, author)
	if lastActivity != "" {
		row.LastReviewActivityAt = &lastActivity
	}

	// Triage
	bucket, reason := triage(pr, author, viewer)
	row.TriageBucket = bucket
	row.TriageReason = &reason

	return row
}

func triage(pr github.PullRequestNode, author, viewer string) (bucket, reason string) {
	// 1. Skip drafts and WIP
	if pr.IsDraft {
		return "skipped", "draft"
	}
	if matched, _ := regexp.MatchString(`(?i)^WIP\b`, pr.Title); matched {
		return "skipped", "WIP"
	}

	// 2. Own PRs
	if author == viewer {
		if pr.ReviewDecision != nil && *pr.ReviewDecision == "APPROVED" {
			return "approved", "your PR — approved, merge it"
		}
		return "skipped", "your PR"
	}

	// 3. Approved
	if pr.ReviewDecision != nil && *pr.ReviewDecision == "APPROVED" {
		return "approved", "approved"
	}

	// 4. Timestamps
	lastCommit := ""
	if len(pr.Commits.Nodes) > 0 {
		lastCommit = pr.Commits.Nodes[0].Commit.CommittedDate
	}
	lastActivity := lastReviewerActivity(pr, author)

	// 5. Review state
	hasReviews := false
	changesRequested := false
	for _, r := range pr.Reviews.Nodes {
		if r.Author != nil && r.Author.Login != author && !isBot(r.Author.Login) {
			hasReviews = true
		}
	}
	for _, r := range pr.LatestReviews.Nodes {
		if r.Author != nil && r.Author.Login != author && r.State == "CHANGES_REQUESTED" {
			changesRequested = true
		}
	}

	// 6. Classify
	newCommits := lastCommit != "" && lastActivity != "" && lastCommit > lastActivity

	if !hasReviews {
		return "needs_review", "needs first review"
	}
	if changesRequested && newCommits {
		return "needs_review", "author pushed fixes — re-review"
	}
	if changesRequested {
		return "author_court", "changes requested, no new commits"
	}
	if newCommits {
		return "needs_review", "new commits since review"
	}
	return "author_court", "reviewed, no new commits"
}

func lastReviewerActivity(pr github.PullRequestNode, author string) string {
	var latest string
	for _, r := range pr.Reviews.Nodes {
		if r.Author != nil && r.Author.Login != author && !isBot(r.Author.Login) && r.SubmittedAt > latest {
			latest = r.SubmittedAt
		}
	}
	for _, c := range pr.Comments.Nodes {
		if c.Author != nil && c.Author.Login != author && !isBot(c.Author.Login) && c.CreatedAt > latest {
			latest = c.CreatedAt
		}
	}
	return latest
}

func isBot(login string) bool {
	return strings.HasSuffix(login, "[bot]")
}
