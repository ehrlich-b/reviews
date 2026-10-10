package github

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
)

const prFieldsFragment = `
fragment prFields on PullRequest {
	number
	headRefOid
	title
	url
	isDraft
	createdAt
	updatedAt
	additions
	deletions
	author { login avatarUrl }
	reviewDecision
	commits(last: 1) {
		nodes {
			commit {
				committedDate
				statusCheckRollup { state }
			}
		}
	}
	latestReviews(first: 10) {
		nodes { author { login } state submittedAt }
	}
	reviews(first: 50) {
		nodes { author { login } state submittedAt }
	}
	comments(last: 20) {
		nodes { author { login } createdAt }
	}
}
`

const mergedPrFieldsFragment = `
fragment mergedPrFields on Repository {
	pullRequests(states: MERGED, first: 50, orderBy: {field: UPDATED_AT, direction: DESC}) {
		nodes {
			number
			mergedAt
			author { login }
		}
	}
}
`

type Actor struct {
	Login     string `json:"login"`
	AvatarUrl string `json:"avatarUrl"`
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
	HeadRefOid     string  `json:"headRefOid"`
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
		Nodes []ReviewNode `json:"nodes"`
	} `json:"reviews"`
	Comments struct {
		Nodes []CommentNode `json:"nodes"`
	} `json:"comments"`
}

type repositoryResult struct {
	PullRequests struct {
		Nodes []PullRequestNode `json:"nodes"`
	} `json:"pullRequests"`
}

type SnapshotStatus string

const (
	SnapshotComplete    SnapshotStatus = "complete"
	SnapshotPartial     SnapshotStatus = "partial"
	SnapshotUnavailable SnapshotStatus = "unavailable"
)

// RepoSnapshot includes every successfully decoded PR and whether absence
// from this snapshot is safe to treat as closure.
type RepoSnapshot struct {
	PRs    []PullRequestNode
	Status SnapshotStatus
	Err    error
}

type repositoryPage struct {
	PullRequests *struct {
		Nodes    []json.RawMessage `json:"nodes"`
		PageInfo *struct {
			HasNextPage *bool  `json:"hasNextPage"`
			EndCursor   string `json:"endCursor"`
		} `json:"pageInfo"`
	} `json:"pullRequests"`
}

type repoFetch struct {
	repo     string
	owner    string
	name     string
	cursor   *string
	cursors  map[string]bool
	numbers  map[int]bool
	snapshot RepoSnapshot
}

// MergedPRNode is the trimmed shape used for throughput tracking.
type MergedPRNode struct {
	Number   int    `json:"number"`
	MergedAt string `json:"mergedAt"`
	Author   *Actor `json:"author"`
}

type mergedRepositoryResult struct {
	PullRequests struct {
		Nodes []MergedPRNode `json:"nodes"`
	} `json:"pullRequests"`
}

const batchSize = 5

// FetchRepoPRs paginates each repository independently in batches of five.
// Even a failed batch returns a status for each requested repository.
func (c *Client) FetchRepoPRs(repos []string) (map[string]RepoSnapshot, error) {
	result := make(map[string]RepoSnapshot)
	var failures []error

	for i := 0; i < len(repos); i += batchSize {
		end := i + batchSize
		if end > len(repos) {
			end = len(repos)
		}
		batch := repos[i:end]

		batchResult := c.fetchBatch(batch)
		for k, v := range batchResult {
			result[k] = v
			if v.Err != nil {
				failures = append(failures, fmt.Errorf("%s: %w", k, v.Err))
			}
		}
	}
	return result, errors.Join(failures...)
}

