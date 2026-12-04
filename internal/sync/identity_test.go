package sync

import (
	"encoding/json"
	"github.com/ehrlich-b/reviews/internal/db"
	"strings"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/github"
	"github.com/ehrlich-b/reviews/internal/nag"
)

func botReview(login, state, at string) github.ReviewNode {
	return github.ReviewNode{Author: &github.Actor{Login: login, Typename: "Bot"}, State: state, SubmittedAt: at}
}

const marker = `<!-- ` + testBridge + `:source:{"app_login": "acme-bridge[bot]", "login": "giteauser", "repo": "github/agora"} -->`

// GraphQL returns bot logins without "[bot]": a CodeRabbit comment used to count as a review.
func TestGraphQLBotsAreNotReviewers(t *testing.T) {
	pr := github.PullRequestNode{Title: "x"}
	pr.Commits.Nodes = []github.CommitNode{commitNode("2025-01-01T00:00:00Z", "")}
	pr.Reviews.Nodes = []github.ReviewNode{
		botReview("coderabbitai", "COMMENTED", "2025-01-02T00:00:00Z"),
		botReview("copilot-pull-request-reviewer", "COMMENTED", "2025-01-02T00:00:00Z"),
	}
	pr.LatestReviews.Nodes = []github.ReviewNode{botReview("coderabbitai", "CHANGES_REQUESTED", "2025-01-02T00:00:00Z")}
	if bucket, reason := triage(pr, "alice", ""); bucket != "needs_review" || reason != "needs first review" {
		t.Fatalf("got %s / %s, want needs first review", bucket, reason)
	}
	// The denylist catches bots GraphQL reports as users.
	pr.Reviews.Nodes = []github.ReviewNode{review("github-actions", "COMMENTED", "2025-01-02T00:00:00Z")}
	pr.LatestReviews.Nodes = nil
	if bucket, _ := triage(pr, "alice", ""); bucket != "needs_review" {
		t.Fatalf("denylisted login counted as a reviewer: %s", bucket)
	}
}

// The Gitea bridge forwards Gitea reviews to GitHub under its own app login. Those are people's reviews: they
// still move a PR out of "needs review", as before, and the court sees them (the app is never told anything).
func TestBridgeForwardedReviewsCount(t *testing.T) {
	pr := github.PullRequestNode{Title: "x", CreatedAt: "2025-01-01T00:00:00Z"}
	pr.Commits.Nodes = []github.CommitNode{commitNode("2025-01-01T00:00:00Z", "")}
	pr.Reviews.Nodes = []github.ReviewNode{botReview("acme-bridge", "COMMENTED", "2025-01-02T00:00:00Z")}
	if bucket, _ := triage(pr, "alice", ""); bucket != "author_court" {
		t.Fatalf("forwarded review: bucket %s, want author_court", bucket)
	}
	if f := buildFacts(pr, "alice", "human"); len(f.Reviews) != 1 {
		t.Fatalf("forwarded review missing from facts: %+v", f.Reviews)
	}
	// Everyone's forwarded reviews share the app's login, so one person's forwarded approval can't be told from
	// another's change request: they count as review activity, never as a decision.
	pr.Reviews.Nodes = []github.ReviewNode{
		botReview("acme-bridge", "CHANGES_REQUESTED", "2025-01-02T00:00:00Z"),
		botReview("acme-bridge", "APPROVED", "2025-01-03T00:00:00Z"),
	}
	f := buildFacts(pr, "alice", "human")
	if c := nag.CourtOf("x", false, f); c.State != "author-respond" {
		t.Fatalf("forwarded change request then approval: court %s/%s, want author-respond", c.Whose, c.State)
	}
	// On a PR the bridge itself opened, what it forwards may be the author's own Gitea comments: as before,
	// they aren't review activity.
	pr.Author = &github.Actor{Login: "acme-bridge", Typename: "Bot"}
	if bucket, _ := triage(pr, "admin-login", ""); bucket != "needs_review" {
		t.Fatalf("forwarded review on a bridge PR: bucket %s, want needs_review", bucket)
	}
	if f := buildFacts(pr, "admin-login", "bridge"); len(f.Reviews) != 0 {
		t.Fatalf("forwarded review on a bridge PR counted: %+v", f.Reviews)
	}
}

