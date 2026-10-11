package github

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
)

type githubClientRequestRecord struct {
	method  string
	url     string
	headers http.Header
	body    string
}

type githubClientFakeResponse struct {
	status int
	body   string
	err    error
}

// githubClientFakeTransport replays canned responses (indexed by call order)
// via RoundTrip, recording every outgoing request so tests can assert on
// method/URL/headers/body without any network I/O.
type githubClientFakeTransport struct {
	mu        sync.Mutex
	responses []githubClientFakeResponse
	reqs      []githubClientRequestRecord
}

func (ft *githubClientFakeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(req.Body)
	var resp githubClientFakeResponse
	ft.mu.Lock()
	call := len(ft.reqs)
	ft.reqs = append(ft.reqs, githubClientRequestRecord{
		method:  req.Method,
		url:     req.URL.String(),
		headers: req.Header.Clone(),
		body:    string(body),
	})
	if call < len(ft.responses) {
		resp = ft.responses[call]
	}
	ft.mu.Unlock()
	if resp.err != nil {
		return nil, resp.err
	}
	status := resp.status
	if status == 0 {
		status = http.StatusOK
	}
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Body:       io.NopCloser(strings.NewReader(resp.body)),
		Header:     make(http.Header),
	}, nil
}

func newGithubClientFakeTransport() *githubClientFakeTransport {
	return &githubClientFakeTransport{}
}

func (ft *githubClientFakeTransport) addResponse(status int, body string) *githubClientFakeTransport {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	ft.responses = append(ft.responses, githubClientFakeResponse{status: status, body: body})
	return ft
}

func (ft *githubClientFakeTransport) addError(err error) *githubClientFakeTransport {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	ft.responses = append(ft.responses, githubClientFakeResponse{err: err})
	return ft
}

func (ft *githubClientFakeTransport) count() int {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	return len(ft.reqs)
}

func (ft *githubClientFakeTransport) record(call int) githubClientRequestRecord {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	if call < 0 || call >= len(ft.reqs) {
		return githubClientRequestRecord{}
	}
	return ft.reqs[call]
}

func newGithubClient(t *testing.T, ft *githubClientFakeTransport) *Client {
	t.Helper()
	c := NewClient("tok")
	c.httpClient = &http.Client{Transport: ft}
	return c
}

// assertGithubClientRequest checks the canonical request envelope
// (POST to graphQLEndpoint, exact auth/content-type headers) plus which
// substrings must / must not appear in the JSON body.
func assertGithubClientRequest(t *testing.T, ft *githubClientFakeTransport, call int, wantContains, wantAbsent []string) {
	t.Helper()
	r := ft.record(call)
	if r.method == "" {
		t.Fatalf("call %d: no request recorded (have %d)", call, ft.count())
	}
	if r.method != http.MethodPost {
		t.Errorf("call %d: method = %s, want POST", call, r.method)
	}
	if r.url != graphQLEndpoint {
		t.Errorf("call %d: url = %s, want %s", call, r.url, graphQLEndpoint)
	}
	if got := r.headers.Get("Authorization"); got != "bearer tok" {
		t.Errorf("call %d: Authorization = %q, want %q", call, got, "bearer tok")
	}
	if got := r.headers.Get("Content-Type"); got != "application/json" {
		t.Errorf("call %d: Content-Type = %q, want %q", call, got, "application/json")
	}
	for _, sub := range wantContains {
		if !strings.Contains(r.body, sub) {
			t.Errorf("call %d: body %q does not contain %q", call, r.body, sub)
		}
	}
	for _, sub := range wantAbsent {
		if strings.Contains(r.body, sub) {
			t.Errorf("call %d: body %q must not contain %q", call, r.body, sub)
		}
	}
}

const githubClientViewerQuery = `{ viewer { login } }`

// githubClientDecodedQuery returns the GraphQL query string sent in request
// `call`, unescaped from the JSON envelope, so assertions like the pagination
// cursor can be checked with the true query text.
func githubClientDecodedQuery(t *testing.T, ft *githubClientFakeTransport, call int) string {
	t.Helper()
	r := ft.record(call)
	if r.body == "" {
		t.Fatalf("call %d: no request recorded (have %d)", call, ft.count())
	}
	var bodyMap map[string]any
	if err := json.Unmarshal([]byte(r.body), &bodyMap); err != nil {
		t.Fatalf("call %d: decode body: %v", call, err)
	}
	q, _ := bodyMap["query"].(string)
	return q
}

