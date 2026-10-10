package jira

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// Replay HTTP handlers in memory so fixtures never open a socket.
type handlerTransport struct{ handler http.Handler }

func (f handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	rr := httptest.NewRecorder()
	f.handler.ServeHTTP(rr, r)
	return rr.Result(), nil
}

func fixtureClient(handler http.Handler) *Client {
	c := NewClient("https://jira.example.test", "e@example.com", "token")
	c.httpClient.Transport = handlerTransport{handler: handler}
	return c
}

func TestFetchIssues_JQL(t *testing.T) {
	tests := []struct {
		name string
		keys []string
		jql  string
	}{
		{
			name: "single key",
			keys: []string{"SLIDE-1234"},
			jql:  "key in (SLIDE-1234)",
		},
		{
			name: "multiple keys",
			keys: []string{"SLIDE-1234", "SLIDE-5678"},
			jql:  "key in (SLIDE-1234,SLIDE-5678)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotJQL := ""
			c := fixtureClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotJQL = r.URL.Query().Get("jql")
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"issues":[]}`)
			}))
			if _, err := c.FetchIssues(tt.keys); err != nil {
				t.Fatalf("FetchIssues: %v", err)
			}
			if gotJQL != tt.jql {
				t.Errorf("jql = %q, want %q", gotJQL, tt.jql)
			}
		})
	}
}

func TestFetchIssues_Chunking(t *testing.T) {
	keys := make([]string, 250)
	for i := range keys {
		keys[i] = fmt.Sprintf("SLIDE-%03d", i)
	}

	var mu sync.Mutex
	seen := map[string]bool{}
	noRequests := 0
	maxResults := 0

	c := fixtureClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		noRequests++
		q := r.URL.Query()
		if n, err := strconv.Atoi(q.Get("maxResults")); err == nil && n > maxResults {
			maxResults = n
		}
		inner := q.Get("jql")
		inner = strings.TrimPrefix(inner, "key in (")
		inner = strings.TrimSuffix(inner, ")")
		for _, k := range strings.Split(inner, ",") {
			seen[k] = true
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"issues":[]}`)
	}))
	if _, err := c.FetchIssues(keys); err != nil {
		t.Fatalf("FetchIssues: %v", err)
	}

	if noRequests != 3 {
		t.Errorf("request count = %d, want 3", noRequests)
	}
	if maxResults > 100 {
		t.Errorf("maxResults = %d, want <= 100 per request", maxResults)
	}
	if len(seen) != len(keys) {
		t.Errorf("union of requested keys = %d, want %d", len(seen), len(keys))
	}
	for _, k := range keys {
		if !seen[k] {
			t.Errorf("key %s not requested", k)
		}
	}
}

func TestFetchIssues_InvalidKey(t *testing.T) {
	tests := []struct {
		name string
		keys []string
	}{
		{
			name: "JQL injection attempt",
			keys: []string{"SLIDE-1", "abc; DROP"},
		},
		{
			name: "lowercase project code",
			keys: []string{"slide-1"},
		},
		{
			name: "no digits",
			keys: []string{"SLIDE-foo"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			noRequests := 0
			c := fixtureClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				noRequests++
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"issues":[]}`)
			}))
			if _, err := c.FetchIssues(tt.keys); err == nil {
				t.Fatalf("FetchIssues(%v): expected error, got nil", tt.keys)
			}
			if noRequests != 0 {
				t.Errorf("made %d HTTP requests, want 0", noRequests)
			}
		})
	}
}
