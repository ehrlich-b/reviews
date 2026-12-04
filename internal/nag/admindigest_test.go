package nag

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
)

// priorSent is n DMs live really sent earlier today, to n other people.
func priorSent(t *testing.T, store *db.Store, n int) {
	t.Helper()
	var rows []db.NagPlanRow
	for i := 0; i < n; i++ {
		rows = append(rows, db.NagPlanRow{RunID: "prior", At: "2026-11-03T15:00:00Z", Day: "2026-11-03", Mode: "live",
			Recipient: fmt.Sprintf("p%02d", i), Repo: "acme/catalog", Number: 700 + i, Court: "reviewer", Role: "routed", WouldSend: true})
	}
	if err := store.InsertNagPlan(rows); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		if err := store.MarkNagSent("2026-11-03", fmt.Sprintf("p%02d", i)); err != nil {
			t.Fatal(err)
		}
	}
}

func liveTickAt(store *db.Store, slack *fakeSlack, now time.Time, fyi string, es []Entry) (Result, error) {
	tick := &Tick{Store: store, Sender: slack, Settings: settings(Live, "bob"), Mode: Live, Now: now, RunID: fmt.Sprint(now.Unix()),
		People: people("bob", "admin-login"), Reread: noChange, AdminFYI: fyi}
	return tick.Run(es)
}

// The admin's daily digest in live too: one DM a weekday, 17:00-18:00 their time, with what went out
// (only what live really sent), then the FYI lines (held back with their reasons, older than 30 days). It counts
// against the day cap like any DM, and goes once a day.
func TestAdminDigestInLive(t *testing.T) {
	ny := loadLocation(DefaultTZ)
	fyi := "Held back: 1 batch · https://reviews.example.com/nag#held-back\n• catalog#77, waiting 2.0 d: nobody has room today (at today's cap: bob)\nOlder than 30 days: 0 PRs · https://reviews.example.com/nag#older-30"

	// Before 17:00: bob's DM only.
	store, slack := testStore(t), &fakeSlack{}
	if _, err := liveTickAt(store, slack, time.Date(2026, 11, 3, 16, 5, 0, 0, ny), fyi, entriesFor("bob")); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(slack.to(), ","); got != "U-bob" {
		t.Fatalf("16:05 sent to %s", got)
	}
	// 17:05: the admin's digest, with what went out and the FYI.
	if _, err := liveTickAt(store, slack, time.Date(2026, 11, 3, 17, 5, 0, 0, ny), fyi, nil); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(slack.to(), ","); got != "U-bob,U-admin-login" {
		t.Fatalf("17:05 sent to %s", got)
	}
	text := slack.sent[1]
	if !strings.HasPrefix(text, "U-admin-login: reviews nag (live): 1 people told in the last 24 hours.\n") ||
		!strings.Contains(text, "\nbob:\n  - acme/catalog#100 [reviewer/routed]") || !strings.Contains(text, "\n"+fyi+"\n") ||
		strings.Contains(text, "dry run") {
		t.Fatalf("admin digest:\n%s", text)
	}
	// Once a day.
	if _, err := liveTickAt(store, slack, time.Date(2026, 11, 3, 17, 35, 0, 0, ny), fyi, nil); err != nil {
		t.Fatal(err)
	}
	if len(slack.sent) != 2 {
		t.Fatalf("second admin digest: %v", slack.to())
	}
	// The next day it counts as one of the last 24 hours' DMs; at 17:00 it is due again.
	next := &Tick{Store: store, Settings: settings(Live), Mode: Live, Now: time.Date(2026, 11, 4, 17, 0, 0, 0, ny), People: people("admin-login")}
	if due, sent := next.liveAdminDigest(); due != 1 || sent != 1 {
		t.Fatalf("next day: due %d, sent %d", due, sent)
	}

	// The day cap counts it: 38 sent earlier + bob + the admin's digest = 40 is under the cap ...
	store, slack = testStore(t), &fakeSlack{}
	priorSent(t, store, MaxDMsPerDay-2)
	if res, err := liveTickAt(store, slack, time.Date(2026, 11, 3, 17, 5, 0, 0, ny), fyi, entriesFor("bob")); err != nil || res.Tripped != "" {
		t.Fatalf("40 DMs tripped: %v %s", err, res.Tripped)
	}
	// ... and 39 + bob + the admin's digest = 41 trips it, where without the digest 40 wouldn't.
	store, slack = testStore(t), &fakeSlack{}
	priorSent(t, store, MaxDMsPerDay-1)
	if res, err := liveTickAt(store, slack, time.Date(2026, 11, 3, 17, 5, 0, 0, ny), fyi, entriesFor("bob")); err != nil || res.Tripped == "" {
		t.Fatalf("41 DMs didn't trip: %v", err)
	}
	if strings.Contains(strings.Join(slack.to(), ","), "U-bob") {
		t.Fatalf("sent after the trip: %v", slack.to())
	}
	// A weekend: no digest.
	store, slack = testStore(t), &fakeSlack{}
	if _, err := liveTickAt(store, slack, time.Date(2026, 11, 7, 17, 5, 0, 0, ny), fyi, nil); err != nil || len(slack.sent) != 0 {
		t.Fatalf("Saturday: %v %v", err, slack.to())
	}
}
