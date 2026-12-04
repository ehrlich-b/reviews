package slack

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Message is one entry of conversations.history: a top-level message, a thread parent (ThreadTS == TS) or a
// thread reply broadcast to the channel (Subtype "thread_broadcast"). Text is raw mrkdwn, as last edited.
type Message struct {
	TS       string `json:"ts"`
	User     string `json:"user"`
	Text     string `json:"text"`
	ThreadTS string `json:"thread_ts,omitempty"`
	Subtype  string `json:"subtype,omitempty"`
}

// HistoryPage is one page of conversations.history, newest message first.
type HistoryPage struct {
	Messages   []Message
	HasMore    bool
	NextCursor string
}

// APIError is Slack's own refusal (ok: false), such as missing_scope or not_in_channel.
type APIError struct{ Code string }

func (e *APIError) Error() string { return e.Code }

// RateLimited is an HTTP 429. RetryAfter comes from the Retry-After header (0 when it's missing or unreadable).
type RateLimited struct{ RetryAfter time.Duration }

func (e *RateLimited) Error() string {
	return fmt.Sprintf("ratelimited (Retry-After %s)", e.RetryAfter)
}

// historyURL is conversations.history; tests point it at a fake.
var historyURL = "https://slack.com/api/conversations.history"

// SetHistoryURL points History at another server (tests only).
func SetHistoryURL(u string) func() {
	old := historyURL
	historyURL = u
	return func() { historyURL = old }
}

// History reads one page of a channel's messages after oldest (a Slack ts, exclusive), newest first. cursor is the
// previous page's NextCursor, or "" for the first page. It needs channels:history and, for a public channel, the bot
// in the channel (else not_in_channel).
func (c *Client) History(channel, oldest, cursor string, limit int) (HistoryPage, error) {
	q := url.Values{"channel": {channel}, "limit": {strconv.Itoa(limit)}}
	if oldest != "" {
		q.Set("oldest", oldest)
	}
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", historyURL+"?"+q.Encode(), nil)
	if err != nil {
		return HistoryPage{}, fmt.Errorf("slack history request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return HistoryPage{}, fmt.Errorf("slack history: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		secs, _ := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After")))
		return HistoryPage{}, &RateLimited{RetryAfter: time.Duration(secs) * time.Second}
	}
	if resp.StatusCode != http.StatusOK {
		return HistoryPage{}, fmt.Errorf("slack history: HTTP %d", resp.StatusCode)
	}
	var result struct {
		OK               bool      `json:"ok"`
		Error            string    `json:"error"`
		Messages         []Message `json:"messages"`
		HasMore          bool      `json:"has_more"`
		ResponseMetadata struct {
			NextCursor string `json:"next_cursor"`
		} `json:"response_metadata"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return HistoryPage{}, fmt.Errorf("slack history decode: %w", err)
	}
	if !result.OK {
		if result.Error == "ratelimited" {
			return HistoryPage{}, &RateLimited{}
		}
		return HistoryPage{}, &APIError{Code: result.Error}
	}
	return HistoryPage{Messages: result.Messages, HasMore: result.HasMore, NextCursor: result.ResponseMetadata.NextCursor}, nil
}
