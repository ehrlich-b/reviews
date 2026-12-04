package server

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/nag"
	_ "modernc.org/sqlite"
)

// Tests for /me batch actions, asks and away ranges.

// scoutAt is 3:35 PM ET Mon 11/16, the fixture's "now": scout-dev's /me still lists PRs of ABC-6202.
var scoutAt = time.Date(2026, 11, 16, 20, 35, 0, 0, time.UTC)

type fxPR struct {
	repo    string
	number  int
	reviews []nag.Review
	lines   int
}

// scoutServer is a fixture: ABC-6202's seven open PRs by stan-hale, all in scout-dev's 1:55 PM ET digest, and
// scout-dev's reviews between 2:40 and 3:17 PM ET. connect#2117's approval is in stats_reviews only: the court must
// not trail what the service already has.
func scoutServer(t *testing.T) *Server { return scoutServerReviewed(t, true) }

// scoutServerReviewed is scoutServer with or without scout-dev's reviews (without: as at 19:16Z, before any review).
func scoutServerReviewed(t *testing.T, reviewed bool) *Server {
	t.Helper()
	store, err := db.Open(filepath.Join(t.TempDir(), "spike.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	at := func(s string) time.Time { v, _ := time.Parse(time.RFC3339, "2026-11-16T"+s+"Z"); return v }
	prs := []fxPR{
		{"acme/agora", 820, []nag.Review{{Login: "scout-dev", State: "APPROVED", At: at("19:40:50")}}, 900},
		{"acme/agora", 821, []nag.Review{{Login: "scout-dev", State: "COMMENTED", At: at("19:50:47")}}, 1200},
		{"acme/connect", 2116, []nag.Review{{Login: "scout-dev", State: "APPROVED", At: at("20:03:43")}}, 400},
		{"acme/connect", 2117, nil, 800}, // approved 20:06:12Z: in stats_reviews only
		{"acme/catalog", 2326, []nag.Review{{Login: "scout-dev", State: "CHANGES_REQUESTED", At: at("20:10:46")}}, 1000},
		{"acme/catalog", 2327, []nag.Review{{Login: "scout-dev", State: "COMMENTED", At: at("20:14:14")}}, 1500},
		{"acme/catalog", 2328, nil, 1455},
	}
	if !reviewed {
		for i := range prs {
			prs[i].reviews = nil
		}
	}
	created := "2026-10-28T15:00:00Z"
	ticket := "ABC-6202"
	var rows []db.NagPlanRow
	for _, p := range prs {
		f := nag.Facts{Author: "stan-hale", AuthorKind: "human", CreatedAt: parseTime(created), LastCommitAt: at("16:11:07").AddDate(0, 0, -5), Reviews: p.reviews}
		b, _ := json.Marshal(f)
		facts := string(b)
		if err := store.UpsertPR(&db.PullRequest{Repo: p.repo, Number: p.number, Title: "[ABC-6202] part", Author: "stan-hale",
			URL: fmt.Sprintf("https://github.com/%s/pull/%d", p.repo, p.number), TriageBucket: "needs_review", CreatedAt: created,
			UpdatedAt: created, SyncedAt: "2026-11-16T20:31:00Z", Facts: &facts, TicketKey: &ticket, Additions: p.lines}); err != nil {
			t.Fatal(err)
		}
		st := db.StatsPR{Repo: p.repo, Number: p.number, Author: "stan-hale", AuthorKind: "human", CreatedAt: created, ReadyAt: created,
			Lines: p.lines, SizeLines: p.lines, Source: "gitea"}
		for i, r := range p.reviews {
			st.Reviews = append(st.Reviews, db.StatsReview{Key: fmt.Sprintf("r%d%d", p.number, i), Reviewer: r.Login, ReviewerKind: "human",
				State: r.State, SubmittedAt: r.At.UTC().Format(time.RFC3339), Commented: true})
		}
		if p.number == 2117 && reviewed {
			st.Reviews = append(st.Reviews, db.StatsReview{Key: "r9000000001", Reviewer: "scout-dev", ReviewerKind: "human", State: "APPROVED",
				SubmittedAt: "2026-11-16T20:06:12Z", Commented: true})
		}
		if err := store.UpsertStatsPRs([]db.StatsPR{st}); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, db.NagPlanRow{RunID: "r1855", At: "2026-11-16T18:55:19Z", Day: "2026-11-16", Mode: "live", Recipient: "scout-dev",
			Repo: p.repo, Number: p.number, Court: "reviewer", Role: "routed", Reason: "x", WouldSend: true})
	}
	if err := store.InsertNagPlan(rows); err != nil {
		t.Fatal(err)
	}
	// The router's history: scout-dev, nico and jules have each reviewed 3 merged PRs in every repo.
	var hist []db.ReviewHistory
	n := 5000
	for _, repo := range []string{"acme/agora", "acme/catalog", "acme/connect"} {
		for _, who := range []string{"scout-dev", "nico", "jules"} {
			for i := 0; i < 3; i++ {
				n++
				hist = append(hist, db.ReviewHistory{Repo: repo, Number: n, Author: "stan-hale", Reviewer: who, SubmittedAt: "2026-11-02T15:00:00Z",
					ReadyAt: "2026-11-02T14:00:00Z", MergedAt: "2026-11-02T16:00:00Z", Files: `["x/y.go"]`})
			}
		}
	}
	if err := store.UpsertReviewHistory(hist); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkNagSent("2026-11-16", "scout-dev"); err != nil {
		t.Fatal(err)
	}
	for _, l := range []string{"scout-dev", "stan-hale", "nico", "jules"} {
		store.SetSlackMapping(l, "U-"+l, "America/New_York")
	}
	policy := []string{"acme/agora", "acme/catalog", "acme/connect"}
	for _, r := range policy {
		store.SetSyncState(r, "2026-11-16T20:31:00Z")
	}
	st := nag.Settings{Mode: nag.Live, AdminLogin: "elm-b", Allowlist: map[string]bool{"scout-dev": true, "stan-hale": true, "nico": true, "jules": true}, PublicURL: "https://reviews.example.com"}
	s := &Server{store: store, nagSettings: st, nagThresholdDays: 7, policyRepos: policy, adminToken: "secret", publicURL: "https://reviews.example.com"}
	s.mux = http.NewServeMux()
	s.routes()
	s.tmpl = template.Must(template.New("").ParseFS(templatesFS, "templates/me.html"))
	s.clock = func() time.Time { return scoutAt }
	return s
}

var prRowRE = regexp.MustCompile(`<li id="p-[^"]+"><a href="[^"]+">([a-z]+#\d+)</a>`)

// mePRs is the PRs /me lists for login, batch by batch: "ABC-6202: catalog#2328".
func mePRs(t *testing.T, s *Server, login string) (string, string) {
	t.Helper()
	page, sig := signedMe(s, login)
	body := get(s, page, nil).Body.String()
	var out []string
	for _, chunk := range strings.Split(body, `<div class="batch" id="b-`)[1:] {
		label := regexp.MustCompile(`<span class="label">([^<]+)</span>`).FindStringSubmatch(chunk)
		var prs []string
		for _, m := range prRowRE.FindAllStringSubmatch(chunk, -1) {
			prs = append(prs, m[1])
		}
		if label != nil {
			out = append(out, label[1]+": "+strings.Join(prs, " "))
		}
	}
	_ = sig
	return strings.Join(out, " | "), body
}

// On the scoutServer fixture: at 3:35 PM ET scout-dev's /me shows ABC-6202 with catalog#2328 only. His approvals
// (agora#820, connect#2116, and connect#2117, which only stats_reviews had) and his changes requested (catalog#2326)
// take those PRs out; his comment reviews (agora#821, catalog#2327) count as reviews and put them in the author's court.
func TestReviewerSeesOnlyWhatIsStillHis(t *testing.T) {
	s := scoutServer(t)
	got, body := mePRs(t, s, "scout-dev")
	if got != "ABC-6202: catalog#2328" {
		t.Fatalf("scout-dev's /me lists %q\n%s", got, body)
	}
	if !strings.Contains(body, `Reviews assigned to you today: <span class="count">1</span>`) {
		t.Fatalf("today's count:\n%s", body)
	}
}

// On the scoutServer fixture: "I can't review this" on catalog#2328 alone routes it to someone else, and he keeps nothing
// else (everything else of ABC-6202 is reviewed).
func TestReviewerDeclinesCatalog2328(t *testing.T) {
	s := scoutServer(t)
	page, sig := signedMe(s, "scout-dev")
	body := get(s, page, nil).Body.String()
	until, _ := s.nagLinksAt(scoutAt).ValidMe("scout-dev", sig, scoutAt)
	if !strings.Contains(body, `action="/me/decline"`) {
		t.Fatalf("no decline on his page:\n%s", body)
	}
	form := url.Values{"user": {"scout-dev"}, "sig": {sig}, "batch": {"acme/catalog#2328"}, "reason": {"not my area"},
		"bsig": {s.nagLinksAt(scoutAt).BatchSig("decline", "scout-dev", "acme/catalog#2328", until)}}
	if rr := post(s, "/me/decline", form); rr.Code != 200 || !strings.Contains(rr.Body.String(), "Passed on") {
		t.Fatalf("decline: %d\n%s", rr.Code, rr.Body.String())
	}
	o, _ := s.store.ListNagOptOuts(scoutAt.UTC().Format(time.RFC3339))
	if len(o) != 1 || o[0].PR != "acme/catalog#2328" || o[0].Kind != "notme" {
		t.Fatalf("stored %+v", o)
	}
	people, _ := s.nagPeople()
	p, prs, err := s.planner(scoutAt, nag.Live, true, people)
	if err != nil {
		t.Fatal(err)
	}
	es := p.Plan(prs)
	l := p.Lists("scout-dev", es)
	if len(l.Today)+len(l.Previous) != 0 || len(l.Passed) != 1 || l.Passed[0].PRs[0].Key != "acme/catalog#2328" {
		t.Fatalf("scout-dev's lists after the decline: %+v", l)
	}
	to := ""
	for _, e := range es {
		if e.PRKey() == "acme/catalog#2328" && e.Court == "reviewer" {
			to = e.Recipient
		}
	}
	if to != "nico" && to != "jules" {
		t.Fatalf("catalog#2328 went to %q", to)
	}
}

var askFormRE = regexp.MustCompile(`action="/me/ask"><input type="hidden" name="user" value="[^"]+"><input type="hidden" name="sig" value="[^"]+"><input type="hidden" name="batch" value="([^"]+)"><input type="hidden" name="bsig" value="([^"]+)">`)

// Asks on /me: the dropdown lists everyone the nag can DM (allowlisted, mapped, not a bot) but the asker, the PR's
// author and anyone already asked, with "(away until <date>)"; an ask is stored, lists in that person's plan with
// "(asked by scout-dev)", shows on the asker's page with a Cancel, and on /nag.
func TestAskSomeoneToReview(t *testing.T) {
	s := scoutServer(t)
	s.store.SetSlackMapping("dependabot[bot]", "U-bot", "America/New_York") // a bot: never listed
	s.store.SetSlackMapping("outsider", "U-out", "America/New_York")        // not on the live allowlist
	s.store.SetNagOptOut(db.NagOptOut{Login: "jules", Kind: "away", Until: "2026-11-21T05:00:00Z", At: scoutAt.UTC().Format(time.RFC3339)})
	page, sig := signedMe(s, "scout-dev")
	body := get(s, page, nil).Body.String()
	dl := regexp.MustCompile(`<datalist id="ask-group-ABC-6202">(.*?)</datalist>`).FindStringSubmatch(body)
	if dl == nil || !strings.Contains(dl[1], `<option value="nico"></option>`) || !strings.Contains(dl[1], `<option value="jules">jules (away until Fri Nov 20)</option>`) ||
		strings.Contains(dl[1], "scout-dev") || strings.Contains(dl[1], "stan-hale") || strings.Contains(dl[1], "dependabot") || strings.Contains(dl[1], "outsider") {
		t.Fatalf("dropdown: %v\n%s", dl, body)
	}
	if !strings.Contains(body, `<input type="text" id="ask-b-group-ABC-6202" name="who" list="ask-group-ABC-6202"`) || !strings.Contains(body, "addwho") {
		t.Fatalf("ask form:\n%s", body)
	}
	m := askFormRE.FindStringSubmatch(body)
	if m == nil || m[1] != "group:ABC-6202" {
		t.Fatalf("no batch ask form: %v", m)
	}
	// Someone not in the dropdown: refused, nothing stored.
	if rr := post(s, "/me/ask", url.Values{"user": {"scout-dev"}, "sig": {sig}, "batch": {m[1]}, "bsig": {m[2]}, "who": {"outsider"}}); !strings.Contains(rr.Body.String(), "outsider can&#39;t be asked here") {
		t.Fatalf("outsider: %s", rr.Body.String())
	}
	// Two people at once.
	rr := post(s, "/me/ask", url.Values{"user": {"scout-dev"}, "sig": {sig}, "batch": {m[1]}, "bsig": {m[2]}, "who": {"nico", "jules"}})
	if !strings.Contains(rr.Body.String(), "Asked nico, jules to review ABC-6202") {
		t.Fatalf("ask: %d\n%s", rr.Code, rr.Body.String())
	}
	asks, _ := s.store.ListNagAsks()
	if len(asks) != 2 || asks[0].PR != "acme/catalog#2328" {
		t.Fatalf("stored %+v", asks)
	}
	body = rr.Body.String()
	if !strings.Contains(body, `<span class="label">nico</span> · ABC-6202: catalog#2328`) || strings.Count(body, `action="/me/unask"`) != 2 {
		t.Fatalf("asker's page:\n%s", body)
	}
	// Already asked: out of the dropdown.
	if dl := regexp.MustCompile(`<datalist id="ask-group-ABC-6202">(.*?)</datalist>`).FindStringSubmatch(body); dl != nil && strings.Contains(dl[1], "nico") {
		t.Fatalf("nico still offered: %s", dl[1])
	}
	people, _ := s.nagPeople()
	p, prs, _ := s.planner(scoutAt, nag.Live, true, people)
	es := p.Plan(prs)
	var nix, jk *nag.Entry
	for i := range es {
		if es[i].Role == "asked" && es[i].Recipient == "nico" {
			nix = &es[i]
		}
		if es[i].Role == "asked" && es[i].Recipient == "jules" {
			jk = &es[i]
		}
	}
	if nix == nil || nix.PRKey() != "acme/catalog#2328" || jk == nil || jk.Suppressed != "away" {
		t.Fatalf("asked entries: %+v %+v", nix, jk)
	}
	if l := p.Lists("scout-dev", es); len(l.Today) != 1 {
		t.Fatalf("the asker keeps their assignment: %+v", l)
	}
	text := s.nagLinksAt(scoutAt).RenderDM("nico", p.DMView("nico", es, []nag.Entry{*nix}, nil))
	if !strings.Contains(text, "*Reviews assigned to you today: 1*") || !strings.Contains(text, "(asked by scout-dev)") {
		t.Fatalf("nico's DM:\n%s", text)
	}
	d, err := s.nagPage(scoutAt)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Asks) != 2 || d.Asks[0].Asker != "scout-dev" || d.Asks[0].PRs != "catalog#2328" {
		t.Fatalf("/nag asks %+v", d.Asks)
	}
	// The asker cancels nico's.
	until, _ := s.nagLinksAt(scoutAt).ValidMe("scout-dev", sig, scoutAt)
	target := "nico|group:ABC-6202"
	if rr := post(s, "/me/unask", url.Values{"user": {"scout-dev"}, "sig": {sig}, "target": {target},
		"bsig": {s.nagLinksAt(scoutAt).BatchSig("unask", "scout-dev", target, until)}}); !strings.Contains(rr.Body.String(), "Cancelled") {
		t.Fatalf("cancel: %s", rr.Body.String())
	}
	if asks, _ := s.store.ListNagAsks(); len(asks) != 1 || asks[0].Askee != "jules" {
		t.Fatalf("after cancel %+v", asks)
	}
}

