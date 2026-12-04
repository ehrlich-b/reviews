package server

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/nag"
	"github.com/ehrlich-b/reviews/internal/reviewsposted"
	"github.com/ehrlich-b/reviews/internal/slack"
)

// The sigma team's rotation: the team's posts go to #team-sigma unless they're cross-cutting, and every member of
// the team takes part. These tests run the whole server path: #team-sigma is read
// by the same reader as #reviews (a fake conversations.history), the roster is the database's, and the planner routes.

const teamSigma = "C10000001"

var (
	sigma      = []string{"Blaze", "beck-m-lane", "delia-y", "mabel1", "sven"}
	teamSince  = time.Date(2026, 11, 2, 5, 0, 0, 0, time.UTC) // NAG_TEAM_CHANNELS_SINCE: midnight New York, 11/2
	teamPostAt = time.Date(2026, 11, 2, 15, 0, 0, 0, time.UTC)
)

// chanHistory is conversations.history for several channels at once, one page each, newer than oldest.
type chanHistory map[string][]slack.Message

func (h chanHistory) History(channel, oldest, cursor string, limit int) (slack.HistoryPage, error) {
	o, _ := reviewsposted.TSTime(oldest)
	var out []slack.Message
	for _, m := range h[channel] {
		if at, _ := reviewsposted.TSTime(m.TS); at.After(o) {
			out = append(out, m)
		}
	}
	return slack.HistoryPage{Messages: out}, nil
}

func prLink(repo string, n int) string {
	return fmt.Sprintf("<https://github.com/%s/pull/%d|%s#%d>", repo, n, repo, n)
}

// sigmaWorld is a server with acme/catalog as the only policy repo, the general pool carol and dave (each qualified in
// catalog), the sigma team on the roster, all mapped and on the allowlist, and #reviews fed by a posted list. Prior
// rotation work on 11/2 (mesh#1-3, each S, posted in #team-sigma and merged): Blaze reviewed 3, beck-m-lane 2,
// delia-y 1, mabel1 1, sven none.
type sigmaWorld struct {
	t       *testing.T
	s       *Server
	team    chanHistory
	reviews []string // "owner/repo#n RFC3339" lines of the #reviews list
	file    string
}

func newSigmaWorld(t *testing.T) *sigmaWorld {
	t.Helper()
	st := liveSettings()
	s, _ := bootedServer(t, st)
	s.orgs = []string{"acme"}
	s.fullSyncOK = tuesday2pm
	w := &sigmaWorld{t: t, s: s, team: chanHistory{}, file: filepath.Join(t.TempDir(), "posted.txt")}
	var hist []db.StatsPR
	for i := 0; i < 7; i++ {
		who := "carol"
		if i >= 4 {
			who = "dave"
		}
		hist = append(hist, db.StatsPR{Repo: "acme/catalog", Number: 100 + i, Author: "zed", AuthorKind: "human", CreatedAt: "2026-10-19T12:00:00Z",
			ReadyAt: "2026-10-19T12:00:00Z", MergedAt: "2026-10-20T12:00:00Z", MergeKnown: true, Lines: 50, SizeLines: 50, Source: "seed",
			Reviews: []db.StatsReview{{Key: fmt.Sprintf("r%d", i), Reviewer: who, ReviewerKind: "human", State: "APPROVED", SubmittedAt: "2026-10-20T10:00:00Z"}}})
	}
	// mesh#4 is sven's own, with their own comment review: an author's review of their own PR is no rotation
	// work.
	prior := map[int][]string{1: {"Blaze", "beck-m-lane", "delia-y", "mabel1"}, 2: {"Blaze", "beck-m-lane"}, 3: {"Blaze"}, 4: {"sven"}}
	for n, who := range prior {
		author := "zed"
		if n == 4 {
			author = "sven"
		}
		pr := db.StatsPR{Repo: "acme/mesh", Number: n, Author: author, AuthorKind: "human", CreatedAt: "2026-11-02T13:00:00Z",
			ReadyAt: "2026-11-02T13:00:00Z", MergedAt: "2026-11-02T20:00:00Z", MergeKnown: true, Lines: 50, SizeLines: 50, Source: "gitea"}
		for i, l := range who {
			pr.Reviews = append(pr.Reviews, db.StatsReview{Key: fmt.Sprintf("m%d-%d", n, i), Reviewer: l, ReviewerKind: "human", State: "APPROVED", SubmittedAt: "2026-11-02T18:00:00Z"})
		}
		hist = append(hist, pr)
		w.post(time.Date(2026, 11, 2, 14, n, 0, 0, time.UTC), "acme/mesh", n)
	}
	if err := s.store.UpsertStatsPRs(hist); err != nil {
		t.Fatal(err)
	}
	s.store.CreateTeam("sigma")
	for _, l := range append(slices.Clone(sigma), "carol", "dave") {
		s.store.SetSlackMapping(l, "U-"+l, "America/New_York")
		s.nagSettings.Allowlist[l] = true
	}
	for _, l := range sigma {
		s.store.AddTeamMembership("sigma", l)
	}
	s.posted = &postedGate{since: readerSince, path: w.file, store: s.store}
	return w
}

