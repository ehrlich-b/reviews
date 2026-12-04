// Package gitea reads the GitHub mirror on Gitea (org github, one repo per GitHub repo) with a read-only token.
// It only ever GETs.
package giteaapi

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

type Client struct {
	base       string // https://git.example.com
	token      string
	httpClient *http.Client
	requests   atomic.Int64
}

func NewClient(base, token string) *Client {
	return &Client{base: strings.TrimRight(base, "/"), token: token, httpClient: &http.Client{Timeout: 60 * time.Second}}
}

// Requests is how many API calls the client has made, for the per-sync count in the log.
func (c *Client) Requests() int64 { return c.requests.Load() }

func (c *Client) get(path string, out any) error {
	req, err := http.NewRequest("GET", c.base+"/api/v1"+path, nil)
	if err != nil {
		return fmt.Errorf("gitea request: %w", err)
	}
	req.Header.Set("Authorization", "token "+c.token)
	req.Header.Set("Accept", "application/json")
	c.requests.Add(1)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("gitea GET %s: %w", path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("gitea GET %s: read: %w", path, err)
	}
	if resp.StatusCode != 200 {
		return fmt.Errorf("gitea GET %s: %d %.200s", path, resp.StatusCode, body)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("gitea GET %s: decode: %w", path, err)
	}
	return nil
}

// pages GETs path page by page (limit 50) until a short page or a page with nothing new: some list endpoints
// repeat the whole list whatever the page.
func pages[T any](c *Client, path string, id func(T) int64) ([]T, error) {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	var out []T
	seen := map[int64]bool{}
	for page := 1; page <= 200; page++ {
		var batch []T
		if err := c.get(fmt.Sprintf("%s%slimit=50&page=%d", path, sep, page), &batch); err != nil {
			return nil, err
		}
		fresh := 0
		for _, x := range batch {
			if !seen[id(x)] {
				seen[id(x)] = true
				out = append(out, x)
				fresh++
			}
		}
		if len(batch) < 50 || fresh == 0 {
			return out, nil
		}
	}
	return nil, fmt.Errorf("gitea GET %s: more than 200 pages", path)
}

type User struct {
	Login string `json:"login"`
}

type Repo struct {
	ID            int64  `json:"id"`
	Name          string `json:"name"`
	Archived      bool   `json:"archived"`
	DefaultBranch string `json:"default_branch"`
}

type Pull struct {
	ID        int64  `json:"id"`
	Number    int    `json:"number"`
	Title     string `json:"title"`
	Body      string `json:"body"`
	State     string `json:"state"`
	User      *User  `json:"user"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
	ClosedAt  string `json:"closed_at"`
	Draft     bool   `json:"draft"`
	Head      struct {
		Ref string `json:"ref"`
		Sha string `json:"sha"`
	} `json:"head"`
	// Base is the branch it merges into: for a mirrored PR GitHub's base when the bridge created it, for a native
	// one its own. Stored rows from before base was kept lack it until the PR is read again.
	Base *struct {
		Ref string `json:"ref"`
	} `json:"base,omitempty"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
	Additions    int `json:"additions"` // single GET only
	Deletions    int `json:"deletions"`
	ChangedFiles int `json:"changed_files"`
}

type Comment struct {
	ID             int64  `json:"id"`
	IssueURL       string `json:"issue_url"`
	PullRequestURL string `json:"pull_request_url"`
	User           *User  `json:"user"`
	Body           string `json:"body"`
	CreatedAt      string `json:"created_at"`
}

// Issue is the issue number a comment belongs to. Gitea leaves issue_url empty on a PR's comments and sets pull_request_url.
func (c Comment) Issue() int {
	u := c.PullRequestURL
	if u == "" {
		u = c.IssueURL
	}
	var n int
	if i := strings.LastIndex(u, "/"); i >= 0 {
		fmt.Sscan(u[i+1:], &n)
	}
	return n
}

type Review struct {
	ID            int64  `json:"id"`
	User          *User  `json:"user"`
	State         string `json:"state"` // APPROVED, REQUEST_CHANGES, COMMENT, PENDING, REQUEST_REVIEW
	Body          string `json:"body"`
	SubmittedAt   string `json:"submitted_at"`
	CommentsCount int    `json:"comments_count"`
	Dismissed     bool   `json:"dismissed"`
}

