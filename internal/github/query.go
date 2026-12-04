// Package github holds the shapes of GitHub PRs that the triage, court and router read. The service fills them
// from the Gitea mirror (internal/sync); nothing in it talks to GitHub.
package github

type Actor struct {
	Login     string `json:"login"`
	AvatarUrl string `json:"avatarUrl"`
	Typename  string `json:"__typename"`
}

// Reviewer is a requested reviewer: a User (Login) or a Team (Slug).
type Reviewer struct {
	Typename string `json:"__typename"`
	Login    string `json:"login"`
	Slug     string `json:"slug"`
}

type TimelineNode struct {
	Typename            string    `json:"__typename"`
	CreatedAt           string    `json:"createdAt"`
	RequestedReviewer   *Reviewer `json:"requestedReviewer"`
	PreviousReviewState string    `json:"previousReviewState"` // ReviewDismissedEvent: what was dismissed
	Review              *struct {
		Author *Actor `json:"author"`
	} `json:"review"`
}

type CommitNode struct {
	Commit struct {
		CommittedDate     string `json:"committedDate"`
		StatusCheckRollup *struct {
			State string `json:"state"`
		} `json:"statusCheckRollup"`
	} `json:"commit"`
}

type ReviewNode struct {
	Author      *Actor `json:"author"`
	State       string `json:"state"`
	SubmittedAt string `json:"submittedAt"`
}

type CommentNode struct {
	Author    *Actor `json:"author"`
	CreatedAt string `json:"createdAt"`
}

type PullRequestNode struct {
	Number         int     `json:"number"`
	State          string  `json:"state"`
	Title          string  `json:"title"`
	URL            string  `json:"url"`
	IsDraft        bool    `json:"isDraft"`
	CreatedAt      string  `json:"createdAt"`
	UpdatedAt      string  `json:"updatedAt"`
	Additions      int     `json:"additions"`
	Deletions      int     `json:"deletions"`
	Author         *Actor  `json:"author"`
	ReviewDecision *string `json:"reviewDecision"`
	Commits        struct {
		Nodes []CommitNode `json:"nodes"`
	} `json:"commits"`
	LatestReviews struct {
		Nodes []ReviewNode `json:"nodes"`
	} `json:"latestReviews"`
	Reviews struct {
		TotalCount int          `json:"totalCount"`
		Nodes      []ReviewNode `json:"nodes"`
	} `json:"reviews"`
	Comments struct {
		TotalCount int           `json:"totalCount"`
		Nodes      []CommentNode `json:"nodes"`
	} `json:"comments"`
	Body       string `json:"body"`
	HeadRefOid string `json:"headRefOid"`
	// BaseRefName and HeadRefName are the branches (stacks). A stacked PR's base is the PR below's head
	// until that one merges and GitHub retargets it to the default branch.
	BaseRefName    string `json:"baseRefName"`
	HeadRefName    string `json:"headRefName"`
	ReviewRequests struct {
		Nodes []struct {
			RequestedReviewer *Reviewer `json:"requestedReviewer"`
		} `json:"nodes"`
	} `json:"reviewRequests"`
	TimelineItems struct {
		// totalCount ignores itemTypes (it counts every timeline event), so a cut window is told by the page info.
		PageInfo struct {
			HasPreviousPage bool `json:"hasPreviousPage"`
		} `json:"pageInfo"`
		Nodes []TimelineNode `json:"nodes"`
	} `json:"timelineItems"`
	Files struct {
		Nodes []struct {
			Path string `json:"path"`
		} `json:"nodes"`
	} `json:"files"`
	Labels struct {
		Nodes []struct {
			Name string `json:"name"`
		} `json:"nodes"`
	} `json:"labels"`
}

type repositoryResult struct {
	PullRequests struct {
		TotalCount int `json:"totalCount"`
		PageInfo   struct {
			HasNextPage bool   `json:"hasNextPage"`
			EndCursor   string `json:"endCursor"`
		} `json:"pageInfo"`
		Nodes []PullRequestNode `json:"nodes"`
	} `json:"pullRequests"`
}

// MergedPRNode is the trimmed shape used for throughput tracking.
type MergedPRNode struct {
	Number   int    `json:"number"`
	MergedAt string `json:"mergedAt"`
	Body     string `json:"body"`
	Author   *Actor `json:"author"`
}

type mergedRepositoryResult struct {
	PullRequests struct {
		Nodes []MergedPRNode `json:"nodes"`
	} `json:"pullRequests"`
}