func (c *Client) fetchBatch(repos []string) map[string]RepoSnapshot {
	result := make(map[string]RepoSnapshot)
	var pending []*repoFetch
	for _, repo := range repos {
		owner, name, ok := splitRepo(repo)
		if !ok {
			result[repo] = RepoSnapshot{Status: SnapshotUnavailable, Err: fmt.Errorf("invalid repo format: %s", repo)}
			continue
		}
		pending = append(pending, &repoFetch{repo: repo, owner: owner, name: name,
			cursors: map[string]bool{}, numbers: map[int]bool{},
			snapshot: RepoSnapshot{Status: SnapshotUnavailable}})
	}

	for len(pending) > 0 {
		var parts, declarations []string
		variables := map[string]any{}
		for i, fetch := range pending {
			cursor := fmt.Sprintf("cursor%d", i)
			declarations = append(declarations, "$"+cursor+": String")
			variables[cursor] = fetch.cursor
			parts = append(parts, fmt.Sprintf(`repo%d: repository(owner: %q, name: %q) {
				pullRequests(states: OPEN, first: 50, after: $%s, orderBy: {field: UPDATED_AT, direction: DESC}) {
					nodes { ...prFields }
					pageInfo { hasNextPage endCursor }
				}
			}`, i, fetch.owner, fetch.name, cursor))
		}
		query := fmt.Sprintf("query(%s) {\n%s\n}\n%s", strings.Join(declarations, ", "), strings.Join(parts, "\n"), prFieldsFragment)
		var raw map[string]json.RawMessage
		gqlErrors, err := c.doWithErrors(query, variables, &raw)
		knownAliases := map[string]bool{}
		for i := range pending {
			knownAliases[fmt.Sprintf("repo%d", i)] = true
		}
		var next []*repoFetch
		for i, fetch := range pending {
			alias := fmt.Sprintf("repo%d", i)
			pageErr := err
			for _, gqlErr := range gqlErrors {
				errorAlias := ""
				if len(gqlErr.Path) > 0 {
					errorAlias, _ = gqlErr.Path[0].(string)
				}
				if !knownAliases[errorAlias] || errorAlias == alias {
					pageErr = errors.Join(pageErr, fmt.Errorf("graphql: %s", gqlErr.Message))
				}
			}
			data := raw[alias]
			var page repositoryPage
			if len(data) == 0 || string(data) == "null" {
				pageErr = errors.Join(pageErr, fmt.Errorf("repository unavailable or omitted"))
			} else if decodeErr := json.Unmarshal(data, &page); decodeErr != nil {
				pageErr = errors.Join(pageErr, fmt.Errorf("decode repository: %w", decodeErr))
			} else if page.PullRequests == nil || page.PullRequests.Nodes == nil {
				pageErr = errors.Join(pageErr, fmt.Errorf("missing pull request connection"))
			} else {
				fetch.snapshot.Status = SnapshotPartial
				for _, data := range page.PullRequests.Nodes {
					var pr PullRequestNode
					if decodeErr := json.Unmarshal(data, &pr); decodeErr != nil {
						pageErr = errors.Join(pageErr, fmt.Errorf("decode PR: %w", decodeErr))
						continue
					}
					if pr.Number <= 0 || fetch.numbers[pr.Number] {
						pageErr = errors.Join(pageErr, fmt.Errorf("missing or repeated PR number: %d", pr.Number))
						continue
					}
					fetch.numbers[pr.Number] = true
					fetch.snapshot.PRs = append(fetch.snapshot.PRs, pr)
				}
				info := page.PullRequests.PageInfo
				if info == nil || info.HasNextPage == nil {
					pageErr = errors.Join(pageErr, fmt.Errorf("missing page info"))
				} else if *info.HasNextPage {
					if info.EndCursor == "" || fetch.cursors[info.EndCursor] || len(page.PullRequests.Nodes) == 0 {
						pageErr = errors.Join(pageErr, fmt.Errorf("pagination did not advance"))
					} else if pageErr == nil {
						fetch.cursors[info.EndCursor] = true
						fetch.cursor = &info.EndCursor
						next = append(next, fetch)
					}
				} else if pageErr == nil {
					fetch.snapshot.Status = SnapshotComplete
				}
			}
			fetch.snapshot.Err = pageErr
			result[fetch.repo] = fetch.snapshot
		}
		pending = next
	}
	return result
}

// FetchMergedPRs fetches the most recently updated merged PRs for all given
// repos, batching into groups of 5. The caller dedupes via INSERT OR IGNORE, so
// re-seeing the same merged PR across syncs is harmless.
func (c *Client) FetchMergedPRs(repos []string) (map[string][]MergedPRNode, error) {
	result := make(map[string][]MergedPRNode)

	for i := 0; i < len(repos); i += batchSize {
		end := i + batchSize
		if end > len(repos) {
			end = len(repos)
		}
		batch := repos[i:end]

		batchResult, err := c.fetchMergedBatch(batch)
		if err != nil {
			return nil, err
		}
		for k, v := range batchResult {
			result[k] = v
		}
	}
	return result, nil
}

func (c *Client) fetchMergedBatch(repos []string) (map[string][]MergedPRNode, error) {
	aliases := make(map[string]string)
	var parts []string

	for i, repo := range repos {
		owner, name, ok := splitRepo(repo)
		if !ok {
			return nil, fmt.Errorf("invalid repo format: %s", repo)
		}
		alias := fmt.Sprintf("repo%d", i)
		aliases[alias] = repo
		parts = append(parts, fmt.Sprintf("  %s: repository(owner: %q, name: %q) { ...mergedPrFields }", alias, owner, name))
	}

	query := fmt.Sprintf("{\n%s\n}\n%s", strings.Join(parts, "\n"), mergedPrFieldsFragment)

	var raw map[string]json.RawMessage
	if err := c.do(query, nil, &raw); err != nil {
		return nil, fmt.Errorf("fetch merged PRs: %w", err)
	}

	result := make(map[string][]MergedPRNode)
	for alias, data := range raw {
		fullName, ok := aliases[alias]
		if !ok {
			continue
		}
		if string(data) == "null" {
			log.Printf("repo %s not accessible, skipping", fullName)
			continue
		}
		var repo mergedRepositoryResult
		if err := json.Unmarshal(data, &repo); err != nil {
			log.Printf("decode merged repo %s: %v, skipping", fullName, err)
			continue
		}
		result[fullName] = repo.PullRequests.Nodes
	}
	return result, nil
}

func splitRepo(full string) (owner, name string, ok bool) {
	parts := strings.SplitN(full, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" || strings.Contains(parts[1], "/") {
		return "", "", false
	}
	return parts[0], parts[1], true
}