// pr adds an open PR, its facts with the author and, optionally, a request.
func (w *sigmaWorld) pr(repo string, n int, author, title string, requested ...string) {
	w.t.Helper()
	facts := fmt.Sprintf(`{"author":%q,"author_kind":"human","created_at":"2026-10-01T00:00:00Z"`, author)
	if len(requested) > 0 {
		facts += fmt.Sprintf(`,"requested":[%q],"request_events":[{"login":%q,"at":"2026-10-02T00:00:00Z"}]`, requested[0], requested[0])
	}
	facts += "}"
	if err := w.s.store.UpsertPR(&db.PullRequest{Repo: repo, Number: n, Title: title, Author: author, URL: fmt.Sprintf("https://github.com/%s/pull/%d", repo, n),
		TriageBucket: "needs_review", CreatedAt: "2026-10-01T00:00:00Z", UpdatedAt: "2026-10-28T00:00:00Z", SyncedAt: "2026-11-03T18:59:00Z", Facts: &facts}); err != nil {
		w.t.Fatal(err)
	}
}

// post puts a message in #team-sigma linking these PRs ("repo", n pairs).
func (w *sigmaWorld) post(at time.Time, pairs ...any) {
	var links []string
	for i := 0; i < len(pairs); i += 2 {
		links = append(links, prLink(pairs[i].(string), pairs[i+1].(int)))
	}
	w.team[teamSigma] = append(w.team[teamSigma], slack.Message{TS: reviewsposted.SlackTS(at), Text: "please review " + strings.Join(links, " ")})
}

// postReviews puts a PR in #reviews (the gate's posted list).
func (w *sigmaWorld) postReviews(repo string, n int, at time.Time) {
	w.reviews = append(w.reviews, fmt.Sprintf("%s#%d %s", repo, n, at.UTC().Format(time.RFC3339)))
}

// plan reads #team-sigma (the reader, as production does) and plans at tuesday2pm.
func (w *sigmaWorld) plan() (*nag.Planner, []nag.Entry) {
	w.t.Helper()
	if err := os.WriteFile(w.file, []byte(strings.Join(w.reviews, "\n")+"\n"), 0o600); err != nil {
		w.t.Fatal(err)
	}
	w.s.startTeamReaders([]nag.TeamChannel{{Team: "sigma", Channel: teamSigma, Tag: "#team-sigma"}}, teamSince, w.team, false)
	r := w.s.teams.readers[teamSigma]
	r.Now, r.Sleep = func() time.Time { return tuesday2pm }, func(time.Duration) {}
	if err := r.Run(); err != nil {
		w.t.Fatal(err)
	}
	people, err := w.s.nagPeople()
	if err != nil {
		w.t.Fatal(err)
	}
	p, prs, err := w.s.planner(tuesday2pm, nag.Live, false, people)
	if err != nil {
		w.t.Fatal(err)
	}
	return p, p.Plan(prs)
}

// who is each reviewer entry's recipient by PR key, and its entry.
func who(es []nag.Entry) map[string]nag.Entry {
	out := map[string]nag.Entry{}
	for _, e := range es {
		if e.Court == "reviewer" {
			out[e.PRKey()] = e
		}
	}
	return out
}

func dmText(t *testing.T, s *Server, p *nag.Planner, es []nag.Entry, login string) string {
	t.Helper()
	var shown []nag.Entry
	for _, e := range es {
		if e.Recipient == login {
			shown = append(shown, e)
		}
	}
	return s.nagLinksAt(tuesday2pm).RenderDM(login, p.DMView(login, es, shown, nil))
}

