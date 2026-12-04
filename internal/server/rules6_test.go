package server

import (
	"html/template"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/nag"
)

// Behavior of the DM and /me: decline reasons, silence, the 30-day list, labels, acks and approvals.

var (
	silenceRE = regexp.MustCompile(`action="/me/silence"><input type="hidden" name="user" value="([^"]+)"><input type="hidden" name="sig" value="([^"]*)"><input type="hidden" name="pr" value="([^"]+)"><input type="hidden" name="bsig" value="([^"]+)"`)
	unsilRE   = regexp.MustCompile(`action="/me/unsilence">.*?name="pr" value="([^"]+)"><input type="hidden" name="bsig" value="([^"]+)"`)
	ackRE     = regexp.MustCompile(`action="/me/ack">.*?name="batch" value="([^"]+)"><input type="hidden" name="bsig" value="([^"]+)"`)
	unackRE   = regexp.MustCompile(`action="/me/unack">.*?name="batch" value="([^"]+)"><input type="hidden" name="bsig" value="([^"]+)"`)
	declineRE = regexp.MustCompile(`action="/me/decline">.*?name="batch" value="([^"]+)"><input type="hidden" name="bsig" value="([^"]+)"`)
)

// signedMe is login's signed page link: its request URI and its sig.
func signedMe(s *Server, login string) (string, string) {
	u, _ := url.Parse(s.nagLinks().MeURL(login))
	return u.RequestURI(), u.Query().Get("sig")
}

// "I can't review this" takes an optional "Why?" of up to 500 characters. It's stored with the decline, shown
// on /nag and on the page of whoever the batch moves to ("Passed on by bob: ..."), escaped everywhere, and never put
// in a Slack DM.
func TestDeclineReason(t *testing.T) {
	s := meServer(t)
	page, sig := signedMe(s, "bob")
	body := get(s, page, nil).Body.String()
	m := declineRE.FindStringSubmatch(body)
	if m == nil || !strings.Contains(body, `<label for="why-acme-catalog-10">Why? (optional)</label><input type="text" id="why-acme-catalog-10" name="reason" maxlength="500"`) {
		t.Fatalf("no reason field:\n%s", body)
	}
	form := url.Values{"user": {"bob"}, "sig": {sig}, "batch": {m[1]}, "bsig": {m[2]}}

	form.Set("reason", strings.Repeat("é", 501))
	if rr := post(s, "/me/decline", form); !strings.Contains(rr.Body.String(), "Reason over 500 characters") {
		t.Fatalf("501 characters %d:\n%s", rr.Code, rr.Body.String())
	}
	if o, _ := s.store.ListNagOptOuts(time.Now().UTC().Format(time.RFC3339)); len(o) != 0 {
		t.Fatalf("an over-long reason recorded %+v", o)
	}

	reason := `<script>alert(1)</script> on leave & "busy"` + "\nuntil Monday"
	form.Set("reason", reason)
	if rr := post(s, "/me/decline", form); rr.Code != 200 {
		t.Fatalf("decline %d", rr.Code)
	}
	o, _ := s.store.ListNagOptOuts(time.Now().UTC().Format(time.RFC3339))
	stored := `<script>alert(1)</script> on leave & "busy" until Monday`
	if len(o) != 1 || o[0].Reason != stored {
		t.Fatalf("stored %+v", o)
	}
	escaped := `&lt;script&gt;alert(1)&lt;/script&gt; on leave &amp; &#34;busy&#34; until Monday`
	body = get(s, page, nil).Body.String()
	if !strings.Contains(body, "Your reason: "+escaped) || strings.Contains(body, "<script>alert") {
		t.Fatalf("bob's page:\n%s", body)
	}
	// It moves to carol: her page says who passed it on, and why.
	sentRow(t, s, "carol", time.Now().Add(time.Second))
	body = get(s, "/me?user=carol", nil).Body.String()
	if !strings.Contains(body, `<p class="passedby">Passed on by bob: `+escaped+`</p>`) || strings.Contains(body, "<script>alert") {
		t.Fatalf("carol's page:\n%s", body)
	}
	// Someone the batch was listed to before the decline, and who doesn't have it now, isn't told why.
	if err := s.store.InsertNagPlan([]db.NagPlanRow{{RunID: "r-dana", At: time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339),
		Day: time.Now().Add(-48 * time.Hour).In(nyLoc()).Format("2006-01-02"), Mode: "live", Recipient: "dana", Repo: "acme/catalog", Number: 10,
		Court: "reviewer", Role: "routed", Reason: "x", WouldSend: true, Sent: true}}); err != nil {
		t.Fatal(err)
	}
	if body := get(s, "/me?user=dana", nil).Body.String(); !strings.Contains(body, "catalog#10</a>") || strings.Contains(body, "Passed on by") {
		t.Fatalf("dana's page:\n%s", body)
	}
	// /nag lists the decline with its reason.
	_, html := nagPageAt(t, s, time.Now())
	s.tmpl = template.Must(template.New("").ParseFS(templatesFS, "templates/me.html")) // nagPageAt swapped it
	if !strings.Contains(html, `<td class="mono">bob</td><td class="mono">catalog#10</td>`) || !strings.Contains(html, "<td>"+escaped+"</td>") ||
		strings.Contains(html, "<script>alert") {
		t.Fatalf("/nag's Passed on section lacks the reason")
	}
	// Never in a Slack DM: carol's DM about the batch, and every DM the tick sends, say nothing of it.
	ts := &textSlack{}
	s.dm = ts
	s.nagSettings.Allowlist["carol"] = true
	s.store.SetSlackMapping("carol", "U-carol", "America/New_York")
	s.fullSyncOK = time.Now()
	s.store.SetSyncState("acme/catalog", time.Now().UTC().Format(time.RFC3339))
	p, entries, err := s.nagPlan(time.Now(), nag.Live, s.freshness(time.Now()), nil)
	if err != nil {
		t.Fatal(err)
	}
	links := s.nagLinksAt(time.Now())
	for _, who := range []string{"carol", "bob", "alice"} {
		var mine []nag.Entry
		for _, e := range entries {
			if e.Recipient == who {
				mine = append(mine, e)
			}
		}
		if dm := links.RenderDM(who, p.DMView(who, entries, mine, nil)); strings.Contains(dm, "leave") || strings.Contains(dm, "script") {
			t.Fatalf("%s's DM carries the reason:\n%s", who, dm)
		}
	}
	// Exactly 500 characters is fine.
	if err := s.store.DeleteNagNotMe("bob", []string{"acme/catalog#10"}); err != nil {
		t.Fatal(err)
	}
	if r, ok := cleanReason(strings.Repeat("x", 500)); !ok || len(r) != 500 {
		t.Fatal("500 characters refused")
	}
}

