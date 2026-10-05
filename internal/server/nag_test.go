package server

import (
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/slack"
)

type fakeSlackClient struct {
	messages []string
	sendErr  error
}

func (c *fakeSlackClient) SendDM(_ string, text string) error {
	c.messages = append(c.messages, text)
	return c.sendErr
}

func (c *fakeSlackClient) ListUsers() ([]slack.SlackUser, error) {
	return nil, nil
}

type fakePRVerifier struct {
	states map[string]bool
	err    error
	calls  []string
}

func (v *fakePRVerifier) IsPullRequestOpen(repo string, number int) (bool, error) {
	key := repo + "#" + strconv.Itoa(number)
	v.calls = append(v.calls, key)
	if v.err != nil {
		return false, v.err
	}
	return v.states[key], nil
}

func TestRunNagExcludesStaleClosedMergedAndResolvedPRs(t *testing.T) {
	verifier := &fakePRVerifier{states: map[string]bool{
		"org/repo#1": true,
		"org/repo#2": false,
		"org/repo#3": false,
		"org/repo#4": false,
	}}
	server, slackClient, store := testNagServer(t, verifier,
		testNagPR(1, "still open"),
		testNagPR(2, "closed remotely"),
		testNagPR(3, "merged remotely"),
		testNagPR(4, "resolved remotely"),
	)
	defer store.Close()

	server.runNag()

	if len(slackClient.messages) != 1 {
		t.Fatalf("sent %d messages, want 1", len(slackClient.messages))
	}
	message := slackClient.messages[0]
	if !strings.Contains(message, "still open") {
		t.Errorf("message did not include open PR: %q", message)
	}
	for _, stale := range []string{"closed remotely", "merged remotely", "resolved remotely"} {
		if strings.Contains(message, stale) {
			t.Errorf("message included stale PR %q: %q", stale, message)
		}
	}
}

func TestRunNagVerificationFailureSendsNothing(t *testing.T) {
	server, slackClient, store := testNagServer(t, &fakePRVerifier{err: errors.New("GitHub unavailable")}, testNagPR(1, "old PR"))
	defer store.Close()

	server.runNag()

	if len(slackClient.messages) != 0 {
		t.Fatalf("sent %d messages after verification failure", len(slackClient.messages))
	}
	lastNag, err := store.GetLastNag("author:alice")
	if err != nil {
		t.Fatalf("get last nag: %v", err)
	}
	if lastNag != "" {
		t.Errorf("recorded reminder after verification failure: %q", lastNag)
	}
}

func TestRunNagReopenedPRCanRemindAndDailyDedupes(t *testing.T) {
	verifier := &fakePRVerifier{states: map[string]bool{"org/repo#1": false}}
	server, slackClient, store := testNagServer(t, verifier, testNagPR(1, "reopened later"))
	defer store.Close()

	server.runNag()
	if len(slackClient.messages) != 0 {
		t.Fatalf("sent %d messages for a closed PR", len(slackClient.messages))
	}

	verifier.states["org/repo#1"] = true
	server.runNag()
	if len(slackClient.messages) != 1 {
		t.Fatalf("sent %d messages after reopening, want 1", len(slackClient.messages))
	}

	server.runNag()
	if len(slackClient.messages) != 1 {
		t.Fatalf("sent %d messages after repeated same-day run, want 1", len(slackClient.messages))
	}
}

func TestRunNagWithoutVerifierSendsNothing(t *testing.T) {
	server, slackClient, store := testNagServer(t, nil, testNagPR(1, "old PR"))
	defer store.Close()

	server.runNag()

	if len(slackClient.messages) != 0 {
		t.Fatalf("sent %d messages without an authoritative verifier", len(slackClient.messages))
	}
}