// A #team-sigma post of a mesh PR (not a policy repo) goes to a sigma member, by fair share within the team:
// sven has done none of the team's rotation work, so it's theirs, though nobody on the team is in the general
// pool or qualified in mesh; the DM line carries "(#team-sigma)".
func TestTeamChannelMinionPRGoesToTheTeamByFairShare(t *testing.T) {
	w := newSigmaWorld(t)
	w.pr("acme/mesh", 5, "zed", "Serve restore streams")
	w.post(teamPostAt, "acme/mesh", 5)
	p, es := w.plan()
	e, ok := who(es)["acme/mesh#5"]
	if !ok || e.Recipient != "sven" {
		t.Fatalf("mesh#5 went to %q (%v), want sven (least of the team's rotation work)", e.Recipient, ok)
	}
	if e.Rotation != "#team-sigma" || !strings.Contains(e.Why, "#team-sigma rotation (did 0") {
		t.Fatalf("entry %+v: want the rotation tag and why", e)
	}
	if p.Router.InPool("sven") {
		t.Fatal("sven is in the general pool: the test means to show they needn't be")
	}
	if txt := dmText(t, w.s, p, es, "sven"); !strings.Contains(txt, "Serve restore streams (#team-sigma)") {
		t.Fatalf("DM:\n%s\nwant the line tagged (#team-sigma)", txt)
	}
}

// Never outside the team: six L rotation PRs and the five members each take one (3 units, so a second would pass
// the cap of 4); the sixth is held with a reason on /nag, while carol and dave, in the general pool with room, get
// none of them.
func TestTeamRotationHeldNotRoutedOutsideWhenAllAtTheCap(t *testing.T) {
	w := newSigmaWorld(t)
	var sizes []db.StatsPR
	for n := 50; n < 56; n++ {
		w.pr("acme/echo", n, "zed", fmt.Sprintf("Big change %d", n))
		w.post(teamPostAt.Add(time.Duration(n)*time.Minute), "acme/echo", n)
		sizes = append(sizes, db.StatsPR{Repo: "acme/echo", Number: n, Author: "zed", AuthorKind: "human", CreatedAt: "2026-10-01T00:00:00Z",
			ReadyAt: "2026-10-01T00:00:00Z", Lines: 900, SizeLines: 900, Source: "gitea"})
	}
	if err := w.s.store.UpsertStatsPRs(sizes); err != nil {
		t.Fatal(err)
	}
	_, es := w.plan()
	got := map[string]int{}
	var held []nag.Entry
	for k, e := range who(es) {
		if !strings.HasPrefix(k, "acme/echo#") {
			continue
		}
		if e.Recipient == "nobody" {
			held = append(held, e)
			continue
		}
		got[e.Recipient]++
	}
	for l, n := range got {
		if !slices.Contains(sigma, l) || n != 1 {
			t.Fatalf("edge PRs: %v, want one each to the five sigma members and none outside", got)
		}
	}
	if len(got) != 5 || len(held) != 1 {
		t.Fatalf("edge PRs: %v, held %d: want 5 routed, 1 held", got, len(held))
	}
	if why := held[0].Why; !strings.Contains(why, "never outside sigma") || !strings.Contains(why, "at today's cap") {
		t.Fatalf("held why %q: want the team and the cap", why)
	}
}

// A PR posted in both #reviews and #team-sigma is cross-cutting and routes as today: catalog#10 (alice's) goes through
// the general router, untagged. A mesh PR in both isn't a policy-repo PR, so, as today, it isn't planned.
func TestPostInBothChannelsRoutesAsToday(t *testing.T) {
	w := newSigmaWorld(t)
	w.post(teamPostAt, "acme/catalog", 10)
	w.postReviews("acme/catalog", 10, teamPostAt.Add(time.Hour))
	w.pr("acme/mesh", 20, "zed", "Cross-cutting")
	w.post(teamPostAt, "acme/mesh", 20)
	w.postReviews("acme/mesh", 20, teamPostAt)
	_, es := w.plan()
	got := who(es)
	e := got["acme/catalog#10"]
	if e.Recipient != "dave" || e.Rotation != "" || strings.Contains(e.Why, "rotation") {
		t.Fatalf("catalog#10: %+v, want dave by the general router (owes most), untagged", e)
	}
	if _, ok := got["acme/mesh#20"]; ok {
		t.Fatalf("mesh#20 planned: %+v; want it unplanned, as today for a non-policy repo", got["acme/mesh#20"])
	}
}