func TestGithubClientDoHeaders(t *testing.T) {
	ft := newGithubClientFakeTransport().
		addResponse(200, `{"data":{"viewer":{"login":"alice"}}}`)
	c := newGithubClient(t, ft)

	var result struct {
		Viewer struct{ Login string } `json:"viewer"`
	}
	if err := c.do(githubClientViewerQuery, nil, &result); err != nil {
		t.Fatalf("do: %v", err)
	}
	if result.Viewer.Login != "alice" {
		t.Fatalf("login = %q, want alice", result.Viewer.Login)
	}
	assertGithubClientRequest(t, ft, 0,
		[]string{githubClientViewerQuery, `"query"`},
		[]string{`"variables"`})
}

func TestGithubClientDoVariablesPassed(t *testing.T) {
	ft := newGithubClientFakeTransport().
		addResponse(200, `{"data":{"viewer":{"login":"alice"}}}`)
	c := newGithubClient(t, ft)

	if err := c.do(githubClientViewerQuery, map[string]any{"v": 42}, nil); err != nil {
		t.Fatalf("do: %v", err)
	}
	assertGithubClientRequest(t, ft, 0,
		[]string{`"variables":{"v":42}`},
		nil)
}

func TestGithubClientDoNon200Error(t *testing.T) {
	ft := newGithubClientFakeTransport().
		addResponse(500, "boom body")
	c := newGithubClient(t, ft)

	err := c.do(githubClientViewerQuery, nil, nil)
	if err == nil {
		t.Fatal("do: nil error, want non-200 error")
	}
	for _, sub := range []string{"500", "boom body"} {
		if !strings.Contains(err.Error(), sub) {
			t.Errorf("do error %q missing %q", err, sub)
		}
	}
}

func TestGithubClientDoMalformedJSONError(t *testing.T) {
	ft := newGithubClientFakeTransport().
		addResponse(200, `this is { not json`)
	c := newGithubClient(t, ft)

	err := c.do(githubClientViewerQuery, nil, nil)
	if err == nil {
		t.Fatal("do: nil error, want decode error")
	}
	if !strings.Contains(err.Error(), "decode response:") {
		t.Fatalf("do error = %q", err)
	}
}

func TestGithubClientDoErrorsWithDataReportsIncompleteResponse(t *testing.T) {
	// Decode useful partial data while reporting the GraphQL error. Snapshot
	// callers use doWithErrors to attribute failures to individual aliases.
	ft := newGithubClientFakeTransport().
		addResponse(200, `{"data":{"viewer":{"login":"alice"}},"errors":[{"message":"partial"}]}`)
	c := newGithubClient(t, ft)

	var result struct {
		Viewer struct{ Login string } `json:"viewer"`
	}
	if err := c.do(githubClientViewerQuery, nil, &result); err == nil || err.Error() != "graphql: partial" {
		t.Fatalf("do: %v, want graphql: partial", err)
	}
	if result.Viewer.Login != "alice" {
		t.Fatalf("login = %q, want alice", result.Viewer.Login)
	}
}

func TestGithubClientDoErrorsWithoutDataFails(t *testing.T) {
	ft := newGithubClientFakeTransport().
		addResponse(200, `{"errors":[{"message":"access denied"}]}`)
	c := newGithubClient(t, ft)

	err := c.do(githubClientViewerQuery, nil, nil)
	if err == nil {
		t.Fatal("do: nil error, want graphql error")
	}
	if err.Error() != "graphql: access denied" {
		t.Fatalf("do error = %q", err)
	}
}

func TestGithubClientDoNilResultOK(t *testing.T) {
	ft := newGithubClientFakeTransport().
		addResponse(200, `{"data":{"viewer":{"login":"alice"}}}`)
	c := newGithubClient(t, ft)

	if err := c.do(githubClientViewerQuery, nil, nil); err != nil {
		t.Fatalf("do(nil result): %v, want nil", err)
	}
}

func TestGithubClientDoTransportError(t *testing.T) {
	ft := newGithubClientFakeTransport().
		addError(fmt.Errorf("refused"))
	c := newGithubClient(t, ft)

	err := c.do(githubClientViewerQuery, nil, nil)
	if err == nil {
		t.Fatal("do: nil error, want http request error")
	}
	if !strings.HasPrefix(err.Error(), "http request: ") {
		t.Fatalf("do error = %q, want \"http request: \" prefix", err)
	}
	if !strings.Contains(err.Error(), "refused") {
		t.Fatalf("do error = %q, want underlying transport error surfaced", err)
	}
}