func TestResolveAuthor(t *testing.T) {
	mirror := &github.Actor{Login: "acme-bridge", Typename: "Bot"}
	tests := []struct {
		name  string
		actor *github.Actor
		body  string
		login string
		kind  string
	}{
		{"human", &github.Actor{Login: "alice", Typename: "User"}, "", "alice", "human"},
		{"bridge with marker maps gitea login", mirror, "body\n" + marker, "admin-login", "bridge"},
		{"bridge without marker is unknown", mirror, "no marker", "", "unknown-author"},
		{"bridge with unmapped gitea login is unknown", mirror, strings.Replace(marker, `"giteauser"`, `"zed"`, 1), "", "unknown-author"},
		{"nested JSON in the marker still parses", mirror,
			`<!-- ` + BridgeName + `:source:{"src": {"repo": "a"}, "login": "giteauser"} -->`, "admin-login", "bridge"},
		{"two markers (a quoted one in the description) are ambiguous", mirror,
			marker + "\n" + strings.Replace(marker, `"giteauser"`, `"zed"`, 1), "", "unknown-author"},
		{"a marker outside an HTML comment is ignored", mirror, BridgeName + `:source:{"login": "giteauser"}`, "", "unknown-author"},
		{"a marker in a human's PR is ignored", &github.Actor{Login: "alice", Typename: "User"}, marker, "alice", "human"},
		{"other bot", &github.Actor{Login: "dependabot", Typename: "Bot"}, "", "dependabot", "bot"},
		{"ghost", nil, "", "", "unknown-author"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			login, kind := resolveAuthor(tt.actor, tt.body)
			if login != tt.login || kind != tt.kind {
				t.Fatalf("got %q/%q, want %q/%q", login, kind, tt.login, tt.kind)
			}
		})
	}
}

func TestClassifyBridgePRCountsForRealAuthor(t *testing.T) {
	pr := github.PullRequestNode{Title: "x", Body: marker, Author: &github.Actor{Login: "acme-bridge", Typename: "Bot"}}
	// The real author's own comment on their bridge PR is not a review.
	pr.Reviews.Nodes = []github.ReviewNode{review("admin-login", "COMMENTED", "2025-01-02T00:00:00Z")}
	row := classify(pr, "", "acme/agora", "now")
	if row.Author != "admin-login" || row.TriageBucket != "needs_review" || *row.TriageReason != "needs first review" {
		t.Fatalf("got author %q bucket %s (%s)", row.Author, row.TriageBucket, *row.TriageReason)
	}
	if row.Facts == nil || !strings.Contains(*row.Facts, `"author_kind":"bridge"`) {
		t.Fatalf("facts = %v", row.Facts)
	}
}

// The sync fetches the last 50 reviews, last 20 comments and last 50 timeline events. When GitHub has more, a
// court built from the window could be wrong (an early change request, a human comment behind bot chatter), so
// the facts say incomplete and the PR is nobody's court.
func TestTruncatedConnectionsMakeFactsIncomplete(t *testing.T) {
	pr := github.PullRequestNode{CreatedAt: "2025-01-01T00:00:00Z"}
	pr.Reviews.Nodes = []github.ReviewNode{review("bob", "COMMENTED", "2025-01-02T00:00:00Z")}
	pr.Reviews.TotalCount = 1
	if f := buildFacts(pr, "alice", "human"); f.Incomplete != "" {
		t.Fatalf("complete PR marked %q", f.Incomplete)
	}

	reviews := pr
	reviews.Reviews.TotalCount = 51
	if f := buildFacts(reviews, "alice", "human"); f.Incomplete == "" {
		t.Fatal("51 reviews, 1 fetched: not marked incomplete")
	}

	bots := pr
	bots.Comments.Nodes = []github.CommentNode{{Author: &github.Actor{Login: "coderabbitai", Typename: "Bot"}, CreatedAt: "2025-01-03T00:00:00Z"}}
	bots.Comments.TotalCount = 30
	if f := buildFacts(bots, "alice", "human"); f.Incomplete == "" {
		t.Fatal("comment window of only bots with more behind it: not marked incomplete")
	}
	human := bots
	human.Comments.Nodes = append(human.Comments.Nodes, comment("dave", "2025-01-04T00:00:00Z"))
	if f := buildFacts(human, "alice", "human"); f.Incomplete != "" {
		t.Fatalf("latest human comment is in the window, yet marked %q", f.Incomplete)
	}

	timeline := pr
	timeline.TimelineItems.PageInfo.HasPreviousPage = true
	if f := buildFacts(timeline, "alice", "human"); f.Incomplete == "" {
		t.Fatal("more request/ready/dismissed events before the window: not marked incomplete")
	}
	// GitHub's own shape: timeline totalCount counts every event type, not the filtered ones.
	var real github.PullRequestNode
	if err := json.Unmarshal([]byte(`{"createdAt":"2025-01-01T00:00:00Z","reviews":{"totalCount":6,"nodes":[]},
		"comments":{"totalCount":0,"nodes":[]},"timelineItems":{"totalCount":24,"pageInfo":{"hasPreviousPage":false},
		"nodes":[{"__typename":"ReadyForReviewEvent","createdAt":"2025-01-02T00:00:00Z"}]}}`), &real); err != nil {
		t.Fatal(err)
	}
	real.Reviews.TotalCount = 0 // the 6 reviews aren't in this fixture
	if f := buildFacts(real, "alice", "human"); f.Incomplete != "" {
		t.Fatalf("a complete filtered timeline marked %q", f.Incomplete)
	}
	if c := nag.CourtOf("x", false, nag.Facts{Incomplete: "reviews"}); c.Whose != "nobody" {
		t.Fatalf("incomplete facts gave court %+v", c)
	}
}