// A silence button per PR in /me's author section, signed for that user, action and PR, with an Undo. It
// stops that PR's "open too long" line for its author and nothing else.
func TestSilenceOwnPR(t *testing.T) {
	s := meServer(t)
	page, sig := signedMe(s, "bob")
	body := get(s, page, nil).Body.String()
	m := silenceRE.FindStringSubmatch(body)
	if m == nil || m[3] != "acme/catalog#11" || !strings.Contains(body, `<a href="http://x">catalog#11</a> <span class="t">old PR</span> <span class="dim">(open `) {
		t.Fatalf("no silence button on bob's own PR:\n%s", body)
	}
	if strings.Contains(get(s, "/me?user=bob", nil).Body.String(), `action="/me/silence"`) {
		t.Fatal("an unsigned page has a silence button")
	}
	_, aliceSig := signedMe(s, "alice")
	until, _ := s.nagLinks().ValidMe("bob", sig, time.Now())
	for name, f := range map[string]url.Values{
		"another PR":          {"user": {"bob"}, "sig": {sig}, "pr": {"acme/catalog#10"}, "bsig": {m[4]}},
		"as alice":            {"user": {"alice"}, "sig": {aliceSig}, "pr": {m[3]}, "bsig": {m[4]}},
		"alice's page sig":    {"user": {"bob"}, "sig": {aliceSig}, "pr": {m[3]}, "bsig": {m[4]}},
		"a decline signature": {"user": {"bob"}, "sig": {sig}, "pr": {m[3]}, "bsig": {s.nagLinks().BatchSig("decline", "bob", m[3], until)}},
		"in the batch field":  {"user": {"bob"}, "sig": {sig}, "batch": {m[3]}, "bsig": {m[4]}},
	} {
		if rr := post(s, "/me/silence", f); rr.Code != 403 {
			t.Fatalf("%s: %d", name, rr.Code)
		}
	}
	// alice's own signed silence for her PR can't be pointed at bob's.
	alicePR := s.nagLinks().BatchSig("silence", "alice", "acme/catalog#10", until)
	if rr := post(s, "/me/silence", url.Values{"user": {"alice"}, "sig": {aliceSig}, "pr": {"acme/catalog#11"}, "bsig": {alicePR}}); rr.Code != 403 {
		t.Fatalf("alice's silence onto bob's PR: %d", rr.Code)
	}
	if o, _ := s.store.ListNagOptOuts(time.Now().UTC().Format(time.RFC3339)); len(o) != 0 {
		t.Fatalf("a refused silence recorded %+v", o)
	}

	rr := post(s, "/me/silence", url.Values{"user": {"bob"}, "sig": {sig}, "pr": {m[3]}, "bsig": {m[4]}})
	o, _ := s.store.ListNagOptOuts(time.Now().UTC().Format(time.RFC3339))
	if rr.Code != 200 || len(o) != 1 || o[0].Kind != "silence" || o[0].PR != "acme/catalog#11" || o[0].Login != "bob" || o[0].Until != forever {
		t.Fatalf("silence %d %+v", rr.Code, o)
	}
	body = rr.Body.String()
	um := unsilRE.FindStringSubmatch(body)
	if um == nil || !strings.Contains(body, `<span class="tag">silenced</span>`) || strings.Contains(body, `action="/me/silence"`) {
		t.Fatalf("after silencing:\n%s", body)
	}
	// The plan: bob's "open too long" line for #11 is suppressed; he still reviews #10 (not away), and #11 is still in
	// "Open authored PRs" and the 30-day list.
	s.fullSyncOK = time.Now()
	s.store.SetSyncState("acme/catalog", time.Now().UTC().Format(time.RFC3339))
	p, entries, err := s.nagPlan(time.Now(), nag.Live, s.freshness(time.Now()), nil)
	if err != nil {
		t.Fatal(err)
	}
	author := 0
	for _, e := range entries {
		if e.Recipient == "bob" && e.Court == "author" {
			author++
			if e.Suppressed != "silenced" {
				t.Fatalf("bob's author line not silenced: %+v", e)
			}
		}
	}
	if author != 1 || p.Away("bob") {
		t.Fatalf("author lines %d, bob away %v: %+v", author, p.Away("bob"), entries)
	}
	d, html := nagPageAt(t, s, time.Now())
	s.tmpl = template.Must(template.New("").ParseFS(templatesFS, "templates/me.html")) // nagPageAt swapped it
	inAuthored := false
	for _, r := range d.Authored {
		inAuthored = inAuthored || (r.Login == "bob" && r.Open == 1)
	}
	inOlder := false
	for _, r := range d.Older {
		inOlder = inOlder || (r.PR == "catalog#11" && r.Silenced)
	}
	if !inAuthored || !inOlder || !strings.Contains(html, `<span class="tag">silenced</span>`) {
		t.Fatalf("silenced PR left /nag: authored %v older %v", inAuthored, inOlder)
	}
	for _, e := range d.Excluded {
		if strings.Contains(e.Name, "silence") || strings.Contains(e.Name, "bob: struck") {
			t.Fatalf("silence shows as an exclusion: %+v", d.Excluded)
		}
	}
	// Undo, signed for unsilence on that PR only.
	if rr := post(s, "/me/unsilence", url.Values{"user": {"bob"}, "sig": {sig}, "pr": {um[1]}, "bsig": {m[4]}}); rr.Code != 403 {
		t.Fatalf("unsilence with the silence signature: %d", rr.Code)
	}
	if rr := post(s, "/me/unsilence", url.Values{"user": {"bob"}, "sig": {sig}, "pr": {um[1]}, "bsig": {um[2]}}); rr.Code != 200 || !strings.Contains(rr.Body.String(), "Undone") {
		t.Fatalf("unsilence %d", rr.Code)
	}
	if o, _ := s.store.ListNagOptOuts(time.Now().UTC().Format(time.RFC3339)); len(o) != 0 {
		t.Fatalf("undo left %+v", o)
	}
}

