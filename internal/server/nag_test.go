package server

import (
	"html/template"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/nag"
	reviewsync "github.com/ehrlich-b/reviews/internal/sync"
)

type fakeSlack struct{ sent []string }

func (f *fakeSlack) SendDM(userID, text string) error {
	f.sent = append(f.sent, userID)
	return nil
}

// Tuesday 2026-11-03 14:00 in New York.
var tuesday2pm = time.Date(2026, 11, 3, 19, 0, 0, 0, time.UTC)

// bootedServer is the server as it looks right after a restart: SQLite still holds the PR list and
// sync_state from the previous process (synced a minute before the restart), and the first sync hasn't finished.
func bootedServer(t *testing.T, st nag.Settings) (*Server, *fakeSlack) {
	t.Helper()
	store, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	for i, author := range []string{"alice", "bob"} {
		facts := `{"author":"` + author + `","author_kind":"human","created_at":"2026-10-01T00:00:00Z"}`
		if err := store.UpsertPR(&db.PullRequest{
			Repo: "acme/catalog", Number: 10 + i, Title: "old PR", Author: author, URL: "http://x",
			TriageBucket: "needs_review", CreatedAt: "2026-10-01T00:00:00Z",
			UpdatedAt: "2026-10-28T00:00:00Z", SyncedAt: "2026-11-03T18:59:00Z", Facts: &facts,
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.SetSlackMapping(author, "U-"+author, "America/New_York"); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.SetSyncState("acme/catalog", "2026-11-03T18:59:00Z"); err != nil {
		t.Fatal(err)
	}
	slack := &fakeSlack{}
	s := &Server{store: store, dm: slack, nagSettings: st, nagThresholdDays: 7, policyRepos: []string{"acme/catalog"},
		nagReread: func([]nag.Entry) (map[string]bool, error) { return map[string]bool{}, nil }}
	return s, slack
}

// afternoon runs a tick every 5 minutes from 13:00 to 17:00 New York on Tuesday 11/03, so every send slot passes.
func afternoon(s *Server) { afternoonOn(s, 3) }

// afternoonOn is afternoon on November day, 2026.
func afternoonOn(s *Server, day int) {
	ny, _ := time.LoadLocation("America/New_York")
	for m := 13 * 60; m < 17*60; m += 5 {
		at := time.Date(2026, 11, day, m/60, m%60, 0, 0, ny)
		if !s.fullSyncOK.IsZero() {
			s.fullSyncOK = at // the background sync keeps succeeding
		}
		s.nagTick(at)
	}
}

func liveSettings() nag.Settings {
	return nag.Settings{Mode: nag.Live, AdminLogin: "admin-login", Allowlist: map[string]bool{"alice": true, "bob": true}, PublicURL: "https://reviews.example.com"}
}

// A nag that ran at boot would act on the PR list left in SQLite. With the gate it can't plan or send
// until this process has completed a sync, however fresh the old rows look.
func TestBootRaceCannotSend(t *testing.T) {
	s, slack := bootedServer(t, liveSettings())

	afternoon(s)
	rows, _ := s.store.ListNagPlan("")
	if len(slack.sent) != 0 || len(rows) != 0 {
		t.Fatalf("before the first sync: sent %v, %d plan rows", slack.sent, len(rows))
	}
	if !strings.Contains(s.nagLast.Gate, "no full sync") {
		t.Fatalf("gate reason = %q", s.nagLast.Gate)
	}

	// The first sync completes; the same ticks may now act.
	s.fullSyncOK = tuesday2pm
	s.store.SetSyncState("acme/catalog", "2026-11-03T21:59:00Z") // kept fresh by the background sync
	afternoon(s)
	if len(slack.sent) != 2 {
		t.Fatalf("after the first sync: sent %v, want alice and bob", slack.sent)
	}
}

func TestShadowAndOffNeverSend(t *testing.T) {
	for _, mode := range []nag.Mode{nag.Off, nag.Shadow} {
		st := liveSettings()
		st.Mode = mode
		s, slack := bootedServer(t, st)
		s.fullSyncOK = tuesday2pm
		s.store.SetSyncState("acme/catalog", "2026-11-03T21:59:00Z")
		afternoon(s)
		rows, _ := s.store.ListNagPlan("")
		if len(slack.sent) != 0 {
			t.Fatalf("%s sent %v", mode, slack.sent)
		}
		// Both PRs are open more than 7 days: each author hears it. Nobody is in the pool, so neither is routed, and
		// neither goes to the admin.
		if mode == nag.Shadow && countWould(rows) != 2 {
			t.Fatalf("shadow planned %d lines, want 2", countWould(rows))
		}
		if mode == nag.Off && len(rows) != 0 {
			t.Fatalf("off planned %d rows", len(rows))
		}
	}
}

func TestNagEnabledFalseWins(t *testing.T) {
	st := liveSettings()
	st.Disabled = true
	s, slack := bootedServer(t, st)
	s.fullSyncOK = tuesday2pm
	s.store.SetSyncState("acme/catalog", "2026-11-03T21:59:00Z")
	afternoon(s)
	if len(slack.sent) != 0 {
		t.Fatalf("NAG_ENABLED=false sent %v", slack.sent)
	}
}

func TestAdminOffSwitch(t *testing.T) {
	s, slack := bootedServer(t, liveSettings())
	s.adminToken = "secret"
	s.mux = http.NewServeMux()
	s.routes()
	s.fullSyncOK = tuesday2pm

	req := httptest.NewRequest("POST", "/api/admin/nag", strings.NewReader(`{"off":true}`))
	req.AddCookie(&http.Cookie{Name: "reviews_admin", Value: s.signAdminToken(time.Now().Add(time.Hour))})
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, req)
	if rr.Code != 204 {
		t.Fatalf("off switch status %d", rr.Code)
	}
	s.nagTick(tuesday2pm)
	if rows, _ := s.store.ListNagPlan(""); len(slack.sent) != 0 || len(rows) != 0 {
		t.Fatalf("after off switch: sent %v, %d rows", slack.sent, len(rows))
	}

	// /admin/nag-plan needs the admin cookie and reports the mode.
	rr = httptest.NewRecorder()
	s.ServeHTTP(rr, httptest.NewRequest("GET", "/admin/nag-plan", nil))
	if rr.Code != 401 {
		t.Fatalf("nag-plan without auth: %d", rr.Code)
	}
	req = httptest.NewRequest("GET", "/admin/nag-plan", nil)
	req.AddCookie(&http.Cookie{Name: "reviews_admin", Value: s.signAdminToken(time.Now().Add(time.Hour))})
	rr = httptest.NewRecorder()
	s.ServeHTTP(rr, req)
	if !strings.Contains(rr.Body.String(), "mode: off") {
		t.Fatalf("nag-plan body = %q", rr.Body.String())
	}
}

// The admin's "they'll review this" writes the same ack rows as /me's "I'll review this", and undoes them.
func TestAdminNagAck(t *testing.T) {
	s, _ := bootedServer(t, liveSettings())
	s.adminToken = "secret"
	s.mux = http.NewServeMux()
	s.routes()
	post := func(body string) int {
		req := httptest.NewRequest("POST", "/api/admin/nag/ack", strings.NewReader(body))
		req.AddCookie(&http.Cookie{Name: "reviews_admin", Value: s.signAdminToken(time.Now().Add(time.Hour))})
		rr := httptest.NewRecorder()
		s.ServeHTTP(rr, req)
		return rr.Code
	}
	acks := func() string {
		rows, err := s.store.ListNagOptOuts(time.Now().UTC().Format(time.RFC3339))
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, o := range rows {
			if o.Kind == "ack" {
				out = append(out, o.Login+" "+o.PR)
			}
		}
		return strings.Join(out, ",")
	}
	if c := post(`{"login":"carol","prs":["acme/catalog#1","acme/web#2"],"ack":true}`); c != 204 {
		t.Fatalf("ack status %d", c)
	}
	if got := acks(); got != "carol acme/catalog#1,carol acme/web#2" {
		t.Fatalf("after ack: %q", got)
	}
	if c := post(`{"login":"carol","prs":["catalog#3"],"ack":true}`); c != 400 {
		t.Fatalf("a PR without its owner: status %d", c)
	}
	if c := post(`{"login":"carol","prs":["acme/web#2"],"ack":false}`); c != 204 {
		t.Fatalf("undo status %d", c)
	}
	if got := acks(); got != "carol acme/catalog#1" {
		t.Fatalf("after undo: %q", got)
	}
}

// A sync that couldn't fetch every open PR of a policy repo doesn't open the gate.
func TestTruncatedPolicyRepoIsNotAFullSync(t *testing.T) {
	s := &Server{policyRepos: []string{"acme/catalog"}}
	if !s.truncatesPolicy([]string{"acme/catalog"}) || s.truncatesPolicy([]string{"acme/other"}) {
		t.Fatal("truncation check wrong")
	}
}

// requestBob makes alice's PR #10 wait on a requested review from bob.
func requestBob(t *testing.T, s *Server) {
	t.Helper()
	facts := `{"author":"alice","author_kind":"human","created_at":"2026-10-01T00:00:00Z","requested":["bob"]}`
	if err := s.store.UpsertPR(&db.PullRequest{
		Repo: "acme/catalog", Number: 10, Title: "old PR", Author: "alice", URL: "http://x",
		TriageBucket: "needs_review", CreatedAt: "2026-10-01T00:00:00Z",
		UpdatedAt: "2026-10-28T00:00:00Z", SyncedAt: "2026-11-03T18:59:00Z", Facts: &facts,
	}); err != nil {
		t.Fatal(err)
	}
}

// Days in shadow plan digests that nobody receives. They aren't missed digests: when the nag goes live, the
// requested reviewer is told, not skipped for a backup or escalated as if they had ignored two DMs.
func TestShadowListingsAreNotMisses(t *testing.T) {
	st := liveSettings()
	st.Mode = nag.Shadow
	s, slack := bootedServer(t, st)
	requestBob(t, s)
	s.fullSyncOK = tuesday2pm
	s.store.SetSyncState("acme/catalog", "2026-11-05T21:59:00Z")
	afternoonOn(s, 3)
	afternoonOn(s, 4)
	if len(slack.sent) != 0 {
		t.Fatalf("shadow sent %v", slack.sent)
	}

	s.nagSettings = liveSettings()
	afternoonOn(s, 5)
	if !contains(slack.sent, "U-bob") {
		t.Fatalf("live after shadow: sent %v, want bob told about #10", slack.sent)
	}
	rows, _ := s.store.ListNagPlan("")
	for _, r := range rows {
		if r.Day == "2026-11-05" && r.WouldSend && (strings.Contains(r.Reason, "missed it") || r.Role == "backup") {
			t.Fatalf("live after shadow planned %s/%s for %s: %s", r.Court, r.Role, r.Recipient, r.Reason)
		}
	}
}

// In live, a first choice who isn't on the allowlist is never DMed, so their planned digests aren't misses either.
func TestUnsentListingsAreNotMissesInLive(t *testing.T) {
	st := liveSettings()
	st.Allowlist = map[string]bool{"alice": true}
	s, _ := bootedServer(t, st)
	requestBob(t, s)
	s.fullSyncOK = tuesday2pm
	s.store.SetSyncState("acme/catalog", "2026-11-05T21:59:00Z")
	for day := 3; day <= 5; day++ {
		afternoonOn(s, day)
	}
	rows, _ := s.store.ListNagPlan("")
	for _, r := range rows {
		if r.WouldSend && strings.Contains(r.Reason, "missed it") {
			t.Fatalf("escalated on %s although bob was never DMed: %s", r.Day, r.Reason)
		}
	}
}

func contains(ls []string, s string) bool {
	for _, l := range ls {
		if l == s {
			return true
		}
	}
	return false
}

func countWould(rows []db.NagPlanRow) int {
	n := 0
	for _, r := range rows {
		if r.WouldSend {
			n++
		}
	}
	return n
}

// Just before sending, PRs that closed or changed court since the sync are dropped.
func TestRereadDropsClosedAndMovedPRs(t *testing.T) {
	s, _ := bootedServer(t, liveSettings())
	fetch := func(keys []string) (map[string]reviewsync.Fresh, error) {
		base := nag.Facts{Author: "alice", AuthorKind: "human", CreatedAt: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)}
		reviewed := base
		reviewed.Reviews = []nag.Review{{Login: "carol", State: "APPROVED", At: tuesday2pm}}
		return map[string]reviewsync.Fresh{
			"acme/catalog#10": {Open: true, Title: "old PR", Facts: reviewed}, // approved since: author's court now
			"acme/catalog#11": {Open: false, Title: "old PR", Facts: base},    // merged
			"acme/catalog#12": {Open: true, Title: "old PR", Facts: base},     // unchanged (not in DB: compared to zero)
		}, nil
	}
	changed, err := s.rereadFrom(fetch)([]nag.Entry{
		{Repo: "acme/catalog", Number: 10}, {Repo: "acme/catalog", Number: 11},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !changed["acme/catalog#10"] || !changed["acme/catalog#11"] {
		t.Fatalf("changed = %v", changed)
	}

	unchanged, _ := s.rereadFrom(func(keys []string) (map[string]reviewsync.Fresh, error) {
		return map[string]reviewsync.Fresh{"acme/catalog#10": {Open: true, Title: "old PR",
			Facts: nag.Facts{Author: "alice", AuthorKind: "human", CreatedAt: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)}}}, nil
	})([]nag.Entry{{Repo: "acme/catalog", Number: 10}})
	if unchanged["acme/catalog#10"] {
		t.Fatal("an unchanged PR was dropped")
	}
}

func TestNotMeLink(t *testing.T) {
	s, _ := bootedServer(t, liveSettings())
	s.adminToken = "secret"
	s.mux = http.NewServeMux()
	s.routes()
	until := time.Now().AddDate(0, 0, 3).UTC().Format("2006-01-02")
	sig := s.nagLinks().Sign("notme", "bob", "acme/catalog#10", until)
	q := "/nag/notme?login=bob&pr=acme%2Fcatalog%2310&until=" + until + "&sig=" + sig

	// GET only asks; a link preview can't opt anyone out.
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, httptest.NewRequest("GET", q, nil))
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), "<form method=\"post\">") {
		t.Fatalf("GET = %d %q", rr.Code, rr.Body.String())
	}
	if o, _ := s.store.ListNagOptOuts("2026-01-01T00:00:00Z"); len(o) != 0 {
		t.Fatalf("GET recorded %v", o)
	}
	rr = httptest.NewRecorder()
	s.ServeHTTP(rr, httptest.NewRequest("POST", q, nil))
	if o, _ := s.store.ListNagOptOuts("2026-01-01T00:00:00Z"); rr.Code != 200 || len(o) != 1 || o[0].Kind != "notme" {
		t.Fatalf("POST = %d, opt-outs %v", rr.Code, o)
	}
	rr = httptest.NewRecorder()
	s.ServeHTTP(rr, httptest.NewRequest("POST", "/nag/mute?login=bob&for=always&until="+until+"&sig="+sig, nil))
	if rr.Code != 403 {
		t.Fatalf("mute with a not-me signature = %d, want 403", rr.Code)
	}
}