// An author on sigma: the other four. sven has done least, but it's their own PR: delia-y and mabel1 tie
// at 1, and delia-y sorts first.
func TestTeamRotationAuthorOnTheTeamGoesToTheOtherFour(t *testing.T) {
	w := newSigmaWorld(t)
	w.pr("acme/mesh", 6, "sven", "Version sizes")
	w.post(teamPostAt, "acme/mesh", 6)
	_, es := w.plan()
	if e := who(es)["acme/mesh#6"]; e.Recipient != "delia-y" {
		t.Fatalf("mesh#6 (sven's) went to %q: %s; want delia-y", e.Recipient, e.Why)
	}
}

// A GitHub review request beats the rotation: Blaze, who has done most, was asked.
func TestGitHubRequestBeatsTheRotation(t *testing.T) {
	w := newSigmaWorld(t)
	w.pr("acme/mesh", 7, "zed", "Asked for", "Blaze")
	w.post(teamPostAt, "acme/mesh", 7)
	_, es := w.plan()
	if e := who(es)["acme/mesh#7"]; e.Recipient != "Blaze" {
		t.Fatalf("mesh#7 went to %q (%s), want Blaze, who was asked on GitHub", e.Recipient, e.Why)
	}
}

// A #team-sigma post before NAG_TEAM_CHANNELS_SINCE is ignored: day one isn't a flood of old posts.
func TestTeamPostBeforeTheStartDateIsIgnored(t *testing.T) {
	w := newSigmaWorld(t)
	w.pr("acme/mesh", 8, "zed", "Old post")
	w.post(teamSince.Add(-time.Hour), "acme/mesh", 8)
	w.pr("acme/mesh", 9, "zed", "New post")
	w.post(teamPostAt, "acme/mesh", 9)
	_, es := w.plan()
	got := who(es)
	if _, ok := got["acme/mesh#8"]; ok {
		t.Fatalf("mesh#8, posted before the start date, was planned: %+v", got["acme/mesh#8"])
	}
	if _, ok := got["acme/mesh#9"]; !ok {
		t.Fatal("mesh#9, posted after the start date, wasn't planned")
	}
}

// delia-y off the allowlist is never picked: sven's PR goes past delia-y (tied least) to mabel1, and when nobody
// else is left the held reason names delia-y.
func TestTeamRotationSkipsMembersOffTheAllowlist(t *testing.T) {
	w := newSigmaWorld(t)
	delete(w.s.nagSettings.Allowlist, "delia-y")
	w.pr("acme/mesh", 6, "sven", "Version sizes")
	w.post(teamPostAt, "acme/mesh", 6)
	_, es := w.plan()
	if e := who(es)["acme/mesh#6"]; e.Recipient != "mabel1" {
		t.Fatalf("mesh#6 went to %q (%s), want mabel1: delia-y isn't on the allowlist", e.Recipient, e.Why)
	}
	for _, e := range es {
		if e.Recipient == "delia-y" {
			t.Fatalf("delia-y was given %s", e.PRKey())
		}
	}
}

// A sigma author's #reviews post (cross-cutting, a policy repo) gets sigma teammates first once NAG_TEAMS_OFF no
// longer names sigma: mabel1 (in the pool) before dave, who owes more; with sigma off, dave, as before.
func TestSigmaAuthorReviewsPostGetsSigmaTeammatesFirst(t *testing.T) {
	w := newSigmaWorld(t)
	var hist []db.StatsPR
	for i := 0; i < 4; i++ {
		hist = append(hist, db.StatsPR{Repo: "acme/catalog", Number: 200 + i, Author: "zed", AuthorKind: "human", CreatedAt: "2026-10-19T12:00:00Z",
			ReadyAt: "2026-10-19T12:00:00Z", MergedAt: "2026-10-20T12:00:00Z", MergeKnown: true, Lines: 50, SizeLines: 50, Source: "seed",
			Reviews: []db.StatsReview{{Key: fmt.Sprintf("s%d", i), Reviewer: "mabel1", ReviewerKind: "human", State: "APPROVED", SubmittedAt: "2026-10-20T10:00:00Z"}}})
	}
	if err := w.s.store.UpsertStatsPRs(hist); err != nil {
		t.Fatal(err)
	}
	w.pr("acme/catalog", 12, "sven", "XYZ-609: Report file sizes")
	w.postReviews("acme/catalog", 12, teamPostAt)
	_, es := w.plan()
	if e := who(es)["acme/catalog#12"]; e.Recipient != "mabel1" || !strings.HasPrefix(e.Why, "teammate (sigma)") {
		t.Fatalf("catalog#12 (sven's, in #reviews) went to %q (%s), want mabel1 as a sigma teammate", e.Recipient, e.Why)
	}
	w.s.nagSettings.TeamsOff = nag.ParseTeamsOff("sigma")
	_, es = w.plan()
	if e := who(es)["acme/catalog#12"]; e.Recipient != "dave" {
		t.Fatalf("sigma off: catalog#12 went to %q, want dave, as before", e.Recipient)
	}
}