// /nag lists every open policy-repo PR opened more than 30 days ago, oldest first, with author, age, link and
// a 45+ tag; the admin's daily digest gets one line with the count and the link, and nobody else hears of it.
func TestOlderThan30Days(t *testing.T) {
	st := liveSettings()
	st.Mode, st.AdminLogin = nag.Digest, "elm-b"
	s, _ := bootedServer(t, st)
	ts := &textSlack{}
	s.dm, s.publicURL = ts, "https://reviews.example.com"
	s.store.SetSlackMapping("elm-b", "U-elm-b", "America/New_York")
	facts := `{"author":"alice","author_kind":"human","created_at":"2026-10-20T00:00:00Z"}`
	if err := s.store.UpsertPR(&db.PullRequest{Repo: "acme/catalog", Number: 12, Title: "newer", Author: "alice", URL: "http://x/12",
		TriageBucket: "needs_review", CreatedAt: "2026-10-20T00:00:00Z", UpdatedAt: "2026-10-28T00:00:00Z",
		SyncedAt: "2026-11-03T18:59:00Z", Facts: &facts}); err != nil {
		t.Fatal(err)
	}
	ny, _ := time.LoadLocation("America/New_York")
	at := time.Date(2026, 11, 17, 17, 10, 0, 0, ny) // a Tuesday, in the admin digest's hour
	d, html := nagPageAt(t, s, at)
	s.tmpl = template.Must(template.New("").ParseFS(templatesFS, "templates/me.html")) // nagPageAt swapped it
	var prs []string
	for _, r := range d.Older {
		prs = append(prs, r.PR)
	}
	if strings.Join(prs, ",") != "catalog#10,catalog#11" || d.Older[0].Days != 47 || !d.Older[0].Over45 || d.Older[0].Author != "alice" ||
		d.Older[1].Author != "bob" || !strings.Contains(html, `<a href="http://x">catalog#10</a>`) || !strings.Contains(html, `<span class="tag">45+</span>`) {
		t.Fatalf("older rows %+v", d.Older)
	}
	s.fullSyncOK = at
	s.store.SetSyncState("acme/catalog", at.UTC().Format(time.RFC3339))
	s.nagTick(at)
	if len(ts.to) != 1 || ts.to[0] != "U-elm-b" || !strings.Contains(ts.text[0], "\nOlder than 30 days: 2 PRs · https://reviews.example.com/nag#older-30\n") {
		t.Fatalf("admin digest to %v:\n%v", ts.to, ts.text)
	}
	// Authors never get it: the live DMs (bob's and alice's) don't mention it.
	st = liveSettings()
	s2, _ := bootedServer(t, st)
	ts2 := &textSlack{}
	s2.dm, s2.adminToken, s2.publicURL = ts2, "secret", "https://reviews.example.com"
	s2.fullSyncOK = tuesday2pm
	s2.store.SetSyncState("acme/catalog", "2026-11-03T21:59:00Z")
	afternoon(s2)
	if len(ts2.text) == 0 {
		t.Fatal("no live DMs")
	}
	for _, text := range ts2.text {
		if strings.Contains(text, "30 days") || strings.Contains(text, "older-30") {
			t.Fatalf("a live DM has the 30-day FYI:\n%s", text)
		}
	}
}

