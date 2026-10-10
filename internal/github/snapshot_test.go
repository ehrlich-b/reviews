package github

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
)

type fixtureTransport func(*http.Request) (*http.Response, error)

func (f fixtureTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// All requests are handled in memory; no sockets or GitHub credentials.
func fixtureClient(t *testing.T, respond func(graphQLRequest) (string, int, error)) *Client {
	t.Helper()
	c := NewClient("fixture-token")
	c.httpClient.Transport = fixtureTransport(func(r *http.Request) (*http.Response, error) {
		var request graphQLRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		body, status, err := respond(request)
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	return c
}

func fixtureBody(t *testing.T, name string) string {
	t.Helper()
	body, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestFetchRepoPRsPagination(t *testing.T) {
	calls := 0
	c := fixtureClient(t, func(request graphQLRequest) (string, int, error) {
		calls++
		for _, field := range []string{"headRefOid", "pageInfo { hasNextPage endCursor }", "after: $cursor0"} {
			if !strings.Contains(request.Query, field) {
				t.Errorf("query missing %q", field)
			}
		}
		switch calls {
		case 1:
			if request.Variables["cursor0"] != nil || request.Variables["cursor1"] != nil {
				t.Fatalf("first-page cursors = %v", request.Variables)
			}
			return fixtureBody(t, "open-page-1.json"), 200, nil
		case 2:
			if request.Variables["cursor0"] != "page-50" || strings.Contains(request.Query, `name: "small"`) {
				t.Fatalf("continuation query = %s, variables = %v", request.Query, request.Variables)
			}
			return fixtureBody(t, "open-page-2.json"), 200, nil
		default:
			t.Fatal("unexpected extra page")
			return "", 0, nil
		}
	})
	snapshots, err := c.FetchRepoPRs([]string{"acme/big", "acme/small"})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 || snapshots["acme/big"].Status != SnapshotComplete || len(snapshots["acme/big"].PRs) != 51 || snapshots["acme/small"].Status != SnapshotComplete {
		t.Fatalf("calls=%d snapshots=%+v", calls, snapshots)
	}
	for i, pr := range snapshots["acme/big"].PRs {
		if pr.Number != i+1 || pr.HeadRefOid != fmt.Sprintf("head-%d", i+1) {
			t.Errorf("PR %d = %+v", i, pr)
		}
	}
}

func TestFetchRepoPRsPartialAndUnavailable(t *testing.T) {
	c := fixtureClient(t, func(graphQLRequest) (string, int, error) {
		return fixtureBody(t, "open-partial.json"), 200, nil
	})
	snapshots, err := c.FetchRepoPRs([]string{"acme/partial", "acme/inaccessible", "acme/healthy"})
	if err == nil {
		t.Fatal("GraphQL errors must be reported")
	}
	for repo, status := range map[string]SnapshotStatus{"acme/partial": SnapshotPartial, "acme/inaccessible": SnapshotUnavailable, "acme/healthy": SnapshotComplete} {
		if snapshots[repo].Status != status {
			t.Errorf("%s status = %s, want %s", repo, snapshots[repo].Status, status)
		}
	}
	if len(snapshots["acme/partial"].PRs) != 1 || len(snapshots["acme/healthy"].PRs) != 1 {
		t.Fatalf("valid nodes were discarded: %+v", snapshots)
	}
}

func TestFetchRepoPRsMalformedData(t *testing.T) {
	c := fixtureClient(t, func(graphQLRequest) (string, int, error) {
		return fixtureBody(t, "open-invalid.json"), 200, nil
	})
	snapshots, err := c.FetchRepoPRs([]string{"acme/nodes", "acme/page-info", "acme/connection", "acme/omitted"})
	if err == nil {
		t.Fatal("malformed data must be reported")
	}
	if len(snapshots["acme/nodes"].PRs) != 1 {
		t.Fatal("valid node was not retained")
	}
	for repo, status := range map[string]SnapshotStatus{"acme/nodes": SnapshotPartial, "acme/page-info": SnapshotPartial, "acme/connection": SnapshotUnavailable, "acme/omitted": SnapshotUnavailable} {
		if snapshots[repo].Status != status || snapshots[repo].Err == nil {
			t.Errorf("%s = %+v, want %s with error", repo, snapshots[repo], status)
		}
	}
}

func TestFetchRepoPRsPageFailure(t *testing.T) {
	for _, mode := range []string{"http", "transport", "decode", "graphql"} {
		t.Run(mode, func(t *testing.T) {
			calls := 0
			c := fixtureClient(t, func(graphQLRequest) (string, int, error) {
				calls++
				if calls == 1 {
					return fixtureBody(t, "open-page-1.json"), 200, nil
				}
				switch mode {
				case "http":
					return "fixture failure", 503, nil
				case "transport":
					return "", 0, fmt.Errorf("fixture transport failure")
				case "decode":
					return "{", 200, nil
				default:
					return `{"data":null,"errors":[{"message":"rate limited"}]}`, 200, nil
				}
			})
			snapshots, err := c.FetchRepoPRs([]string{"acme/big", "acme/small"})
			if err == nil || snapshots["acme/big"].Status != SnapshotPartial || len(snapshots["acme/big"].PRs) != 50 || snapshots["acme/small"].Status != SnapshotComplete {
				t.Fatalf("snapshots=%+v error=%v", snapshots, err)
			}
		})
	}
}

func TestFetchRepoPRsInvalidCursor(t *testing.T) {
	for _, mode := range []string{"missing", "repeated", "duplicate-node", "empty-page"} {
		t.Run(mode, func(t *testing.T) {
			calls := 0
			c := fixtureClient(t, func(graphQLRequest) (string, int, error) {
				calls++
				if calls > 2 {
					t.Fatal("pagination must stop on a broken cursor")
				}
				cursor := "same"
				number := calls
				if mode == "missing" {
					cursor = ""
				}
				if mode == "duplicate-node" {
					number = 1
					cursor = fmt.Sprint(calls)
				}
				nodes := fmt.Sprintf(`[{"number":%d}]`, number)
				if mode == "empty-page" {
					nodes = "[]"
				}
				return fmt.Sprintf(`{"data":{"repo0":{"pullRequests":{"nodes":%s,"pageInfo":{"hasNextPage":true,"endCursor":%q}}}}}`, nodes, cursor), 200, nil
			})
			snapshots, err := c.FetchRepoPRs([]string{"acme/broken"})
			if err == nil || snapshots["acme/broken"].Status != SnapshotPartial {
				t.Fatalf("snapshot=%+v error=%v", snapshots, err)
			}
		})
	}
}

func TestFetchRepoPRsContinuesAfterBatchFailure(t *testing.T) {
	calls := 0
	c := fixtureClient(t, func(graphQLRequest) (string, int, error) {
		calls++
		if calls == 1 {
			return "unavailable", 503, nil
		}
		return `{"data":{"repo0":{"pullRequests":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`, 200, nil
	})
	repos := []string{"acme/a", "acme/b", "acme/c", "acme/d", "acme/e", "acme/f"}
	snapshots, err := c.FetchRepoPRs(repos)
	if err == nil || len(snapshots) != 6 || calls != 2 || snapshots["acme/f"].Status != SnapshotComplete {
		t.Fatalf("snapshots=%+v calls=%d error=%v", snapshots, calls, err)
	}
	for _, repo := range repos[:5] {
		if snapshots[repo].Status != SnapshotUnavailable {
			t.Errorf("%s = %+v", repo, snapshots[repo])
		}
	}
}

func TestDoRejectsPartialGraphQLResponse(t *testing.T) {
	c := fixtureClient(t, func(graphQLRequest) (string, int, error) {
		return `{"data":{"viewer":{"login":"fixture"}},"errors":[{"message":"incomplete discovery"}]}`, 200, nil
	})
	if _, err := c.ViewerLogin(); err == nil {
		t.Fatal("partial viewer response reported success")
	}
	if _, err := c.DiscoverRepos([]string{"acme"}); err == nil {
		t.Fatal("failed org search reported success")
	}
}
