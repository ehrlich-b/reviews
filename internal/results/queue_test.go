package results

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

var now = time.Date(2026, 1, 12, 16, 40, 0, 0, time.UTC)

func queueFile(t *testing.T, raw string) *Queue {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "queue.json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	return store.Queue(now)
}

func TestAQueueFileThatSaysNothingNow(t *testing.T) {
	for name, raw := range map[string]string{
		"old":     `{"updated_at":"2026-01-12T16:19:59Z","enabled":true,"sets":{}}`,
		"future":  `{"updated_at":"2026-01-12T17:19:59Z","enabled":true,"sets":{}}`,
		"damaged": `{"updated_at":"2026-01-12T16:39:59Z","enabled":tr`,
		"no time": `{"enabled":true,"sets":{}}`,
	} {
		if q := queueFile(t, raw); q != nil {
			t.Errorf("%s: %+v, want nothing to go by", name, q)
		}
	}
	if q := queueFile(t, `{"updated_at":"2026-01-12T16:20:01Z","enabled":true,"sets":{}}`); q == nil {
		t.Error("a file 19 minutes old was not used")
	}
}

func TestNextReview(t *testing.T) {
	const head = `{"updated_at":"2026-01-12T16:39:30Z","enabled":true,"sets":{"S-1":`
	const off = `{"updated_at":"2026-01-12T16:39:30Z","enabled":false,"sets":{}}`
	kick := now.Add(-time.Minute)
	for _, c := range []struct {
		name, file string
		kicked     *time.Time
		current    bool
		want       string
	}{
		{"a current review", head + `{"revision":"r1","state":"pending","reason":"quiet"}}}`, &kick, true,
			`{"state":"none","reason":null,"not_before":null,"kicked_at":null}`},
		{"no file", "", nil, false, `{"state":"none","reason":"unknown","not_before":null,"kicked_at":null}`},
		{"no file, kicked", "", &kick, false, `{"state":"pending","reason":"unknown","not_before":null,"kicked_at":"2026-01-12T16:39:00Z"}`},
		{"off", off, nil, false, `{"state":"none","reason":"off","not_before":null,"kicked_at":null}`},
		{"off, kicked", off, &kick, false, `{"state":"pending","reason":"off","not_before":null,"kicked_at":"2026-01-12T16:39:00Z"}`},
		{"waiting", head + `{"revision":"r1","state":"pending","reason":"quiet","not_before":"2026-01-12T16:45:00Z"}}}`, nil, false,
			`{"state":"pending","reason":"quiet","not_before":"2026-01-12T16:45:00Z","kicked_at":null}`},
		{"a kick the scheduler hasn't seen skips the wait", head + `{"revision":"r1","state":"pending","reason":"quiet","not_before":"2026-01-12T16:45:00Z"}}}`,
			&kick, false, `{"state":"pending","reason":"queued","not_before":null,"kicked_at":"2026-01-12T16:39:00Z"}`},
		{"a kick the scheduler has seen", head + `{"revision":"r1","state":"pending","reason":"budget","not_before":"2026-01-13T00:00:00Z","kicked_at":"2026-01-12T16:39:00.000Z"}}}`,
			&kick, false, `{"state":"pending","reason":"budget","not_before":"2026-01-13T00:00:00Z","kicked_at":"2026-01-12T16:39:00Z"}`},
		{"a kick only the scheduler knows", head + `{"revision":"r1","state":"pending","reason":"queued","kicked_at":"2026-01-12T16:30:00.000Z","kick_used":"2026-01-12T16:30:00.000Z"}}}`,
			nil, false, `{"state":"pending","reason":"queued","not_before":null,"kicked_at":"2026-01-12T16:30:00Z"}`},
		{"running", head + `{"revision":"r1","state":"running","kicked_at":"2026-01-12T16:30:00.000Z"}}}`, nil, false,
			`{"state":"running","reason":null,"not_before":null,"kicked_at":"2026-01-12T16:30:00Z"}`},
		{"running on older commits", head + `{"revision":"r0","state":"running","kicked_at":"2026-01-12T16:30:00.000Z"}}}`, nil, false,
			`{"state":"none","reason":"unknown","not_before":null,"kicked_at":null}`},
		{"running on older commits, kicked", head + `{"revision":"r0","state":"running","kicked_at":"2026-01-12T16:30:00.000Z"}}}`, &kick, false,
			`{"state":"pending","reason":"queued","not_before":null,"kicked_at":"2026-01-12T16:39:00Z"}`},
		{"pushed since the file", head + `{"revision":"r0","state":"none","reason":null}}}`, nil, false,
			`{"state":"none","reason":"unknown","not_before":null,"kicked_at":null}`},
		{"not listed yet", `{"updated_at":"2026-01-12T16:39:30Z","enabled":true,"sets":{}}`, nil, false,
			`{"state":"none","reason":"unknown","not_before":null,"kicked_at":null}`},
		{"not covered", head + `{"revision":"r1","state":"none","reason":"not_covered","kicked_at":"2026-01-12T16:39:00.000Z"}}}`, &kick, false,
			`{"state":"none","reason":"not_covered","not_before":null,"kicked_at":"2026-01-12T16:39:00Z"}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			var q *Queue
			if c.file != "" {
				if q = queueFile(t, c.file); q == nil {
					t.Fatal("the file was not read")
				}
			}
			got, err := json.Marshal(NextReview(q, "S-1", "r1", c.kicked, c.current))
			if err != nil || string(got) != c.want {
				t.Errorf("got  %s\nwant %s", got, c.want)
			}
		})
	}
}

func TestStatusWithWhatIsToCome(t *testing.T) {
	r1 := "r1"
	for _, c := range []struct{ status, next, want string }{
		{None, Pending, Pending}, {None, None, None}, {Done, Pending, Done}, {Failed, Pending, Failed},
		{Running, Running, Running}, {Running, Pending, Pending}, {Running, None, Running},
	} {
		if got := (Status{Status: c.status, Revision: &r1}).With(Next{State: c.next}, r1, true, time.Now()).Status; got != c.want {
			t.Errorf("%s with next %s is %s, want %s", c.status, c.next, got, c.want)
		}
	}
	// A run on older commits is no witness about these.
	if got := (Status{Status: Running, Revision: &r1}).With(Next{State: Pending}, "r2", true, time.Now()).Status; got != Running {
		t.Errorf("another revision's run became %s", got)
	}
}
