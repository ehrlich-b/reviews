package server

import (
	"html/template"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/nag"
)

// meServer is bootedServer with bob asked to review acme/catalog#10, its routes and the /me template, and a live
// digest that assigned bob #10 yesterday.
func meServer(t *testing.T) *Server {
	t.Helper()
	s, _ := bootedServer(t, liveSettings())
	requestBob(t, s)
	s.adminToken, s.publicURL = "secret", "https://reviews.example.com"
	s.mux = http.NewServeMux()
	s.routes()
	s.tmpl = template.Must(template.New("").ParseFS(templatesFS, "templates/me.html"))
	y := time.Now().In(nyLoc()).AddDate(0, 0, -1)
	sentRow(t, s, "bob", y)
	return s
}

// sentRow records a live digest that carried acme/catalog#10 to login at at.
func sentRow(t *testing.T, s *Server, login string, at time.Time) {
	t.Helper()
	day := at.In(nyLoc()).Format("2006-01-02")
	if err := s.store.InsertNagPlan([]db.NagPlanRow{{RunID: "r-" + login, At: at.UTC().Format(time.RFC3339), Day: day, Mode: "live",
		Recipient: login, Repo: "acme/catalog", Number: 10, Court: "reviewer", Role: "requested", Reason: "x", WouldSend: true}}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.MarkNagSent(day, login); err != nil {
		t.Fatal(err)
	}
}

func get(s *Server, path string, cookie *http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", path, nil)
	if cookie != nil {
		r.AddCookie(cookie)
	}
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, r)
	return rr
}

func post(s *Server, path string, form url.Values) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, r)
	return rr
}

var bsigRE = regexp.MustCompile(`name="batch" value="([^"]+)"><input type="hidden" name="bsig" value="([^"]+)"`)

// /me shows a person's batches in the DM's lists. With the DM's signed link it has an "I can't review this" button
// per batch; without one, or with someone else's, it is read-only.
func TestMePageSignedAndReadOnly(t *testing.T) {
	s := meServer(t)
	rr := get(s, "/me?user=bob", nil)
	body := rr.Body.String()
	if rr.Code != 200 || !strings.Contains(body, `Reviews assigned to you from previous days: <span class="count">1</span>`) ||
		!strings.Contains(body, `<a href="http://x">catalog#10</a>`) || !strings.Contains(body, "Read-only") || strings.Contains(body, `action="/me/decline"`) {
		t.Fatalf("unsigned page %d:\n%s", rr.Code, body)
	}
	link := s.nagLinks().MeURL("bob")
	u, _ := url.Parse(link)
	body = get(s, u.RequestURI(), nil).Body.String()
	if !strings.Contains(body, `action="/me/decline"`) || strings.Contains(body, "Read-only") || !bsigRE.MatchString(body) {
		t.Fatalf("signed page:\n%s", body)
	}
	// alice's link on bob's page: read-only.
	alice, _ := url.Parse(s.nagLinks().MeURL("alice"))
	body = get(s, "/me?user=bob&sig="+url.QueryEscape(alice.Query().Get("sig")), nil).Body.String()
	if strings.Contains(body, `action="/me/decline"`) || !strings.Contains(body, "Link expired or invalid") {
		t.Fatalf("bob's page with alice's signature:\n%s", body)
	}
	// alice's own page: nothing assigned to her, her PR open too long, her stats.
	body = get(s, alice.RequestURI(), nil).Body.String()
	if !strings.Contains(body, `Reviews assigned to you today: <span class="count">0</span>`) ||
		!strings.Contains(body, "Your PRs open more than 7 days") || !strings.Contains(body, "catalog#10</a>") {
		t.Fatalf("alice's page:\n%s", body)
	}
}

