package server

import (
	"testing"

	"github.com/ehrlich-b/reviews/internal/db"
)

// The nag's groups are the main page's ticket groups (pull_requests.ticket_key through groupByTicket), plus PRs with
// no ticket first posted in the same #reviews message: they join a ticket group posted with them, or form a
// "No ticket" group of their own. A ticketed PR never leaves its ticket.
func TestNagGroups(t *testing.T) {
	tk := func(s string) *string { return &s }
	prs := []*db.PullRequest{
		{Repo: "o/cms", Number: 1, TicketKey: tk("ABC-1")},
		{Repo: "o/catalog", Number: 2, TicketKey: tk("ABC-1")},
		{Repo: "o/connect", Number: 3}, // no ticket, posted with #1
		{Repo: "o/cms", Number: 2036},  // a [No ticket] stack, one message
		{Repo: "o/catalog", Number: 2588},
		{Repo: "o/connect", Number: 2384},
		{Repo: "o/bolt", Number: 9, TicketKey: tk("ABC-2")}, // ticketed, posted with the stack: stays ABC-2
		{Repo: "o/bolt", Number: 10},                        // alone
	}
	posted := []db.ReviewsPosted{
		{Repo: "o/cms", Number: 1, TS: "100.1"}, {Repo: "o/connect", Number: 3, TS: "100.1"},
		{Repo: "o/cms", Number: 2036, TS: "200.2"}, {Repo: "o/catalog", Number: 2588, TS: "200.2"},
		{Repo: "o/connect", Number: 2384, TS: "200.2"}, {Repo: "o/bolt", Number: 10, TS: "300.3"},
	}
	g := nagGroups(prs, posted)
	want := map[string]nagGroup{
		"o/cms#1": {"ABC-1", "ABC-1"}, "o/catalog#2": {"ABC-1", "ABC-1"}, "o/connect#3": {"ABC-1", "ABC-1"},
		"o/cms#2036": {"posted:200.2", "No ticket"}, "o/catalog#2588": {"posted:200.2", "No ticket"},
		"o/connect#2384": {"posted:200.2", "No ticket"}, "o/bolt#9": {"ABC-2", "ABC-2"},
	}
	for k, w := range want {
		if g[k] != w {
			t.Errorf("%s: got %+v, want %+v", k, g[k], w)
		}
	}
	if _, ok := g["o/bolt#10"]; ok {
		t.Errorf("a PR alone in its message got a group: %+v", g["o/bolt#10"])
	}
}