func TestGithubClientViewerLogin(t *testing.T) {
	ft := newGithubClientFakeTransport().
		addResponse(200, `{"data":{"viewer":{"login":"carol"}}}`)
	c := newGithubClient(t, ft)

	login, err := c.ViewerLogin()
	if err != nil {
		t.Fatalf("ViewerLogin: %v", err)
	}
	if login != "carol" {
		t.Fatalf("login = %q, want carol", login)
	}
	assertGithubClientRequest(t, ft, 0, []string{githubClientViewerQuery}, nil)
}

func TestGithubClientViewerLoginErrorWrapped(t *testing.T) {
	ft := newGithubClientFakeTransport().
		addResponse(500, "oops")
	c := newGithubClient(t, ft)

	_, err := c.ViewerLogin()
	if err == nil {
		t.Fatal("ViewerLogin: nil error, want wrapped error")
	}
	if !strings.HasPrefix(err.Error(), "viewer login: ") {
		t.Fatalf("ViewerLogin error = %q, want \"viewer login: \" prefix", err)
	}
	if err.Error() != "viewer login: github api: 500 oops" {
		t.Fatalf("ViewerLogin error = %q", err)
	}
}

const githubClientReposShape = "repositories(first: 100, ownerAffiliations:"

func TestGithubClientDiscoverReposPersonalSinglePage(t *testing.T) {
	ft := newGithubClientFakeTransport().
		addResponse(200, `{"data":{"viewer":{"repositories":{"nodes":[
			{"nameWithOwner":"alice/notes","pullRequests":{"totalCount":0}},
			{"nameWithOwner":"alice/recipes","pullRequests":{"totalCount":3}},
			{"nameWithOwner":"alice/recipes","pullRequests":{"totalCount":9}}
		],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}`)
	c := newGithubClient(t, ft)

	repos, err := c.DiscoverRepos(nil)
	if err != nil {
		t.Fatalf("DiscoverRepos: %v", err)
	}
	if len(repos) != 1 || repos[0] != "alice/recipes" {
		t.Fatalf("repos = %v, want [alice/recipes] (only totalCount>0)", repos)
	}
	if ft.count() != 1 {
		t.Fatalf("request count = %d, want 1", ft.count())
	}
	assertGithubClientRequest(t, ft, 0,
		[]string{githubClientReposShape, "pullRequests"},
		[]string{"after:"})
}

func TestGithubClientDiscoverReposPersonalPagination(t *testing.T) {
	ft := newGithubClientFakeTransport().
		addResponse(200, `{"data":{"viewer":{"repositories":{"nodes":[
			{"nameWithOwner":"alice/recipes","pullRequests":{"totalCount":3}}
		],"pageInfo":{"hasNextPage":true,"endCursor":"cursor1"}}}}}`).
		addResponse(200, `{"data":{"viewer":{"repositories":{"nodes":[
			{"nameWithOwner":"alice/more","pullRequests":{"totalCount":5}},
			{"nameWithOwner":"alice/recipes","pullRequests":{"totalCount":1}}
		],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}`)
	c := newGithubClient(t, ft)

	repos, err := c.DiscoverRepos(nil)
	if err != nil {
		t.Fatalf("DiscoverRepos: %v", err)
	}
	if len(repos) != 2 || repos[0] != "alice/recipes" || repos[1] != "alice/more" {
		t.Fatalf("repos = %v, want [alice/recipes alice/more]", repos)
	}
	if ft.count() != 2 {
		t.Fatalf("request count = %d, want 2 (two pages)", ft.count())
	}
	assertGithubClientRequest(t, ft, 0, []string{githubClientReposShape}, []string{"after:"})
	if q := githubClientDecodedQuery(t, ft, 1); !strings.Contains(q, `after: "cursor1"`) {
		t.Errorf("page-2 query %q missing cursor", q)
	}
}