// The admin can get anyone's signed link, and with an admin session an unsigned /me is a read-only view.
func TestAdminMeLink(t *testing.T) {
	s := meServer(t)
	if rr := get(s, "/admin/me-link?user=bob", nil); rr.Code != 401 {
		t.Fatalf("without a session: %d", rr.Code)
	}
	admin := &http.Cookie{Name: "reviews_admin", Value: s.signAdminToken(time.Now().Add(time.Hour))}
	rr := get(s, "/admin/me-link?user=bob", admin)
	u, err := url.Parse(strings.TrimSpace(rr.Body.String()))
	if rr.Code != 200 || err != nil || u.Path != "/me" || u.Query().Get("user") != "bob" {
		t.Fatalf("me-link %d %q", rr.Code, rr.Body.String())
	}
	if _, ok := s.nagLinks().ValidMe("bob", u.Query().Get("sig"), time.Now().Add(29*24*time.Hour)); !ok {
		t.Fatal("the admin's link isn't a 30-day link for bob")
	}
	body := get(s, "/me?user=bob", admin).Body.String()
	if !strings.Contains(body, "catalog#10</a>") || strings.Contains(body, `action="/me/decline"`) {
		t.Fatalf("admin's unsigned view:\n%s", body)
	}
}

// "I can't review this" is a POST signed for that user and that batch. It writes "not me" for every PR in the batch
// for 30 days; the batch leaves the lists for "passed on", with an Undo that works until a digest re-routes it.
func TestMeDeclineAndUndo(t *testing.T) {
	s := meServer(t)
	link, _ := url.Parse(s.nagLinks().MeURL("bob"))
	sig := link.Query().Get("sig")
	m := bsigRE.FindStringSubmatch(get(s, link.RequestURI(), nil).Body.String())
	if m == nil || m[1] != "acme/catalog#10" {
		t.Fatalf("no button for acme/catalog#10: %v", m)
	}
	until, _ := s.nagLinks().ValidMe("bob", sig, time.Now())
	aliceSig := s.nagLinks().MeURL("alice")
	aliceSig = aliceSig[strings.Index(aliceSig, "sig=")+4:]
	aliceSig, _ = url.QueryUnescape(aliceSig)
	for name, f := range map[string]url.Values{
		"no signature":           {"user": {"bob"}, "batch": {m[1]}, "bsig": {m[2]}},
		"alice's page signature": {"user": {"bob"}, "sig": {aliceSig}, "batch": {m[1]}, "bsig": {m[2]}},
		"as alice":               {"user": {"alice"}, "sig": {aliceSig}, "batch": {m[1]}, "bsig": {m[2]}},
		"another batch":          {"user": {"bob"}, "sig": {sig}, "batch": {"acme/catalog#11"}, "bsig": {m[2]}},
		"the undo signature":     {"user": {"bob"}, "sig": {sig}, "batch": {m[1]}, "bsig": {s.nagLinks().BatchSig("undo", "bob", m[1], until)}},
	} {
		if rr := post(s, "/me/decline", f); rr.Code != 403 {
			t.Fatalf("%s: %d", name, rr.Code)
		}
	}
	if o, _ := s.store.ListNagOptOuts(time.Now().UTC().Format(time.RFC3339)); len(o) != 0 {
		t.Fatalf("a refused POST recorded %v", o)
	}
	get(s, "/me/decline?user=bob&sig="+url.QueryEscape(sig)+"&batch="+url.QueryEscape(m[1])+"&bsig="+m[2], nil)
	if o, _ := s.store.ListNagOptOuts(time.Now().UTC().Format(time.RFC3339)); len(o) != 0 {
		t.Fatalf("a GET recorded %v", o)
	}

	form := url.Values{"user": {"bob"}, "sig": {sig}, "batch": {m[1]}, "bsig": {m[2]}}
	rr := post(s, "/me/decline", form)
	body := rr.Body.String()
	o, _ := s.store.ListNagOptOuts(time.Now().UTC().Format(time.RFC3339))
	if rr.Code != 200 || !strings.Contains(body, `<div class="flash">Passed on</div>`) || len(o) != 1 ||
		o[0].Kind != "notme" || o[0].PR != "acme/catalog#10" || o[0].Login != "bob" || o[0].Until[:10] != time.Now().Add(nag.MeLife).UTC().Format("2006-01-02") {
		t.Fatalf("decline %d %+v:\n%s", rr.Code, o, body)
	}
	if !strings.Contains(body, `from previous days: <span class="count">0<`) || !strings.Contains(body, "Passed on <span") {
		t.Fatalf("after declining:\n%s", body)
	}
	um := regexp.MustCompile(`action="/me/undo">.*?name="bsig" value="([^"]+)"`).FindStringSubmatch(body)
	if um == nil {
		t.Fatalf("no Undo:\n%s", body)
	}
	undo := url.Values{"user": {"bob"}, "sig": {sig}, "batch": {m[1]}, "bsig": {um[1]}}
	if rr := post(s, "/me/undo", undo); rr.Code != 200 || !strings.Contains(rr.Body.String(), "Undone") {
		t.Fatalf("undo %d:\n%s", rr.Code, rr.Body.String())
	}
	if o, _ := s.store.ListNagOptOuts(time.Now().UTC().Format(time.RFC3339)); len(o) != 0 {
		t.Fatalf("undo left %v", o)
	}

	// Declined again, then a digest gives it to carol: Undo is refused, and says why.
	if rr := post(s, "/me/decline", form); rr.Code != 200 {
		t.Fatalf("decline again %d", rr.Code)
	}
	sentRow(t, s, "carol", time.Now().Add(time.Second))
	body = get(s, link.RequestURI(), nil).Body.String()
	if strings.Contains(body, `action="/me/undo"`) || !strings.Contains(body, "Passed on · re-routed to carol, ") {
		t.Fatalf("page after re-routing:\n%s", body)
	}
	rr = post(s, "/me/undo", undo)
	if !strings.Contains(rr.Body.String(), "re-routed to carol") {
		t.Fatalf("undo after re-routing %d:\n%s", rr.Code, rr.Body.String())
	}
	if o, _ := s.store.ListNagOptOuts(time.Now().UTC().Format(time.RFC3339)); len(o) != 1 {
		t.Fatalf("undo after re-routing removed the decline: %v", o)
	}
	// The decline is not a miss: /metrics counts it as declined.
	var b strings.Builder
	if err := s.writeMissMetrics(&b, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), `reviews_nag_declined_total{login="bob"} 1`) || strings.Contains(b.String(), `reviews_nag_missed_total{login="bob"}`) {
		t.Fatalf("metrics:\n%s", b.String())
	}
}

