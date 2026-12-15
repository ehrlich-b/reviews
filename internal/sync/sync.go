package sync

import (
	"encoding/json"
	"fmt"
	"log"
	"regexp"
	"strings"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/giteaapi"
	"github.com/ehrlich-b/reviews/internal/github"
	"github.com/ehrlich-b/reviews/internal/jira"
)

var ticketRe = regexp.MustCompile(`[A-Z]+-\d+`)

type Syncer struct {
	gt           *giteaapi.Client
	store        *db.Store
	jira         *jira.Client
	historyRepos map[string]bool
	giteaOrg     string            // the mirror's org on Gitea
	ghOrg        string            // the GitHub org its repos mirror: rows keep GitHub's names and numbers
	defaults     map[string]string // Gitea repo name -> its default branch, from discovery (pr_refs' stack_base)
	commits      commitCache       // the last-commit walk, by sha
}

// New reads the GitHub mirror on Gitea: giteaOrg's repos stand for ghOrg's.
func New(gt *giteaapi.Client, store *db.Store, giteaOrg, ghOrg string) *Syncer {
	return &Syncer{gt: gt, store: store, giteaOrg: giteaOrg, ghOrg: ghOrg}
}

func (s *Syncer) SetJiraClient(c *jira.Client) {
	s.jira = c
}

type Summary struct {
	Truncated   []string // repos whose fetch failed or was partial: kept as they were, not marked fresh
	Repos       int
	Total       int
	NeedsReview int
	AuthorCourt int
	Approved    int
	Skipped     int
	Requests    int64 // Gitea API calls this sync made
}

// Run syncs every non-archived repo of the mirror's org. A repo's open set comes from Gitea and replaces what was
// stored only when its fetch succeeded; one that failed keeps its rows and stays stale, so the nag's gate stays shut.
func (s *Syncer) Run(verbose bool, orgs []string) (*Summary, error) {
	before := s.gt.Requests()
	all, err := s.gt.OrgRepos(s.giteaOrg)
	if err != nil {
		return nil, fmt.Errorf("discover repos: %w", err)
	}
	var repos []string
	discovered := map[string]bool{}
	s.defaults = map[string]string{}
	for _, r := range all {
		s.defaults[r.Name] = r.DefaultBranch
		if !r.Archived && r.Name != snapshotsRepo {
			repos = append(repos, r.Name)
			discovered[s.ghOrg+"/"+r.Name] = true
		}
	}

	// Prune repos no longer in discovery (archived, deleted, or rows left from the GitHub sync)
	prev, err := s.store.ListSyncedRepos()
	if err != nil {
		return nil, fmt.Errorf("list synced repos: %w", err)
	}
	for _, r := range prev {
		if !discovered[r] {
			s.store.PrunePRs(r, nil)
			s.store.DeleteSyncState(r)
		}
	}
	prs, err := s.store.ListPRs()
	if err != nil {
		return nil, fmt.Errorf("list PRs: %w", err)
	}
	for _, pr := range prs {
		if !discovered[pr.Repo] {
			s.store.PrunePRs(pr.Repo, nil)
		}
	}

	if len(repos) == 0 {
		log.Printf("no repos to sync")
		return &Summary{}, nil
	}
	log.Printf("syncing %d repos from gitea org %s", len(repos), s.giteaOrg)

	now := time.Now().UTC()
	stamp := now.Format(time.RFC3339)
	sum := &Summary{Repos: len(repos)}
	failed := 0
	for _, name := range repos {
		st := s.syncGiteaRepo(name, now)
		open, err := s.storeRecords(st)
		if err != nil {
			return nil, fmt.Errorf("store %s: %w", st.full, err)
		}
		if !st.complete {
			// Don't prune from a partial list, and leave sync_state stale so the nag's gate stays shut.
			sum.Truncated = append(sum.Truncated, st.full)
			failed++
			continue
		}
		var openNumbers []int
		for _, rec := range open {
			pr := rec.node()
			openNumbers = append(openNumbers, pr.Number)
			row := classify(pr, "", st.full, stamp)
			if err := s.store.UpsertPR(row); err != nil {
				return nil, fmt.Errorf("upsert %s#%d: %w", st.full, pr.Number, err)
			}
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
		if err := s.store.PrunePRs(st.full, openNumbers); err != nil {
			return nil, fmt.Errorf("prune %s: %w", st.full, err)
		}
		// After the rows, and only for a complete repo: a retargeted base beside the still-open row of the PR that merged
		// splits a stack into sets that never existed.
		if err := s.storeRefs(st.name, st.records); err != nil {
			return nil, fmt.Errorf("refs %s: %w", st.full, err)
		}
		if err := s.store.SetSyncState(st.full, stamp); err != nil {
			return nil, fmt.Errorf("sync state %s: %w", st.full, err)
		}
		if verbose {
			log.Printf("  %s: %d open PRs", st.full, len(open))
		}
	}
	if failed == len(repos) {
		return nil, fmt.Errorf("fetch PRs: every repo failed")
	}
	if failed == 0 {
		s.store.SetConfig(rebuildKey, "") // every repo rebuilt on top of the seed
	}
	sum.Requests = s.gt.Requests() - before
	log.Printf("gitea sync: %d requests", sum.Requests)

	// Jira enrichment (best-effort)
	if s.jira != nil {
		s.syncJira(stamp)
	}

	return sum, nil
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
	real, kind := resolveAuthor(pr.Author, pr.Body)
	if kind == "bridge" {
		author = real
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
	if raw, err := json.Marshal(buildFacts(pr, real, kind)); err == nil {
		f := string(raw)
		row.Facts = &f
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
		if r.State == "APPROVED" && reviewerActivity(r.Author, author, &pr) {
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
		if reviewerActivity(r.Author, author, &pr) && !engagedSeen[r.Author.Login] {
			engagedSeen[r.Author.Login] = true
			engaged = append(engaged, r.Author.Login)
		}
	}
	for _, c := range pr.Comments.Nodes {
		if reviewerActivity(c.Author, author, &pr) && !engagedSeen[c.Author.Login] {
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
		if reviewerActivity(r.Author, author, &pr) {
			hasReviews = true
		}
	}
	for _, r := range pr.LatestReviews.Nodes {
		if reviewerActivity(r.Author, author, &pr) && r.State == "CHANGES_REQUESTED" {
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
		if reviewerActivity(r.Author, author, &pr) && r.SubmittedAt > latest {
			latest = r.SubmittedAt
		}
	}
	for _, c := range pr.Comments.Nodes {
		if reviewerActivity(c.Author, author, &pr) && c.CreatedAt > latest {
			latest = c.CreatedAt
		}
	}
	return latest
}

// TicketKey is the Jira key in a PR title, the way the sync files PRs under tickets: first match, or "".
func TicketKey(title string) string { return ticketRe.FindString(title) }
