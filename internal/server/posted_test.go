package server

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/nag"
)

// With the #reviews gate on, the plan holds only PRs posted in the channel since the start date: acme/catalog#10
// (alice's) was posted after it, #11 (bob's) before it, so only #10 is planned. A missing list plans nothing.
func TestReviewsPostedGate(t *testing.T) {
	s, _ := bootedServer(t, nag.Settings{Mode: nag.Shadow, AdminLogin: "admin-login"})
	people, err := s.nagPeople()
	if err != nil {
		t.Fatal(err)
	}
	planned := func() map[string]bool {
		t.Helper()
		_, prs, err := s.planner(tuesday2pm, nag.Shadow, false, people)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, pr := range prs {
			out[pr.Facts.Author] = true
		}
		return out
	}
	if got := planned(); !got["alice"] || !got["bob"] {
		t.Fatalf("no gate: planned %v, want both PRs", got)
	}

	list := filepath.Join(t.TempDir(), "reviews-posted.txt")
	if err := os.WriteFile(list, []byte("acme/catalog#10 2026-11-02T15:00:00Z\nacme/catalog#11 2026-10-30T15:00:00Z\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s.posted = &postedGate{path: list, since: time.Date(2026, 11, 2, 5, 0, 0, 0, time.UTC)}
	if got := planned(); !got["alice"] || got["bob"] {
		t.Fatalf("gate on: planned %v, want only alice's #10", got)
	}

	s.posted = &postedGate{path: filepath.Join(t.TempDir(), "missing.txt"), since: s.posted.since}
	if _, _, err := s.planner(tuesday2pm, nag.Shadow, false, people); err == nil {
		t.Fatal("a missing list planned anyway; it must fail closed")
	}
	if res := s.nagTick(tuesday2pm); res.Rows != 0 {
		t.Fatalf("a missing list planned %d rows", res.Rows)
	}
}