// Message-group batching, as #reviews: two no-ticket PRs in one #team-sigma message are one batch, one person, one
// DM line; and a member who reviewed an earlier PR of a ticket batch gets the rest before the rotation's order
// (Blaze, who has done most, approved mesh#40 of XYZ-1, so echo#41 is his).
func TestTeamChannelBatchesAndEarlierReviewerFirst(t *testing.T) {
	w := newSigmaWorld(t)
	w.pr("acme/mesh", 30, "zed", "No ticket one")
	w.pr("acme/echo", 31, "zed", "No ticket two")
	w.post(teamPostAt, "acme/mesh", 30, "acme/echo", 31)
	w.pr("acme/mesh", 40, "zed", "XYZ-1: part a")
	w.pr("acme/echo", 41, "zed", "XYZ-1: part b")
	ticket1 := "XYZ-1"
	approved := `{"author":"zed","author_kind":"human","created_at":"2026-10-01T00:00:00Z","reviews":[{"login":"Blaze","state":"APPROVED","at":"2026-11-02T18:00:00Z"}]}`
	w.s.store.UpsertPR(&db.PullRequest{Repo: "acme/mesh", Number: 40, Title: "XYZ-1: part a", Author: "zed", URL: "https://github.com/acme/mesh/pull/40",
		TicketKey: &ticket1, TriageBucket: "needs_review", CreatedAt: "2026-10-01T00:00:00Z", UpdatedAt: "2026-10-28T00:00:00Z", SyncedAt: "2026-11-03T18:59:00Z", Facts: &approved})
	facts41 := `{"author":"zed","author_kind":"human","created_at":"2026-10-01T00:00:00Z"}`
	w.s.store.UpsertPR(&db.PullRequest{Repo: "acme/echo", Number: 41, Title: "XYZ-1: part b", Author: "zed", URL: "https://github.com/acme/echo/pull/41",
		TicketKey: &ticket1, TriageBucket: "needs_review", CreatedAt: "2026-10-01T00:00:00Z", UpdatedAt: "2026-10-28T00:00:00Z", SyncedAt: "2026-11-03T18:59:00Z", Facts: &facts41})
	w.post(teamPostAt.Add(time.Minute), "acme/mesh", 40)
	w.post(teamPostAt.Add(2*time.Minute), "acme/echo", 41)
	p, es := w.plan()
	got := who(es)
	a, b := got["acme/mesh#30"], got["acme/echo#31"]
	if a.Recipient == "" || a.Recipient != b.Recipient || a.Group == "" || a.Group != b.Group || !strings.HasSuffix(a.Group, "@sigma") {
		t.Fatalf("one message's no-ticket PRs: %q %q / %q %q, want one batch to one person", a.Recipient, a.Group, b.Recipient, b.Group)
	}
	txt := dmText(t, w.s, p, es, a.Recipient)
	if strings.Count(txt, "No ticket (") != 1 || !strings.Contains(txt, "(#team-sigma)") {
		t.Fatalf("DM:\n%s\nwant one tagged \"No ticket\" line", txt)
	}
	if e := got["acme/echo#41"]; e.Recipient != "Blaze" || !strings.HasPrefix(e.Why, "earlier reviewer: approved mesh#40") || e.Earlier != "you reviewed mesh#40 in this batch" {
		t.Fatalf("echo#41 went to %q (%s), want Blaze, who reviewed XYZ-1's mesh#40", e.Recipient, e.Why)
	}
}

// Every member away (all five struck): held, never outside, saying who was away.
func TestTeamRotationAllAwayIsHeldWithWhy(t *testing.T) {
	w := newSigmaWorld(t)
	for _, l := range sigma {
		if err := w.s.store.SetNagOptOut(db.NagOptOut{Login: l, Kind: "away", Until: "9999-12-31T00:00:00Z", At: "2026-11-11T14:28:46Z"}); err != nil {
			t.Fatal(err)
		}
	}
	w.pr("acme/mesh", 5, "zed", "Serve restore streams")
	w.post(teamPostAt, "acme/mesh", 5)
	_, es := w.plan()
	e := who(es)["acme/mesh#5"]
	if e.Recipient != "nobody" || !strings.Contains(e.Why, "never outside sigma") || !strings.Contains(e.Why, "sven away") {
		t.Fatalf("mesh#5 with the team away: %q %q, want held, naming who was away", e.Recipient, e.Why)
	}
}