// Links in a DM expire: a forwarded or leaked one can't mute someone or re-route their PR months later.
func TestNagLinksExpire(t *testing.T) {
	s, _ := bootedServer(t, liveSettings())
	s.adminToken = "secret"
	s.mux = http.NewServeMux()
	s.routes()
	old := time.Now().AddDate(0, 0, -1).UTC().Format("2006-01-02")
	for _, q := range []string{
		"/nag/mute?login=bob&for=always&until=" + old + "&sig=" + s.nagLinks().Sign("mute", "bob", "always", old),
		"/nag/mute?login=bob&for=always&sig=" + s.nagLinks().Sign("mute", "bob", "always"),
	} {
		for _, method := range []string{"GET", "POST"} {
			rr := httptest.NewRecorder()
			s.ServeHTTP(rr, httptest.NewRequest(method, q, nil))
			if rr.Code != 403 {
				t.Fatalf("%s %s = %d, want 403", method, q, rr.Code)
			}
		}
	}
	if o, _ := s.store.ListNagOptOuts("2026-01-01T00:00:00Z"); len(o) != 0 {
		t.Fatalf("expired link recorded %v", o)
	}
	// A rendered DM has no mute links, only its page link, which expires 30 days out.
	msg := nag.Links{BaseURL: "https://x", Secret: "secret", Now: tuesday2pm}.Render("bob", nil, 0)
	if strings.Contains(msg, "/nag/mute") || !strings.Contains(msg, "Manage your reviews: <https://x/me?user=bob&sig=2026-12-03.") {
		t.Fatalf("DM links wrong: %s", msg)
	}
}

