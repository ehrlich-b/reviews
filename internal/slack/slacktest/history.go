// Package slacktest is a fake conversations.history for tests: it pages a fixed message list the way Slack does.
package slacktest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strconv"
	gosync "sync"
	"testing"

	"github.com/ehrlich-b/reviews/internal/slack"
)

// Request is one call the fake answered.
type Request struct {
	Channel, Oldest, Cursor string
	Limit                   int
}

// History serves conversations.history for Channel from Messages: those newer than oldest (exclusive), newest
// first, Limit at a time, with has_more and response_metadata.next_cursor.
type History struct {
	Channel string

	mu           gosync.Mutex
	messages     []slack.Message
	Requests     []Request
	Fail         string // ok:false with this error code (missing_scope, not_in_channel, ...)
	FailAfter    int    // with Fail: answer this many requests first
	Limited      int    // answer this many requests with HTTP 429 first
	RetryAfter   string
	IgnoreOldest bool // serve messages older than oldest too, as a misbehaving server might
}

// Load reads a JSON array of Slack messages (testdata/history.json).
func Load(t testing.TB, path string) []slack.Message {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var ms []slack.Message
	if err := json.Unmarshal(raw, &ms); err != nil {
		t.Fatal(err)
	}
	return ms
}

// Set replaces the channel's messages.
func (h *History) Set(ms []slack.Message) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.messages = append([]slack.Message(nil), ms...)
	sort.SliceStable(h.messages, func(i, j int) bool { return tsf(h.messages[i].TS) > tsf(h.messages[j].TS) })
}

// Add posts more messages.
func (h *History) Add(ms ...slack.Message) {
	h.mu.Lock()
	all := append(append([]slack.Message(nil), h.messages...), ms...)
	h.mu.Unlock()
	h.Set(all)
}

// Calls is a copy of the requests so far.
func (h *History) Calls() []Request {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]Request(nil), h.Requests...)
}

func tsf(ts string) float64 { f, _ := strconv.ParseFloat(ts, 64); return f }

func (h *History) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	h.Requests = append(h.Requests, Request{Channel: q.Get("channel"), Oldest: q.Get("oldest"), Cursor: q.Get("cursor"), Limit: limit})
	w.Header().Set("Content-Type", "application/json")
	if r.Header.Get("Authorization") != "Bearer fake-test-token" {
		fmt.Fprint(w, `{"ok":false,"error":"not_authed"}`)
		return
	}
	if h.Limited > 0 {
		h.Limited--
		if h.RetryAfter != "" {
			w.Header().Set("Retry-After", h.RetryAfter)
		}
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"ok":false,"error":"ratelimited"}`)
		return
	}
	if h.Fail != "" {
		if h.FailAfter <= 0 {
			fmt.Fprintf(w, `{"ok":false,"error":%q}`, h.Fail)
			return
		}
		h.FailAfter--
	}
	if q.Get("channel") != h.Channel {
		fmt.Fprint(w, `{"ok":false,"error":"channel_not_found"}`)
		return
	}
	if limit <= 0 || limit > 999 {
		limit = 100
	}
	oldest := tsf(q.Get("oldest"))
	var newer []slack.Message
	for _, m := range h.messages {
		if tsf(m.TS) > oldest || h.IgnoreOldest {
			newer = append(newer, m)
		}
	}
	off := 0
	if c := q.Get("cursor"); c != "" {
		if _, err := fmt.Sscanf(c, "bmV4dF90czox-%d", &off); err != nil {
			fmt.Fprint(w, `{"ok":false,"error":"invalid_cursor"}`)
			return
		}
	}
	end := min(off+limit, len(newer))
	resp := map[string]any{"ok": true, "messages": newer[min(off, len(newer)):end], "has_more": end < len(newer)}
	if end < len(newer) {
		resp["response_metadata"] = map[string]string{"next_cursor": fmt.Sprintf("bmV4dF90czox-%d", end)}
	} else {
		resp["response_metadata"] = map[string]string{"next_cursor": ""}
	}
	json.NewEncoder(w).Encode(resp)
}

// Start serves h and points the slack package's History at it; it returns a client with the test token.
func Start(t testing.TB, h *History) *slack.Client {
	t.Helper()
	srv := httptest.NewServer(h)
	restore := slack.SetHistoryURL(srv.URL)
	t.Cleanup(func() { restore(); srv.Close() })
	return slack.NewClient("fake-test-token")
}