// "I'm away" takes a first and a last day. A range starting later changes nothing before its first day,
// several can be set, each has a Cancel, /nag lists them, and from the first day the person is away (the tick moves
// the range into nag_optouts).
func TestAwayInAdvance(t *testing.T) {
	s := meServer(t)
	now := time.Now()
	s.clock = func() time.Time { return now }
	link, _ := url.Parse(s.nagLinks().MeURL("bob"))
	sig := link.Query().Get("sig")
	until, _ := s.nagLinks().ValidMe("bob", sig, now)
	ny := nyLoc()
	day := func(n int) string { return now.In(ny).AddDate(0, 0, n).Format("2006-01-02") }
	bsig := s.nagLinks().BatchSig("away", "bob", "away", until)
	form := func(from, to string) url.Values {
		return url.Values{"user": {"bob"}, "sig": {sig}, "what": {"away"}, "bsig": {bsig}, "from": {from}, "until": {to}}
	}
	for _, c := range [][2]string{{day(91), day(92)}, {day(5), day(4)}, {day(5), day(36)}, {day(-1), day(2)}} {
		if body := post(s, "/me/away", form(c[0], c[1])).Body.String(); !strings.Contains(body, "Pick a") {
			t.Fatalf("%v accepted", c)
		}
	}
	if rr := post(s, "/me/away", form(day(10), day(12))); !strings.Contains(rr.Body.String(), "Away ") {
		t.Fatalf("range: %s", rr.Body.String())
	}
	if rr := post(s, "/me/away", form(day(40), day(70))); !strings.Contains(rr.Body.String(), "Away ") {
		t.Fatalf("second range: %s", rr.Body.String())
	}
	body := get(s, link.RequestURI(), nil).Body.String()
	if strings.Count(body, `action="/me/awaycancel"`) != 2 {
		t.Fatalf("two ranges with Cancel:\n%s", body)
	}
	// Before it starts: not away, nothing in nag_optouts.
	if _, away := bobToldAt(t, s, now); away {
		t.Fatal("away before the range starts")
	}
	if o, _ := s.store.ListNagOptOuts(now.UTC().Format(time.RFC3339)); len(o) != 0 {
		t.Fatalf("a future range in nag_optouts: %+v", o)
	}
	d, _ := s.nagPage(now)
	if len(d.Away) != 2 || d.Away[0].From == "now" {
		t.Fatalf("/nag #away %+v", d.Away)
	}
	// From its first day: away, until the end of its last.
	first, _ := time.ParseInLocation("2006-01-02", day(10), ny)
	last, _ := time.ParseInLocation("2006-01-02", day(12), ny)
	if _, away := bobToldAt(t, s, first.Add(time.Minute)); !away {
		t.Fatal("not away on the first day")
	}
	if _, away := bobToldAt(t, s, first.Add(-time.Minute)); away {
		t.Fatal("away the day before")
	}
	if n, err := s.store.PromoteNagAwayRanges(first.Add(time.Minute).UTC().Format(time.RFC3339)); err != nil || n != 1 {
		t.Fatalf("promote %d %v", n, err)
	}
	o, _ := s.store.ListNagOptOuts(first.Add(time.Minute).UTC().Format(time.RFC3339))
	if len(o) != 1 || o[0].Kind != "away" || o[0].Until != last.AddDate(0, 0, 1).UTC().Format(time.RFC3339) {
		t.Fatalf("promoted %+v", o)
	}
	// Cancel the other.
	rs, _ := s.store.ListNagAwayRanges(now.UTC().Format(time.RFC3339))
	if len(rs) != 1 {
		t.Fatalf("ranges %+v", rs)
	}
	c := url.Values{"user": {"bob"}, "sig": {sig}, "start": {rs[0].Start}, "bsig": {s.nagLinks().BatchSig("awaycancel", "bob", rs[0].Start, until)}}
	if rr := post(s, "/me/awaycancel", c); !strings.Contains(rr.Body.String(), "Cancelled") {
		t.Fatalf("cancel: %s", rr.Body.String())
	}
	if rs, _ := s.store.ListNagAwayRanges(now.UTC().Format(time.RFC3339)); len(rs) != 0 {
		t.Fatalf("after cancel %+v", rs)
	}
}