// No units and no "waiting" anywhere a reviewer reads; /me is labels and values only, with no mode and no
// explanations; the stats table has an acked column and no re-review column.
func TestMeIsLabelsAndValues(t *testing.T) {
	st := liveSettings()
	st.Mode = nag.Shadow
	s, _ := bootedServer(t, st)
	requestBob(t, s)
	s.adminToken, s.publicURL = "secret", "https://reviews.example.com"
	s.mux = http.NewServeMux()
	s.routes()
	s.tmpl = template.Must(template.New("").ParseFS(templatesFS, "templates/me.html"))
	y := time.Now().In(nyLoc()).AddDate(0, 0, -1)
	if err := s.store.InsertNagPlan([]db.NagPlanRow{{RunID: "r", At: y.UTC().Format(time.RFC3339), Day: y.Format("2006-01-02"), Mode: "shadow",
		Recipient: "bob", Repo: "acme/catalog", Number: 10, Court: "reviewer", Role: "requested", Reason: "x", WouldSend: true}}); err != nil {
		t.Fatal(err)
	}
	for _, uri := range []string{"/me?user=bob", func() string { u, _ := signedMe(s, "bob"); return u }()} {
		body := get(s, uri, nil).Body.String()
		text := regexp.MustCompile(`(?s)<style>.*?</style>|<script>.*?</script>|<[^>]+>`).ReplaceAllString(body, " ")
		for _, bad := range []string{"shadow", "unit", "waiting", "Routed: a batch", "Please close them", "Every batch assigned",
			"re-review", "would have", "nobody has been sent"} {
			if strings.Contains(text, bad) {
				t.Errorf("%s has %q:\n%s", uri, bad, text)
			}
		}
		if !strings.Contains(body, `<th class="n">acked</th>`) || !strings.Contains(body, "(open ") {
			t.Errorf("%s: no acked column or no open age", uri)
		}
	}
}