func TestRunNagLogWriteFailureSendsNothingOnRepeatedRuns(t *testing.T) {
	verifier := &fakePRVerifier{states: map[string]bool{"org/repo#1": true}}
	server, slackClient, store := testNagServer(t, verifier, testNagPR(1, "old PR"))
	defer store.Close()
	if _, err := store.DB().Exec(`CREATE TRIGGER fail_nag_log BEFORE INSERT ON nag_log BEGIN SELECT RAISE(FAIL, 'disk full'); END`); err != nil {
		t.Fatalf("create nag log failure trigger: %v", err)
	}

	server.runNag()
	server.runNag()

	if len(slackClient.messages) != 0 {
		t.Fatalf("sent %d messages despite durable reminder-log failure", len(slackClient.messages))
	}
}

func TestRunNagSendsEachAuthorBeforeVerifyingAnother(t *testing.T) {
	store, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer store.Close()
	for _, mapping := range []struct {
		author string
		userID string
	}{
		{author: "alice", userID: "U1"},
		{author: "bob", userID: "U2"},
	} {
		if err := store.SetSlackMapping(mapping.author, mapping.userID, "Etc/UTC"); err != nil {
			t.Fatalf("set slack mapping for %s: %v", mapping.author, err)
		}
	}
	for _, pr := range []*db.PullRequest{
		testNagPRForAuthor(1, "alice", "alice old PR"),
		testNagPRForAuthor(2, "bob", "bob old PR"),
	} {
		if err := store.UpsertPR(pr); err != nil {
			t.Fatalf("upsert %s#%d: %v", pr.Repo, pr.Number, err)
		}
	}

	verifier := &closePreviouslyVerifiedPR{
		states: map[string]bool{"org/repo#1": true, "org/repo#2": true},
	}
	client := &stateCheckingSlackClient{
		verifier: verifier,
		prByUser: map[string]string{"U1": "org/repo#1", "U2": "org/repo#2"},
	}
	server := &Server{
		store:            store,
		slackClient:      client,
		prVerifier:       verifier,
		nagThresholdDays: 7,
		clock:            testNagTime,
	}

	server.runNag()

	if len(client.sentWhileClosed) != 0 {
		t.Fatalf("sent reminders for PRs closed after their verification: %v", client.sentWhileClosed)
	}
	if len(client.messages) != 2 {
		t.Fatalf("sent %d messages, want 2", len(client.messages))
	}
}

func TestRunNagDedupeSurvivesFreshServersAndExpiresNextDay(t *testing.T) {
	verifier := &fakePRVerifier{states: map[string]bool{"org/repo#1": true}}
	server, firstClient, store := testNagServer(t, verifier, testNagPR(1, "old PR"))
	defer store.Close()

	server.runNag()
	if len(firstClient.messages) != 1 {
		t.Fatalf("first server sent %d messages, want 1", len(firstClient.messages))
	}

	sameDayClient := &fakeSlackClient{}
	sameDayServer := testNagServerForStore(store, verifier, sameDayClient, testNagTime)
	sameDayServer.runNag()
	if len(sameDayClient.messages) != 0 {
		t.Fatalf("fresh server sent %d duplicate same-day messages", len(sameDayClient.messages))
	}

	nextDayClient := &fakeSlackClient{}
	nextDayServer := testNagServerForStore(store, verifier, nextDayClient, func() time.Time {
		return testNagTime().Add(24 * time.Hour)
	})
	nextDayServer.runNag()
	if len(nextDayClient.messages) != 1 {
		t.Fatalf("next-day server sent %d messages, want 1", len(nextDayClient.messages))
	}
}

func TestRunNagSlackFailureReservesReminderForTheDay(t *testing.T) {
	verifier := &fakePRVerifier{states: map[string]bool{"org/repo#1": true}}
	server, failingClient, store := testNagServer(t, verifier, testNagPR(1, "old PR"))
	defer store.Close()
	failingClient.sendErr = errors.New("Slack unavailable")

	server.runNag()
	server.runNag()
	if len(failingClient.messages) != 1 {
		t.Fatalf("attempted %d Slack sends after same-day failure, want 1", len(failingClient.messages))
	}

	sameDayClient := &fakeSlackClient{}
	testNagServerForStore(store, verifier, sameDayClient, testNagTime).runNag()
	if len(sameDayClient.messages) != 0 {
		t.Fatalf("fresh server retried %d same-day Slack failures", len(sameDayClient.messages))
	}
}