// oldOptOutsQuery is an older build's ListNagOptOuts, verbatim: the only way that binary reads away.
const oldOptOutsQuery = `SELECT login, pr, kind, until, at, reason FROM nag_optouts WHERE until > ?`

// Rollback safety: an older build must never read a range that hasn't started as "away now". Its planner treats every
// nag_optouts row it reads that isn't notme, silence or ack as away, so the new
// binary writes a future range where that query can't see it. Asks likewise stay out of nag_optouts.
func TestOldBinaryNeverReadsAFutureRangeAsAway(t *testing.T) {
	path := filepath.Join(t.TempDir(), "new.db")
	store, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 17, 15, 0, 0, 0, time.UTC)
	if err := store.AddNagAwayRange(db.NagAwayRange{Login: "bob", Start: "2026-11-24T05:00:00Z", Until: "2026-11-28T05:00:00Z", At: now.Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
	if err := store.AddNagAsk(db.NagAsk{Asker: "carol", Askee: "dana", PR: "acme/catalog#1", At: now.Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
	store.Close()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	oldAway := func(at time.Time) map[string]bool {
		rows, err := raw.Query(oldOptOutsQuery, at.UTC().Format(time.RFC3339))
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		away := map[string]bool{}
		for rows.Next() {
			var login, pr, kind, until, at, reason string
			rows.Scan(&login, &pr, &kind, &until, &at, &reason)
			if kind != "notme" && kind != "silence" && kind != "ack" { // the older planner: everything else is away
				away[login] = true
			}
		}
		return away
	}
	if a := oldAway(now); a["bob"] || a["dana"] || len(a) != 0 {
		t.Fatalf("the older build reads %v as away", a)
	}
	// Once the range starts, the new binary's tick moves it where the older build reads it too.
	store, _ = db.Open(path)
	defer store.Close()
	start := time.Date(2026, 11, 24, 6, 0, 0, 0, time.UTC)
	if _, err := store.PromoteNagAwayRanges(start.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	if a := oldAway(start); !a["bob"] || a["dana"] {
		t.Fatalf("after it started the older build reads %v", a)
	}
}

func pressAs(t *testing.T, s *Server, now time.Time, sig, action, target string, extra url.Values) string {
	t.Helper()
	until, _ := s.nagLinksAt(now).ValidMe("scout-dev", sig, now)
	field := "batch"
	f := url.Values{"user": {"scout-dev"}, "sig": {sig}, field: {target}, "bsig": {s.nagLinksAt(now).BatchSig(action, "scout-dev", target, until)}}
	for k, v := range extra {
		f[k] = v
	}
	rr := post(s, "/me/"+action, f)
	if rr.Code != 200 {
		t.Fatalf("%s %s: %d %s", action, target, rr.Code, rr.Body.String())
	}
	return rr.Body.String()
}

// Per-PR actions on /me: every PR row of a batch has the batch's actions for that PR alone, signed over the PR's key: "I'll
// review this" sticks only that PR, Undo takes it back, "I can't review this" passes only that PR on, and its Undo
// works while no digest has listed it to anyone else since. At 19:16Z (before any review) the
// page names what the press covered.
func TestPerPRActionsOnMe(t *testing.T) {
	s := scoutServerReviewed(t, false)
	now := time.Date(2026, 11, 16, 19, 16, 0, 0, time.UTC)
	s.clock = func() time.Time { return now }
	page, sig := signedMe(s, "scout-dev")
	body := get(s, page, nil).Body.String()
	if strings.Count(body, `<details class="pra">`) != 7 {
		t.Fatalf("per-PR actions on 7 rows:\n%s", body)
	}
	body = pressAs(t, s, now, sig, "ack", "acme/catalog#2328", nil)
	if !strings.Contains(body, "Acked: you&#39;ll review catalog#2328") || strings.Count(body, `<span class="tag mine">you'll review this</span>`) != 1 {
		t.Fatalf("per-PR ack:\n%s", body)
	}
	o, _ := s.store.ListNagOptOuts(now.UTC().Format(time.RFC3339))
	if len(o) != 1 || o[0].PR != "acme/catalog#2328" || o[0].Kind != "ack" {
		t.Fatalf("stored %+v", o)
	}
	pressAs(t, s, now, sig, "unack", "acme/catalog#2328", nil)
	if o, _ := s.store.ListNagOptOuts(now.UTC().Format(time.RFC3339)); len(o) != 0 {
		t.Fatalf("after unack %+v", o)
	}
	// The whole batch: the flash names it.
	if body := pressAs(t, s, now, sig, "ack", "group:ABC-6202", nil); !strings.Contains(body, "Acked: you&#39;ll review ABC-6202") ||
		!strings.Contains(body, "you said you'll review this · Mon Nov 16") {
		t.Fatalf("batch ack:\n%s", body)
	}
	pressAs(t, s, now, sig, "unack", "group:ABC-6202", nil)
	// Decline one PR: passed on alone, the rest stays his.
	body = pressAs(t, s, now, sig, "decline", "acme/agora#821", url.Values{"reason": {"agora isn't mine"}})
	got, _ := mePRs(t, s, "scout-dev")
	if got != "ABC-6202: agora#820 catalog#2326 catalog#2327 catalog#2328 connect#2116 connect#2117 | ABC-6202: agora#821" &&
		got != "ABC-6202: agora#820 connect#2116 connect#2117 catalog#2326 catalog#2327 catalog#2328 | ABC-6202: agora#821" {
		t.Fatalf("after declining agora#821: %q", got)
	}
	// Its Undo works while nobody else was listed it since...
	pressAs(t, s, now, sig, "undo", "acme/agora#821", nil)
	if o, _ := s.store.ListNagOptOuts(now.UTC().Format(time.RFC3339)); len(o) != 0 {
		t.Fatalf("after undo %+v", o)
	}
	// ...and not after a digest gave it to someone else.
	pressAs(t, s, now, sig, "decline", "acme/agora#821", nil)
	later := now.Add(time.Hour)
	s.store.InsertNagPlan([]db.NagPlanRow{{RunID: "r2", At: later.UTC().Format(time.RFC3339), Day: "2026-11-16", Mode: "live", Recipient: "nico",
		Repo: "acme/agora", Number: 821, Court: "reviewer", Role: "routed", Reason: "x", WouldSend: true, Sent: true}})
	now = later.Add(time.Minute)
	if body := pressAs(t, s, now, sig, "undo", "acme/agora#821", nil); !strings.Contains(body, "Can&#39;t undo · re-routed to nico") {
		t.Fatalf("undo after a re-route:\n%s", body)
	}
}
