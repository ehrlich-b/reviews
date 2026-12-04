package server

import (
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/nag"
)

var awaySigRE = regexp.MustCompile(`name="what" value="away"><input type="hidden" name="bsig" value="([^"]+)"`)

// bobToldAt is who the plan at now tells about acme/catalog#10, and whether the planner counts bob as away.
func bobToldAt(t *testing.T, s *Server, now time.Time) (string, bool) {
	t.Helper()
	people, _ := s.nagPeople()
	p, prs, err := s.planner(now, nag.Live, true, people)
	if err != nil {
		t.Fatal(err)
	}
	told := ""
	for _, e := range p.Plan(prs) {
		if e.Court == "reviewer" && e.Number == 10 {
			told = e.Recipient
		}
	}
	return told, p.Away != nil && p.Away("bob")
}

// "I'm away until…" on /me: a signed POST like the decline, a date at most 30 days out, with an Undo,
// stored as the away opt-out with that expiry. While away: no DM, no new routing, and what they hold moves on. /me
// says "Away until <date>", /nag lists who is away until when, and an expired away stops counting by itself. The
// admin's manual strike (away with no end) keeps working and the button can't replace or undo it.
func TestMeAwayUntil(t *testing.T) {
	s := meServer(t)
	link, _ := url.Parse(s.nagLinks().MeURL("bob"))
	sig := link.Query().Get("sig")
	body := get(s, link.RequestURI(), nil).Body.String()
	m := awaySigRE.FindStringSubmatch(body)
	if m == nil || !strings.Contains(body, `action="/me/away"`) || strings.Contains(body, "Away until") {
		t.Fatalf("no away button:\n%s", body)
	}
	if body := get(s, "/me?user=bob", nil).Body.String(); strings.Contains(body, `action="/me/away"`) {
		t.Fatal("the read-only page has the away button")
	}
	now := time.Now()
	held := now.AddDate(0, 0, -1) // the day the digest gave bob #10: his, not yet missed
	if who, _ := bobToldAt(t, s, held); who != "bob" {
		t.Fatalf("before: #10 goes to %q, want bob", who)
	}
	ny := nyLoc()
	day := func(n int) string { return now.In(ny).AddDate(0, 0, n).Format("2006-01-02") }
	form := func(until, bsig string) url.Values {
		return url.Values{"user": {"bob"}, "sig": {sig}, "what": {"away"}, "bsig": {bsig}, "until": {until}}
	}
	// Signed for bob and for "away" only.
	if rr := post(s, "/me/away", url.Values{"user": {"bob"}, "what": {"away"}, "bsig": {m[1]}, "until": {day(3)}}); rr.Code != 403 {
		t.Fatalf("unsigned: %d", rr.Code)
	}
	// Over 30 days after the first day (today, with the old form's single date), before it, or no date: refused,
	// nothing stored.
	for _, d := range []string{day(31), day(-1), "soon"} {
		if body := post(s, "/me/away", form(d, m[1])).Body.String(); !strings.Contains(body, "Pick a") {
			t.Fatalf("%s accepted:\n%s", d, body)
		}
	}
	if _, away := bobToldAt(t, s, now); away {
		t.Fatal("a refused date made bob away")
	}
	// Away through day(5).
	rr := post(s, "/me/away", form(day(5), m[1]))
	last, _ := time.ParseInLocation("2006-01-02", day(5), ny)
	label := last.Format("Mon Jan 2")
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), "Away until "+label) || !strings.Contains(rr.Body.String(), `action="/me/back"`) {
		t.Fatalf("away: %d\n%s", rr.Code, rr.Body.String())
	}
	optouts, _ := s.store.ListNagOptOuts(now.UTC().Format(time.RFC3339))
	var stored *db.NagOptOut
	for i := range optouts {
		if optouts[i].Login == "bob" && optouts[i].Kind == "away" {
			stored = &optouts[i]
		}
	}
	if stored == nil || stored.Until != last.AddDate(0, 0, 1).UTC().Format(time.RFC3339) {
		t.Fatalf("stored %+v", stored)
	}
	// While away, the PR he was asked for (and held since yesterday) moves on; he is told nothing.
	who, away := bobToldAt(t, s, held)
	if !away || who == "bob" {
		t.Fatalf("away: #10 to %q (away %v)", who, away)
	}
	// /nag lists him, until when.
	d, err := s.nagPage(now)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Away) != 1 || d.Away[0].Login != "bob" || d.Away[0].Until != label {
		t.Fatalf("/nag away: %+v", d.Away)
	}
	// Expired: counts no more, with nothing to do.
	if _, away := bobToldAt(t, s, last.AddDate(0, 0, 1).Add(time.Minute)); away {
		t.Fatal("still away after it expired")
	}
	if _, away := bobToldAt(t, s, last.AddDate(0, 0, 1).Add(-time.Minute)); !away {
		t.Fatal("not away on his last day away")
	}
	// Undo.
	until, _ := s.nagLinks().ValidMe("bob", sig, now)
	back := form("", s.nagLinks().BatchSig("back", "bob", "away", until))
	if rr := post(s, "/me/back", back); rr.Code != 200 || !strings.Contains(rr.Body.String(), "Undone") || !strings.Contains(rr.Body.String(), `action="/me/away"`) {
		t.Fatalf("undo: %d\n%s", rr.Code, rr.Body.String())
	}
	if _, away := bobToldAt(t, s, now); away {
		t.Fatal("still away after Undo")
	}
	// The admin's manual strike: no end, shown, and the button can neither replace nor undo it.
	if err := s.store.SetNagOptOut(db.NagOptOut{Login: "bob", Kind: "away", Until: forever, At: now.UTC().Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
	if body := post(s, "/me/away", form(day(2), m[1])).Body.String(); !strings.Contains(body, "Away is set by the admin") {
		t.Fatalf("away over a strike:\n%s", body)
	}
	if body := post(s, "/me/back", back).Body.String(); !strings.Contains(body, "Away is set by the admin") {
		t.Fatalf("undo of a strike:\n%s", body)
	}
	if body := get(s, link.RequestURI(), nil).Body.String(); !strings.Contains(body, "Away until further notice (set by the admin)") || strings.Contains(body, `action="/me/away"`) {
		t.Fatalf("struck page:\n%s", body)
	}
	if who, away := bobToldAt(t, s, held); !away || who == "bob" {
		t.Fatalf("struck: #10 to %q (away %v)", who, away)
	}
	if _, away := bobToldAt(t, s, now.AddDate(0, 0, 60)); !away {
		t.Fatal("the strike expired")
	}
}