func TestNewWithoutSlackKeepsDryRunMode(t *testing.T) {
	store, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer store.Close()
	if err := store.SetSlackMapping("alice", "U1", "Etc/UTC"); err != nil {
		t.Fatalf("set slack mapping: %v", err)
	}
	if err := store.UpsertPR(testNagPR(1, "old PR")); err != nil {
		t.Fatalf("upsert PR: %v", err)
	}

	server := New(store, nil, nil, Config{NagThresholdDays: 7})
	if server.slackClient != nil {
		t.Fatal("New retained a non-nil Slack interface with no Slack client")
	}
	server.prVerifier = &fakePRVerifier{states: map[string]bool{"org/repo#1": true}}
	server.clock = testNagTime
	server.runNag()

	lastNag, err := store.GetLastNag("author:alice")
	if err != nil {
		t.Fatalf("get last nag: %v", err)
	}
	if lastNag == "" {
		t.Fatal("no-Slack run did not reserve its dry-run reminder")
	}
}

func testNagServer(t *testing.T, verifier pullRequestVerifier, prs ...*db.PullRequest) (*Server, *fakeSlackClient, *db.Store) {
	t.Helper()
	store, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := store.SetSlackMapping("alice", "U1", "Etc/UTC"); err != nil {
		store.Close()
		t.Fatalf("set slack mapping: %v", err)
	}
	for _, pr := range prs {
		if err := store.UpsertPR(pr); err != nil {
			store.Close()
			t.Fatalf("upsert %s#%d: %v", pr.Repo, pr.Number, err)
		}
	}
	client := &fakeSlackClient{}
	return testNagServerForStore(store, verifier, client, testNagTime), client, store
}

func testNagPR(number int, title string) *db.PullRequest {
	return testNagPRForAuthor(number, "alice", title)
}

func testNagPRForAuthor(number int, author, title string) *db.PullRequest {
	return &db.PullRequest{
		Repo:         "org/repo",
		Number:       number,
		Title:        title,
		Author:       author,
		URL:          "https://example.test/pull/" + strconv.Itoa(number),
		CreatedAt:    testNagTime().Add(-8 * 24 * time.Hour).Format(time.RFC3339),
		TriageBucket: "needs_review",
	}
}

func testNagServerForStore(store *db.Store, verifier pullRequestVerifier, client slackClient, clock func() time.Time) *Server {
	return &Server{
		store:            store,
		slackClient:      client,
		prVerifier:       verifier,
		nagThresholdDays: 7,
		clock:            clock,
	}
}

type closePreviouslyVerifiedPR struct {
	states   map[string]bool
	previous string
}

func (v *closePreviouslyVerifiedPR) IsPullRequestOpen(repo string, number int) (bool, error) {
	key := repo + "#" + strconv.Itoa(number)
	if v.previous != "" && v.previous != key {
		v.states[v.previous] = false
	}
	v.previous = key
	return v.states[key], nil
}

type stateCheckingSlackClient struct {
	verifier        *closePreviouslyVerifiedPR
	prByUser        map[string]string
	messages        []string
	sentWhileClosed []string
}

func (c *stateCheckingSlackClient) SendDM(userID, text string) error {
	c.messages = append(c.messages, text)
	if key := c.prByUser[userID]; !c.verifier.states[key] {
		c.sentWhileClosed = append(c.sentWhileClosed, key)
	}
	return nil
}

func (c *stateCheckingSlackClient) ListUsers() ([]slack.SlackUser, error) {
	return nil, nil
}

func testNagTime() time.Time {
	return time.Date(2026, time.October, 5, 14, 0, 0, 0, time.UTC)
}