// The live DM is the two lists and ends with the signed link to the person's page.
func TestLiveDMEndsWithMeLink(t *testing.T) {
	s, _ := bootedServer(t, liveSettings())
	requestBob(t, s)
	ts := &textSlack{}
	s.dm, s.adminToken, s.publicURL = ts, "secret", "https://reviews.example.com"
	s.fullSyncOK = tuesday2pm
	s.store.SetSyncState("acme/catalog", "2026-11-03T21:59:00Z")
	afternoon(s)
	var bob string
	for i, to := range ts.to {
		if to == "U-bob" {
			bob = ts.text[i]
		}
	}
	if !strings.Contains(bob, "*Reviews assigned to you today: 1*\n• <http://x|catalog#10> (S) old PR (open ") || strings.Contains(bob, "unit") ||
		strings.Contains(bob, "waiting") ||
		!regexp.MustCompile(`\nManage your reviews: <https://reviews\.example\.com/me\?user=bob&sig=2026-12-03\.[A-Za-z0-9_-]{22}>$`).MatchString(bob) ||
		strings.Contains(bob, "Reviews waiting on you") || strings.Contains(bob, "/nag/notme") {
		t.Fatalf("bob's DM:\n%s", bob)
	}
}

// A decline before the next digest counts as declined on /nag and in reviews_nag_declined_total, never as a miss.
func TestDeclineCountsAsDeclined(t *testing.T) {
	s, _ := bootedServer(t, liveSettings())
	requestBob(t, s)
	y := time.Now().Add(-26 * time.Hour)
	sentRow(t, s, "bob", y)
	sentRow(t, s, "carol", y) // carol, for contrast, just lets it pass
	if err := s.store.SetNagOptOut(db.NagOptOut{Login: "bob", PR: "acme/catalog#10", Kind: "notme", Until: forever,
		At: y.Add(time.Hour).UTC().Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	if err := s.writeMissMetrics(&b, time.Now()); err != nil {
		t.Fatal(err)
	}
	m := b.String()
	if !strings.Contains(m, "# TYPE reviews_nag_declined_total counter") || !strings.Contains(m, `reviews_nag_declined_total{login="bob"} 1`) ||
		strings.Contains(m, `reviews_nag_missed_total{login="bob"}`) || !strings.Contains(m, `reviews_nag_missed_total{login="carol"} 1`) {
		t.Fatalf("metrics:\n%s", m)
	}
	_, html := nagPageAt(t, s, time.Now())
	if !strings.Contains(html, `<th class="n">declined</th>`) || !strings.Contains(html, "a decline is not a miss") {
		t.Fatal("/nag's Misses table has no declined column")
	}
}

// "I can't review this" declines the whole batch: every PR of the ticket group, also those not listed to them.
func TestMeDeclineCoversTheWholeBatch(t *testing.T) {
	s := meServer(t)
	tk := "ABC-9"
	for _, n := range []int{10, 12} {
		facts := `{"author":"alice","author_kind":"human","created_at":"2026-10-01T00:00:00Z"}`
		if n == 10 {
			facts = `{"author":"alice","author_kind":"human","created_at":"2026-10-01T00:00:00Z","requested":["bob"]}`
		}
		if err := s.store.UpsertPR(&db.PullRequest{Repo: "acme/catalog", Number: n, Title: "[ABC-9] part", Author: "alice", URL: "http://x",
			TriageBucket: "needs_review", CreatedAt: "2026-10-01T00:00:00Z", UpdatedAt: "2026-10-28T00:00:00Z",
			SyncedAt: "2026-11-03T18:59:00Z", Facts: &facts, TicketKey: &tk}); err != nil {
			t.Fatal(err)
		}
	}
	link, _ := url.Parse(s.nagLinks().MeURL("bob"))
	body := get(s, link.RequestURI(), nil).Body.String()
	m := bsigRE.FindStringSubmatch(body)
	if m == nil || m[1] != "group:ABC-9" || strings.Contains(body, "catalog#12</a>") {
		t.Fatalf("bob's page lists the batch's PRs he was told about, catalog#10 only: %v\n%s", m, body)
	}
	rr := post(s, "/me/decline", url.Values{"user": {"bob"}, "sig": {link.Query().Get("sig")}, "batch": {m[1]}, "bsig": {m[2]}})
	o, _ := s.store.ListNagOptOuts(time.Now().UTC().Format(time.RFC3339))
	got := map[string]bool{}
	for _, x := range o {
		got[x.PR] = x.Kind == "notme" && x.Login == "bob"
	}
	if rr.Code != 200 || len(o) != 2 || !got["acme/catalog#10"] || !got["acme/catalog#12"] {
		t.Fatalf("decline %d wrote %+v", rr.Code, o)
	}
}

// Undo isn't refused by someone who already had the batch before the decline (a co-reviewer), and the decline time is
// the latest "not me", not an older per-PR one. A repeat "not me" keeps its first time, so a declined routing stays
// declined.
func TestMeUndoOnlyCountsNewRecipients(t *testing.T) {
	s := meServer(t)
	sentRow(t, s, "carol", time.Now().Add(-25*time.Hour)) // carol was listed #10 before bob declined
	link, _ := url.Parse(s.nagLinks().MeURL("bob"))
	sig := link.Query().Get("sig")
	m := bsigRE.FindStringSubmatch(get(s, link.RequestURI(), nil).Body.String())
	if rr := post(s, "/me/decline", url.Values{"user": {"bob"}, "sig": {sig}, "batch": {m[1]}, "bsig": {m[2]}}); rr.Code != 200 {
		t.Fatalf("decline %d", rr.Code)
	}
	sentRow(t, s, "carol", time.Now().Add(time.Second)) // and again after: not a re-route
	body := get(s, link.RequestURI(), nil).Body.String()
	if !strings.Contains(body, `action="/me/undo"`) || strings.Contains(body, "re-routed") {
		t.Fatalf("carol already had it, so Undo still works:\n%s", body)
	}
	first, _ := s.store.ListNagOptOuts(time.Now().UTC().Format(time.RFC3339))
	later := time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339)
	if err := s.store.SetNagOptOut(db.NagOptOut{Login: "bob", PR: "acme/catalog#10", Kind: "notme", Until: forever, At: later}); err != nil {
		t.Fatal(err)
	}
	again, _ := s.store.ListNagOptOuts(time.Now().UTC().Format(time.RFC3339))
	if len(first) != 1 || len(again) != 1 || again[0].At != first[0].At || again[0].Until != forever {
		t.Fatalf("repeat not-me: %+v then %+v", first, again)
	}
}