// A later failed or partial sync shuts the gate again, and a full sync that's gone stale does too.
func TestGateClosesAfterBadSync(t *testing.T) {
	s, slack := bootedServer(t, liveSettings())
	s.store.SetSyncState("acme/catalog", "2026-11-03T21:59:00Z")
	s.fullSyncOK = time.Time{} // what runSync leaves after a failed or truncated sync
	afternoon(s)
	if rows, _ := s.store.ListNagPlan(""); len(slack.sent) != 0 || len(rows) != 0 {
		t.Fatalf("after a bad sync: sent %v, %d rows", slack.sent, len(rows))
	}
	g := nag.CheckGate(nag.GateInput{Now: tuesday2pm, FullSyncOK: tuesday2pm.Add(-31 * time.Minute),
		PolicyRepos: []string{"r"}, RepoSynced: map[string]time.Time{"r": tuesday2pm}})
	if g.Open {
		t.Fatal("gate open on a 31-minute-old full sync")
	}
}

// /nag plans on request but never builds a Tick: even with the nag live, the gate open and everyone mapped, a
// page view sends nothing and writes no nag_plan row.
func TestNagPageCannotSend(t *testing.T) {
	s, slack := bootedServer(t, liveSettings())
	s.fullSyncOK = time.Now()
	s.store.SetSyncState("acme/catalog", time.Now().UTC().Format(time.RFC3339))
	s.tmpl = template.Must(template.New("").Funcs(template.FuncMap{"join": strings.Join}).ParseFS(templatesFS, "templates/nag.html"))
	for i := 0; i < 2; i++ {
		rr := httptest.NewRecorder()
		s.handleNagPage(rr, httptest.NewRequest("GET", "/nag", nil))
		if rr.Code != 200 || !strings.Contains(rr.Body.String(), "alice") {
			t.Fatalf("GET /nag = %d\n%s", rr.Code, rr.Body.String())
		}
	}
	if len(slack.sent) != 0 {
		t.Fatalf("the page sent %v", slack.sent)
	}
	if rows, _ := s.store.ListNagPlan(""); len(rows) != 0 {
		t.Fatalf("the page wrote %d nag_plan rows", len(rows))
	}
}