// "I'll review this" on /me, per batch, signed like the decline, with an Undo. An acked batch stays with that
// person through a missed digest and isn't a miss while acked; /nag shows it with how long it's been held; a decline
// ends it; an ack for one batch can't be replayed onto another.
func TestAck(t *testing.T) {
	s, _ := bootedServer(t, liveSettings())
	requestBob(t, s)
	s.adminToken, s.publicURL = "secret", "https://reviews.example.com"
	s.mux = http.NewServeMux()
	s.routes()
	s.tmpl = template.Must(template.New("").ParseFS(templatesFS, "templates/me.html"))
	sentRow(t, s, "bob", time.Now().Add(-time.Minute)) // today's digest gave bob #10
	tomorrow := time.Now().Add(30 * time.Hour)         // his digest has passed with no review: a miss without an ack
	page, sig := signedMe(s, "bob")
	body := get(s, page, nil).Body.String()
	m := ackRE.FindStringSubmatch(body)
	if m == nil || m[1] != "acme/catalog#10" || !strings.Contains(body, ">I'll review this</button>") {
		t.Fatalf("no ack button:\n%s", body)
	}
	if strings.Contains(get(s, "/me?user=bob", nil).Body.String(), `action="/me/ack"`) {
		t.Fatal("unsigned page has an ack button")
	}
	until, _ := s.nagLinks().ValidMe("bob", sig, time.Now())
	_, aliceSig := signedMe(s, "alice")
	for name, f := range map[string]url.Values{
		"onto another batch":  {"user": {"bob"}, "sig": {sig}, "batch": {"acme/catalog#11"}, "bsig": {m[2]}},
		"as alice":            {"user": {"alice"}, "sig": {aliceSig}, "batch": {m[1]}, "bsig": {m[2]}},
		"a decline signature": {"user": {"bob"}, "sig": {sig}, "batch": {m[1]}, "bsig": {s.nagLinks().BatchSig("decline", "bob", m[1], until)}},
	} {
		if rr := post(s, "/me/ack", f); rr.Code != 403 {
			t.Fatalf("%s: %d", name, rr.Code)
		}
	}
	// The decline button's signature can't ack, and the ack's can't decline.
	if rr := post(s, "/me/decline", url.Values{"user": {"bob"}, "sig": {sig}, "batch": {m[1]}, "bsig": {m[2]}}); rr.Code != 403 {
		t.Fatalf("ack signature declined: %d", rr.Code)
	}

	var before strings.Builder
	s.writeMissMetrics(&before, tomorrow)
	if !strings.Contains(before.String(), `reviews_nag_missed_total{login="bob"} 1`) {
		t.Fatalf("without an ack, yesterday's digest is a miss:\n%s", before.String())
	}
	rr := post(s, "/me/ack", url.Values{"user": {"bob"}, "sig": {sig}, "batch": {m[1]}, "bsig": {m[2]}})
	o, _ := s.store.ListNagOptOuts(time.Now().UTC().Format(time.RFC3339))
	if rr.Code != 200 || len(o) != 1 || o[0].Kind != "ack" || o[0].PR != "acme/catalog#10" || o[0].Login != "bob" {
		t.Fatalf("ack %d %+v", rr.Code, o)
	}
	body = rr.Body.String()
	if !strings.Contains(body, "you said you'll review this · "+time.Now().In(nyLoc()).Format("Mon Jan 2")) || unackRE.FindStringSubmatch(body) == nil ||
		ackRE.MatchString(body) || !strings.Contains(body, `action="/me/decline"`) {
		t.Fatalf("after ack:\n%s", body)
	}
	var after strings.Builder
	s.writeMissMetrics(&after, tomorrow)
	if !strings.Contains(after.String(), `reviews_nag_acked_total{login="bob"} 1`) || strings.Contains(after.String(), `reviews_nag_missed_total{login="bob"}`) {
		t.Fatalf("acked, not a miss:\n%s", after.String())
	}
	d, html := nagPageAt(t, s, time.Now().Add(time.Hour))
	s.tmpl = template.Must(template.New("").ParseFS(templatesFS, "templates/me.html")) // nagPageAt swapped it
	if len(d.Acks) != 1 || d.Acks[0].Login != "bob" || d.Acks[0].PRs != "catalog#10" || d.Acks[0].Held != "0.0 d" ||
		!strings.Contains(html, `<td class="mono">bob</td><td class="mono">catalog#10</td>`) {
		t.Fatalf("/nag acks %+v", d.Acks)
	}
	// The plan keeps it with bob after his missed digest, and says acked; without the ack it moves on.
	planned := func() string {
		s.fullSyncOK = tomorrow
		s.store.SetSyncState("acme/catalog", tomorrow.UTC().Format(time.RFC3339))
		_, entries, err := planLive(t, s, tomorrow)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if e.PRKey() == "acme/catalog#10" && e.Court == "reviewer" {
				return e.Recipient + " " + e.Why
			}
		}
		return ""
	}
	if got := planned(); !strings.HasPrefix(got, "bob acked ") {
		t.Fatalf("acked batch tomorrow: %q", got)
	}
	// Undo, then ack again and decline: the decline ends the ack.
	um := unackRE.FindStringSubmatch(body)
	if rr := post(s, "/me/unack", url.Values{"user": {"bob"}, "sig": {sig}, "batch": {um[1]}, "bsig": {um[2]}}); rr.Code != 200 {
		t.Fatalf("unack %d", rr.Code)
	}
	if o, _ := s.store.ListNagOptOuts(time.Now().UTC().Format(time.RFC3339)); len(o) != 0 {
		t.Fatalf("unack left %+v", o)
	}
	if got := planned(); strings.HasPrefix(got, "bob") {
		t.Fatalf("un-acked, missed: still bob's tomorrow: %q", got)
	}
	post(s, "/me/ack", url.Values{"user": {"bob"}, "sig": {sig}, "batch": {m[1]}, "bsig": {m[2]}})
	dm := declineRE.FindStringSubmatch(get(s, page, nil).Body.String())
	post(s, "/me/decline", url.Values{"user": {"bob"}, "sig": {sig}, "batch": {dm[1]}, "bsig": {dm[2]}})
	o, _ = s.store.ListNagOptOuts(time.Now().UTC().Format(time.RFC3339))
	if len(o) != 1 || o[0].Kind != "notme" {
		t.Fatalf("after ack then decline: %+v", o)
	}
}

