package slack

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

// roundTripFunc adapts a plain function to http.RoundTripper so Client can be
// pointed at canned responses entirely in-process, with no network access.
type roundTripFunc func(*http.Request) *http.Response

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req), nil
}

// testClient returns a Client whose transport always serves respBody and hands
// each outgoing request to capture (if non-nil) for inspection.
func testClient(respBody string, capture func(*http.Request)) *Client {
	c := NewClient("test-token")
	c.httpClient.Transport = roundTripFunc(func(req *http.Request) *http.Response {
		if capture != nil {
			capture(req)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(respBody)),
		}
	})
	return c
}

func readBody(t *testing.T, req *http.Request) []byte {
	t.Helper()
	body, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatalf("read request body: %v", err)
	}
	return body
}

func TestSendDM(t *testing.T) {
	t.Run("posts to chat.postMessage with auth and JSON content-type", func(t *testing.T) {
		var req *http.Request
		var body []byte
		c := testClient(`{"ok":true}`, func(r *http.Request) {
			req = r
			body = readBody(t, r)
		})

		if err := c.SendDM("U123456", "hello world"); err != nil {
			t.Fatalf("SendDM() error = %v", err)
		}

		if req == nil {
			t.Fatal("no request was sent")
		}
		if req.Method != http.MethodPost {
			t.Errorf("method = %q, want POST", req.Method)
		}
		if req.URL.String() != "https://slack.com/api/chat.postMessage" {
			t.Errorf("url = %q, want https://slack.com/api/chat.postMessage", req.URL)
		}
		if got := req.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Errorf("Authorization = %q, want Bearer test-token", got)
		}
		if got := req.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", got)
		}

		var payload struct {
			Channel string `json:"channel"`
			Text    string `json:"text"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatalf("request body %q is not valid JSON: %v", body, err)
		}
		if payload.Channel != "U123456" {
			t.Errorf("channel = %q, want U123456", payload.Channel)
		}
		if payload.Text != "hello world" {
			t.Errorf("text = %q, want hello world", payload.Text)
		}
	})

	t.Run("ok:false wraps the Slack error message", func(t *testing.T) {
		c := testClient(`{"ok":false,"error":"not_in_channel"}`, nil)
		err := c.SendDM("U1", "hi")
		if err == nil {
			t.Fatal("SendDM() error = nil, want an error")
		}
		if !strings.Contains(err.Error(), "not_in_channel") {
			t.Errorf("error = %q, want it to contain not_in_channel", err)
		}
	})

	t.Run("non-JSON response body is a decode error", func(t *testing.T) {
		c := testClient(`this is not json`, nil)
		err := c.SendDM("U1", "hi")
		if err == nil {
			t.Fatal("SendDM() error = nil, want an error")
		}
		if !strings.Contains(err.Error(), "slack decode") {
			t.Errorf("error = %q, want it to be wrapped as a decode error", err)
		}
	})
}

// TestSendDMNonJSONEscapes pins a real defect without fixing it: SendDM builds
// its request body with fmt.Sprintf %q, which escapes control bytes using Go
// escapes (\a, \v) that JSON does not recognize. A nag message containing a
// bell or vertical-tab byte therefore ships a body the real Slack API would
// reject as malformed. Callers here just prove the body is invalid JSON.
func TestSendDMNonJSONEscapes(t *testing.T) {
	var body []byte
	c := testClient(`{"ok":true}`, func(r *http.Request) { body = readBody(t, r) })

	text := "ping \a bell \v vt"
	if err := c.SendDM("U1", text); err != nil {
		t.Fatalf("SendDM() error = %v", err)
	}

	var payload map[string]string
	err := json.Unmarshal(body, &payload)
	if err == nil {
		t.Fatalf("json.Unmarshal(%q) succeeded, but %q for input %q produced a non-JSON \\a/\\v escape", body, body, text)
	}
	if !strings.Contains(err.Error(), "invalid character 'a' in string escape code") {
		t.Fatalf("expected SendDM's body %q to trip json.Unmarshal on the \\a escape, got: %v", body, err)
	}
}

func TestListUsers(t *testing.T) {
	t.Run("filters deleted and bot members and maps profile fields", func(t *testing.T) {
		resp := `{
			"ok": true,
			"members": [
				{"id":"U1","profile":{"display_name":"alice","real_name":"Alice A"},"deleted":false,"is_bot":false},
				{"id":"U2","profile":{"display_name":"deleted-d","real_name":"Deleted D"},"deleted":true,"is_bot":false},
				{"id":"U3","profile":{"display_name":"bot-b","real_name":"Bot B"},"deleted":false,"is_bot":true},
				{"id":"U4","profile":{"display_name":"both","real_name":"Both B"},"deleted":true,"is_bot":true}
			],
			"error": ""
		}`
		c := testClient(resp, nil)

		users, err := c.ListUsers()
		if err != nil {
			t.Fatalf("ListUsers() error = %v", err)
		}
		if len(users) != 1 {
			t.Fatalf("got %d users %+v, want only the normal member", len(users), users)
		}
		u := users[0]
		if u.ID != "U1" || u.DisplayName != "alice" || u.RealName != "Alice A" {
			t.Errorf("user = %+v, want U1/alice/Alice A", u)
		}
	})

	t.Run("GET sends no content-type header", func(t *testing.T) {
		var req *http.Request
		c := testClient(`{"ok":true,"members":[]}`, func(r *http.Request) { req = r })

		if _, err := c.ListUsers(); err != nil {
			t.Fatalf("ListUsers() error = %v", err)
		}
		if req == nil {
			t.Fatal("no request was sent")
		}
		if req.Method != http.MethodGet {
			t.Errorf("method = %q, want GET", req.Method)
		}
		if req.URL.String() != "https://slack.com/api/users.list" {
			t.Errorf("url = %q, want https://slack.com/api/users.list", req.URL)
		}
		if got := req.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Errorf("Authorization = %q, want Bearer test-token", got)
		}
		if got := req.Header.Get("Content-Type"); got != "" {
			t.Errorf("Content-Type = %q, want it to be absent on a body-less GET", got)
		}
	})

	t.Run("ok:false returns wrapped error and nil users", func(t *testing.T) {
		c := testClient(`{"ok":false,"error":"invalid_auth"}`, nil)
		users, err := c.ListUsers()
		if err == nil {
			t.Fatal("ListUsers() error = nil, want an error")
		}
		if !strings.Contains(err.Error(), "invalid_auth") {
			t.Errorf("error = %q, want it to contain invalid_auth", err)
		}
		if users != nil {
			t.Errorf("users = %+v, want nil", users)
		}
	})

	t.Run("empty members returns nil users and no error", func(t *testing.T) {
		c := testClient(`{"ok":true,"members":[]}`, nil)
		users, err := c.ListUsers()
		if err != nil {
			t.Fatalf("ListUsers() error = %v", err)
		}
		if users != nil {
			t.Errorf("users = %+v, want nil", users)
		}
	})
}