type File struct {
	Filename  string `json:"filename"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
}

func (c *Client) OrgRepos(org string) ([]Repo, error) {
	return pages(c, "/orgs/"+url.PathEscape(org)+"/repos", func(r Repo) int64 { return r.ID })
}

func (c *Client) OpenPulls(org, repo string) ([]Pull, error) {
	return pages(c, fmt.Sprintf("/repos/%s/%s/pulls?state=open", url.PathEscape(org), url.PathEscape(repo)),
		func(p Pull) int64 { return p.ID })
}

func (c *Client) Pull(org, repo string, n int) (*Pull, error) {
	var p Pull
	if err := c.get(fmt.Sprintf("/repos/%s/%s/pulls/%d", url.PathEscape(org), url.PathEscape(repo), n), &p); err != nil {
		return nil, err
	}
	return &p, nil
}

func (c *Client) PullFiles(org, repo string, n int) ([]File, error) {
	i := 0
	return pages(c, fmt.Sprintf("/repos/%s/%s/pulls/%d/files", url.PathEscape(org), url.PathEscape(repo), n),
		func(File) int64 { i++; return int64(i) })
}

func (c *Client) PullReviews(org, repo string, n int) ([]Review, error) {
	return pages(c, fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews", url.PathEscape(org), url.PathEscape(repo), n),
		func(r Review) int64 { return r.ID })
}

// ClosedPullsSince are the repo's closed PRs updated at or after since, newest first: the list is read only until it
// reaches since, so a sync costs one page unless more than 50 closed in between.
func (c *Client) ClosedPullsSince(org, repo string, since time.Time) ([]Pull, error) {
	var out []Pull
	cut := since.UTC().Format(time.RFC3339)
	for page := 1; page <= 200; page++ {
		var batch []Pull
		if err := c.get(fmt.Sprintf("/repos/%s/%s/pulls?state=closed&sort=recentupdate&limit=50&page=%d",
			url.PathEscape(org), url.PathEscape(repo), page), &batch); err != nil {
			return nil, err
		}
		for _, p := range batch {
			if t, err := time.Parse(time.RFC3339, p.UpdatedAt); err == nil && t.UTC().Format(time.RFC3339) < cut {
				return out, nil
			}
			out = append(out, p)
		}
		if len(batch) < 50 {
			return out, nil
		}
	}
	return nil, fmt.Errorf("gitea closed PRs %s: more than 200 pages", repo)
}

// RepoComments are every issue and PR comment in repo created or updated since (the repo-wide list is cheap).
func (c *Client) RepoComments(org, repo string, since time.Time) ([]Comment, error) {
	return pages(c, fmt.Sprintf("/repos/%s/%s/issues/comments?since=%s", url.PathEscape(org), url.PathEscape(repo),
		url.QueryEscape(since.UTC().Format(time.RFC3339))), func(c Comment) int64 { return c.ID })
}

// IssueComments are every comment on one PR.
func (c *Client) IssueComments(org, repo string, n int) ([]Comment, error) {
	return pages(c, fmt.Sprintf("/repos/%s/%s/issues/%d/comments", url.PathEscape(org), url.PathEscape(repo), n),
		func(c Comment) int64 { return c.ID })
}

// Commit is one commit's committer date and parents' shas, first parent first (git data is mirrored as is, so
// these are GitHub's).
type Commit struct {
	Sha     string
	Date    string
	Parents []string
}

func (c *Client) Commit(org, repo, sha string) (Commit, error) {
	var out struct {
		Sha    string `json:"sha"`
		Commit struct {
			Committer struct {
				Date string `json:"date"`
			} `json:"committer"`
		} `json:"commit"`
		Parents []struct {
			Sha string `json:"sha"`
		} `json:"parents"`
	}
	if err := c.get(fmt.Sprintf("/repos/%s/%s/git/commits/%s", url.PathEscape(org), url.PathEscape(repo), url.PathEscape(sha)), &out); err != nil {
		return Commit{}, err
	}
	cm := Commit{Sha: sha, Date: out.Commit.Committer.Date}
	for _, p := range out.Parents {
		cm.Parents = append(cm.Parents, p.Sha)
	}
	return cm, nil
}