// An approval at any commit takes a PR out of everyone's lists and the plan, while its author's "open too
// long" line stays.
func TestApprovedPRIsOutOfTheNag(t *testing.T) {
	s := meServer(t)
	facts := `{"author":"alice","author_kind":"human","created_at":"2026-10-01T00:00:00Z","requested":["bob"],"last_commit_at":"2026-11-02T00:00:00Z",` +
		`"reviews":[{"login":"carol","state":"APPROVED","at":"2026-10-20T00:00:00Z"}]}`
	if err := s.store.UpsertPR(&db.PullRequest{Repo: "acme/catalog", Number: 10, Title: "old PR", Author: "alice", URL: "http://x",
		TriageBucket: "needs_review", CreatedAt: "2026-10-01T00:00:00Z", UpdatedAt: "2026-10-28T00:00:00Z",
		SyncedAt: "2026-11-03T18:59:00Z", Facts: &facts}); err != nil {
		t.Fatal(err)
	}
	page, _ := signedMe(s, "bob")
	body := get(s, page, nil).Body.String()
	if strings.Contains(body, "catalog#10</a>") || !strings.Contains(body, `from previous days: <span class="count">0<`) {
		t.Fatalf("approved PR still in bob's lists:\n%s", body)
	}
	_, entries, err := s.nagPlan(time.Now(), nag.Live, s.freshness(time.Now()), nil)
	if err != nil {
		t.Fatal(err)
	}
	author := false
	for _, e := range entries {
		if e.PRKey() == "acme/catalog#10" && e.Court != "author" {
			t.Fatalf("approved PR planned: %+v", e)
		}
		author = author || (e.PRKey() == "acme/catalog#10" && e.Court == "author" && e.Recipient == "alice")
	}
	if !author {
		t.Fatal("the approved PR lost its author's open-too-long line")
	}
}

// planLive is the live plan at now, with the stored Slack mappings.
func planLive(t *testing.T, s *Server, now time.Time) (*nag.Planner, []nag.Entry, error) {
	t.Helper()
	people, err := s.nagPeople()
	if err != nil {
		t.Fatal(err)
	}
	return s.nagPlan(now, nag.Live, s.freshness(now), people)
}