func TestBuildFacts(t *testing.T) {
	pr := github.PullRequestNode{CreatedAt: "2025-01-01T00:00:00Z", HeadRefOid: "abc"}
	pr.Commits.Nodes = []github.CommitNode{commitNode("2025-01-05T00:00:00Z", "")}
	pr.Reviews.Nodes = []github.ReviewNode{
		review("carol", "APPROVED", "2025-01-04T00:00:00Z"),
		review("alice", "COMMENTED", "2025-01-03T00:00:00Z"), // the author
		review("bob", "COMMENTED", "2025-01-02T00:00:00Z"),
		botReview("coderabbitai", "COMMENTED", "2025-01-02T00:00:00Z"),
	}
	pr.Comments.Nodes = []github.CommentNode{comment("dave", "2025-01-03T00:00:00Z"), {Author: &github.Actor{Login: "coderabbitai", Typename: "Bot"}}}
	pr.ReviewRequests.Nodes = append(pr.ReviewRequests.Nodes,
		struct {
			RequestedReviewer *github.Reviewer `json:"requestedReviewer"`
		}{&github.Reviewer{Typename: "User", Login: "erin"}},
		struct {
			RequestedReviewer *github.Reviewer `json:"requestedReviewer"`
		}{&github.Reviewer{Typename: "Team", Slug: "backend"}})
	pr.TimelineItems.Nodes = []github.TimelineNode{
		{Typename: "ReadyForReviewEvent", CreatedAt: "2025-01-02T00:00:00Z"},
		{Typename: "ReviewRequestedEvent", CreatedAt: "2025-01-02T01:00:00Z", RequestedReviewer: &github.Reviewer{Typename: "User", Login: "erin"}},
		{Typename: "ReviewDismissedEvent", CreatedAt: "2025-01-05T01:00:00Z", PreviousReviewState: "APPROVED", Review: &struct {
			Author *github.Actor `json:"author"`
		}{&github.Actor{Login: "carol"}}},
		// A maintainer overriding a change request isn't "your approval was dismissed".
		{Typename: "ReviewDismissedEvent", CreatedAt: "2025-01-05T02:00:00Z", PreviousReviewState: "CHANGES_REQUESTED", Review: &struct {
			Author *github.Actor `json:"author"`
		}{&github.Actor{Login: "dave"}}},
	}
	pr.Files.Nodes = append(pr.Files.Nodes, struct {
		Path string `json:"path"`
	}{"pkg/a.go"})
	pr.Labels.Nodes = append(pr.Labels.Nodes, struct {
		Name string `json:"name"`
	}{"risk-tier-high"})

	f := buildFacts(pr, "alice", "human")
	var reviewers []string
	for _, r := range f.Reviews {
		reviewers = append(reviewers, r.Login)
	}
	if got := strings.Join(reviewers, ","); got != "bob,carol" {
		t.Errorf("reviews = %s, want bob,carol (oldest first, no author, no bots)", got)
	}
	if len(f.Comments) != 1 || f.Comments[0].Login != "dave" {
		t.Errorf("comments = %+v", f.Comments)
	}
	if strings.Join(f.Requested, ",") != "erin" || strings.Join(f.RequestedTeams, ",") != "backend" {
		t.Errorf("requested = %v teams %v", f.Requested, f.RequestedTeams)
	}
	if len(f.RequestEvents) != 1 || len(f.Dismissed) != 1 || f.Dismissed[0].Login != "carol" {
		t.Errorf("events = %+v dismissed %+v", f.RequestEvents, f.Dismissed)
	}
	if !f.ReadyAt.Equal(time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC)) || f.Tier != "high" || f.HeadSHA != "abc" || len(f.Files) != 1 {
		t.Errorf("facts = %+v", f)
	}
}

func TestHistoryFor(t *testing.T) {
	p := db.StatsPR{Repo: "acme/agora", Number: 7, Author: "admin-login", ReadyAt: "2025-01-01T00:00:00Z",
		MergedAt: "2025-01-03T00:00:00Z", Tier: "high", Files: []string{"a.go"}, Reviews: []db.StatsReview{
			{Reviewer: "carol", ReviewerKind: "human", State: "COMMENTED", SubmittedAt: "2025-01-02T00:00:00Z"},
			{Reviewer: "carol", ReviewerKind: "human", State: "APPROVED", SubmittedAt: "2025-01-02T05:00:00Z"},
			{Reviewer: "admin-login", ReviewerKind: "human", State: "COMMENTED", SubmittedAt: "2025-01-02T06:00:00Z"},
			{Reviewer: "coderabbitai", ReviewerKind: "bot", State: "COMMENTED", SubmittedAt: "2025-01-01T01:00:00Z"},
		}}
	rows := historyFor(p)
	if len(rows) != 1 || rows[0].Reviewer != "carol" || rows[0].Author != "admin-login" || rows[0].SubmittedAt != "2025-01-02T00:00:00Z" ||
		rows[0].Files != `["a.go"]` || rows[0].Tier != "high" {
		t.Fatalf("rows = %+v", rows)
	}
}