func nagPageAt(t *testing.T, s *Server, now time.Time) (*nagPageData, string) {
	t.Helper()
	s.tmpl = template.Must(template.New("").Funcs(template.FuncMap{"join": strings.Join}).ParseFS(templatesFS, "templates/nag.html"))
	d, err := s.nagPage(now)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	if err := s.tmpl.ExecuteTemplate(&b, "nag", d); err != nil {
		t.Fatal(err)
	}
	return d, b.String()
}

// Every nag on the page says when it fires: the recipient's slot (zoe 14:19 New York), or the time
// the tick recorded when it really decided to send today. The DM shows with no signed link, its title escaped.
func TestNagPageSaysWhen(t *testing.T) {
	s, _ := bootedServer(t, liveSettings())
	facts := `{"author":"zoe","author_kind":"human","created_at":"2026-10-01T00:00:00Z"}`
	if err := s.store.UpsertPR(&db.PullRequest{Repo: "acme/catalog", Number: 10, Title: `<b>bold</b> & "q"`, Author: "zoe",
		URL: "http://x", TriageBucket: "needs_review", CreatedAt: "2026-10-01T00:00:00Z", UpdatedAt: "2026-10-28T00:00:00Z",
		SyncedAt: "2026-11-03T18:59:00Z", Facts: &facts}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.InsertNagPlan([]db.NagPlanRow{{RunID: "r", At: "2026-11-03T18:47:00Z", Day: "2026-11-03", Mode: "shadow",
		Recipient: "bob", Repo: "acme/catalog", Number: 11, Court: "author", Role: "open-too-long", WouldSend: true}}); err != nil {
		t.Fatal(err)
	}
	d, html := nagPageAt(t, s, tuesday2pm)
	if len(d.Nags) != 2 || d.Nags[0].Login != "bob" || d.Nags[0].When != "would have nagged Tue 1:47 PM ET" ||
		d.Nags[1].Login != "zoe" || d.Nags[1].When != "would nag Tue 2:19 PM ET" {
		t.Fatalf("nags = %+v", d.Nags)
	}
	for _, pp := range d.People {
		for _, l := range pp.Lines {
			if l.When == "" {
				t.Fatalf("%s's line %s has no time", pp.Login, l.PR)
			}
		}
	}
	for _, bad := range []string{"sig=", "/nag/notme", "/nag/mute", "<b>bold</b>"} {
		if strings.Contains(html, bad) {
			t.Fatalf("/nag contains %q", bad)
		}
	}
	if !strings.Contains(html, "&lt;b&gt;bold&lt;/b&gt; &amp; &#34;q&#34;") {
		t.Fatal("title not escaped once")
	}
}

// A struck author gets no nag and no time, and is listed once as struck.
func TestNagPageStruck(t *testing.T) {
	s, _ := bootedServer(t, liveSettings())
	if err := s.store.SetNagOptOut(db.NagOptOut{Login: "alice", Kind: "away", Until: "9999-01-01T00:00:00Z", At: "2026-11-01T00:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	d, html := nagPageAt(t, s, tuesday2pm)
	for _, n := range d.Nags {
		if n.Login == "alice" {
			t.Fatalf("nags = %+v", d.Nags)
		}
	}
	for _, pp := range d.People {
		if pp.Login == "alice" {
			t.Fatal("struck alice has a row")
		}
	}
	if strings.Count(html, "alice: struck") != 1 || strings.Contains(html, "alice: away") {
		t.Fatalf("excluded %+v", d.Excluded)
	}
}

// A line that comes due after someone's slot isn't in that day's DM.
func TestFirstDMKeepsTheEarliestDay(t *testing.T) {
	ny := time.FixedZone("ET", -5*3600)
	fri := time.Date(2026, 11, 6, 13, 25, 0, 0, ny)
	mon := time.Date(2026, 11, 9, 13, 25, 0, 0, ny)
	es := []nag.Entry{{Number: 1}, {Number: 2}, {Number: 3}}
	when := map[int]time.Time{1: fri, 2: mon, 3: fri}
	got := firstDM(es, func(e nag.Entry) time.Time { return when[e.Number] }, ny)
	if len(got) != 2 || got[0].Number != 1 || got[1].Number != 3 {
		t.Fatalf("got %+v: want PRs 1 and 3, not Monday's PR 2", got)
	}
}

type textSlack struct{ to, text []string }

func (f *textSlack) SendDM(userID, text string) error {
	f.to, f.text = append(f.to, userID), append(f.text, text)
	return nil
}

// A redirected DM is read by the redirect recipient, not the person it names, so it carries no signed "not me" or
// mute link; the same DM in live does.
func TestRedirectDMsCarryNoOptOutLinks(t *testing.T) {
	for _, mode := range []nag.Mode{nag.Live, nag.Redirect} {
		st := liveSettings()
		st.Mode, st.RedirectSlackID = mode, "U-dry"
		s, _ := bootedServer(t, st)
		ts := &textSlack{}
		s.dm, s.adminToken, s.publicURL = ts, "secret", "https://reviews.example.com"
		s.fullSyncOK = tuesday2pm
		s.store.SetSyncState("acme/catalog", "2026-11-03T21:59:00Z")
		afternoon(s)
		if len(ts.text) == 0 {
			t.Fatalf("%s: nothing sent", mode)
		}
		for i, text := range ts.text {
			signed := strings.Contains(text, "sig=") || strings.Contains(text, "/nag/notme") || strings.Contains(text, "/nag/mute")
			if mode == nag.Redirect && (signed || ts.to[i] != "U-dry") {
				t.Fatalf("redirect DM to %s has links=%v: %q", ts.to[i], signed, text)
			}
			if mode == nag.Live && !signed {
				t.Fatalf("live DM has no opt-out link, so this test proves nothing: %q", text)
			}
		}
	}
}