func TestGithubClientDiscoverReposOrgSearch(t *testing.T) {
	// orgs set => personal-viewer branch must be skipped entirely; only the
	// search branch runs, threading its own cursor, skipping nil-repository
	// nodes, and deduping via `seen`.
	ft := newGithubClientFakeTransport().
		addResponse(200, `{"data":{"search":{"nodes":[
			{"repository":{"nameWithOwner":"acme/web"}},
			{"repository":null},
			{"repository":{"nameWithOwner":"acme/db"}}
		],"pageInfo":{"hasNextPage":true,"endCursor":"scursor1"}}}}`).
		addResponse(200, `{"data":{"search":{"nodes":[
			{"repository":{"nameWithOwner":"acme/web"}},
			{"repository":{"nameWithOwner":"acme/api"}}
		],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}`)
	c := newGithubClient(t, ft)

	repos, err := c.DiscoverRepos([]string{"acme"})
	if err != nil {
		t.Fatalf("DiscoverRepos: %v", err)
	}
	if len(repos) != 3 || repos[0] != "acme/web" || repos[1] != "acme/db" || repos[2] != "acme/api" {
		t.Fatalf("repos = %v, want [acme/web acme/db acme/api] (nil repo skipped, dup deduped)", repos)
	}
	if ft.count() != 2 {
		t.Fatalf("request count = %d, want 2 (personal branch must be skipped)", ft.count())
	}
	// Personal-viewer repositories query must NEVER have been issued; every
	// request must be the org search shape instead.
	for call := 0; call < ft.count(); call++ {
		assertGithubClientRequest(t, ft, call, nil, []string{githubClientReposShape})
		if q := githubClientDecodedQuery(t, ft, call); !strings.Contains(q, `search(query: "is:open is:pr org:`) {
			t.Errorf("call %d: query %q missing search shape", call, q)
		}
	}
	assertGithubClientRequest(t, ft, 0, nil, []string{"after:"})
	if q := githubClientDecodedQuery(t, ft, 1); !strings.Contains(q, `after: "scursor1"`) {
		t.Errorf("search page-2 query %q missing cursor", q)
	}
}

func TestGithubClientDiscoverReposOrgMidLoopError(t *testing.T) {
	// Keep partial discoveries, but report page failure so sync cannot treat
	// missing repositories as an authoritative result.
	ft := newGithubClientFakeTransport().
		addResponse(200, `{"data":{"search":{"nodes":[
			{"repository":{"nameWithOwner":"acme/web"}}
		],"pageInfo":{"hasNextPage":true,"endCursor":"scursor1"}}}}`).
		addResponse(500, "boom")
	c := newGithubClient(t, ft)

	repos, err := c.DiscoverRepos([]string{"acme"})
	if err == nil || !strings.Contains(err.Error(), "search org acme: github api: 500 boom") {
		t.Fatalf("DiscoverRepos: err = %v, want wrapped page failure", err)
	}
	if len(repos) != 1 || repos[0] != "acme/web" {
		t.Fatalf("repos = %v, want [acme/web] (partial results kept)", repos)
	}
	if ft.count() != 2 {
		t.Fatalf("request count = %d, want 2 (page1 then failing page2)", ft.count())
	}
	if q := githubClientDecodedQuery(t, ft, 1); !strings.Contains(q, `after: "scursor1"`) {
		t.Errorf("failing page-2 query %q still threads cursor", q)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestIsPullRequestOpen(t *testing.T) {
	tests := []struct {
		name string
		body string
		want bool
	}{
		{name: "open", body: `{"data":{"repository":{"pullRequest":{"state":"OPEN"}}}}`, want: true},
		{name: "closed", body: `{"data":{"repository":{"pullRequest":{"state":"CLOSED"}}}}`},
		{name: "merged", body: `{"data":{"repository":{"pullRequest":{"state":"MERGED"}}}}`},
		{name: "resolved unavailable", body: `{"data":{"repository":{"pullRequest":null}}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := NewClient("test")
			client.httpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.String() != graphQLEndpoint {
					t.Fatalf("URL = %s, want %s", r.URL, graphQLEndpoint)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(tt.body)),
				}, nil
			})}

			open, err := client.IsPullRequestOpen("org/repo", 7)
			if err != nil {
				t.Fatalf("IsPullRequestOpen: %v", err)
			}
			if open != tt.want {
				t.Errorf("open = %v, want %v", open, tt.want)
			}
		})
	}
}

func TestIsPullRequestOpenFailsClosedOnLookupError(t *testing.T) {
	client := NewClient("test")
	client.httpClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("unavailable")),
		}, nil
	})}

	open, err := client.IsPullRequestOpen("org/repo", 7)
	if err == nil {
		t.Fatal("IsPullRequestOpen succeeded, want lookup error")
	}
	if open {
		t.Error("lookup error reported an open pull request")
	}
}