// A team channel whose reader hasn't read (no token, not_in_channel...) plans none of its PRs: fail closed.
func TestTeamChannelFailsClosedWithoutARead(t *testing.T) {
	w := newSigmaWorld(t)
	w.pr("acme/mesh", 5, "zed", "Serve restore streams")
	w.post(teamPostAt, "acme/mesh", 5)
	w.plan() // a read: mesh#5 is in team_posted
	w.s.startTeamReaders([]nag.TeamChannel{{Team: "sigma", Channel: teamSigma, Tag: "#team-sigma"}}, teamSince, nil, false)
	people, _ := w.s.nagPeople()
	p, prs, err := w.s.planner(tuesday2pm, nag.Live, false, people)
	if err != nil {
		t.Fatal(err)
	}
	if e, ok := who(p.Plan(prs))["acme/mesh#5"]; ok {
		t.Fatalf("mesh#5 planned with no fresh read of #team-sigma: %+v", e)
	}
	keys := []string{}
	for _, pr := range prs {
		keys = append(keys, fmt.Sprintf("%s#%d", pr.Repo, pr.Number))
	}
	sort.Strings(keys)
	if slices.Contains(keys, "acme/mesh#5") {
		t.Fatalf("plan PRs %v", keys)
	}
}

// /nag shows the #team-sigma reader beside #reviews', and a held rotation batch with its reason.
func TestNagPageShowsTeamReaderAndHeldRotation(t *testing.T) {
	w := newSigmaWorld(t)
	for _, l := range sigma {
		w.s.store.SetNagOptOut(db.NagOptOut{Login: l, Kind: "away", Until: "9999-12-31T00:00:00Z", At: "2026-11-11T14:28:46Z"})
	}
	w.pr("acme/mesh", 5, "zed", "Serve restore streams")
	w.post(teamPostAt, "acme/mesh", 5)
	w.plan()
	page := nagPageText(t, w.s, tuesday2pm)
	for _, want := range []string{"#team-sigma reader", "5 PRs in team_posted, team sigma", "never outside sigma"} {
		if !strings.Contains(page, want) {
			t.Fatalf("/nag lacks %q", want)
		}
	}
}

// A rotation batch handed earlier today stays with its holder: its own units count in their rotation work, which can
// take them over the guard within the team, but the guard never takes a batch back from whoever has it (otherwise a
// batch handed out in the afternoon could read "held, everyone over target" by evening).
func TestTeamRotationBatchStaysWithItsHolderAfterTheDM(t *testing.T) {
	w := newSigmaWorld(t)
	w.pr("acme/mesh", 5, "zed", "Serve restore streams")
	w.post(teamPostAt, "acme/mesh", 5)
	if err := w.s.store.UpsertStatsPRs([]db.StatsPR{{Repo: "acme/mesh", Number: 5, Author: "zed", AuthorKind: "human", CreatedAt: "2026-10-01T00:00:00Z",
		ReadyAt: "2026-10-01T00:00:00Z", Lines: 900, SizeLines: 900, Source: "gitea"}}); err != nil {
		t.Fatal(err)
	}
	w.plan()
	r := w.s.teams.readers[teamSigma]
	ny := nyLoc()
	var now time.Time
	r.Now = func() time.Time { return now }
	for m := 13 * 60; m <= 18*60; m += 5 {
		now = time.Date(2026, 11, 3, m/60, m%60, 0, 0, ny)
		w.s.fullSyncOK = now
		w.s.store.SetSyncState("acme/catalog", now.UTC().Format(time.RFC3339))
		if err := r.Run(); err != nil {
			t.Fatal(err)
		}
		w.s.nagTick(now)
	}
	people, _ := w.s.nagPeople()
	p, prs, err := w.s.planner(now, nag.Live, false, people)
	if err != nil {
		t.Fatal(err)
	}
	es := p.Plan(prs)
	rot := p.Rotations["sigma"]
	if rot == nil || rot.Done["sven"] != 3 {
		t.Fatalf("rotation %+v: want sven's done to count the L batch the DM gave them", rot)
	}
	if e := who(es)["acme/mesh#5"]; e.Recipient != "sven" {
		t.Fatalf("mesh#5 at 6 PM: %q (%s), want it still with sven", e.Recipient, e.Why)
	}
}
