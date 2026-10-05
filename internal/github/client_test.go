package github

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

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
