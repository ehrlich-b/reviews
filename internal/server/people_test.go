package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/auth"
	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/nag"
	"github.com/ehrlich-b/reviews/internal/stats"
)

const root = "root@example.com"

// cookieOf is the browser of someone who signed in, whether or not they may come in.
func cookieOf(t testing.TB, s *Server, email string) *http.Cookie {
	t.Helper()
	if s.auth == nil {
		c := signInConfig
		c.Allowed = s.maySignIn
		var err error
		if s.auth, err = auth.New(s.store, c); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.store.SavePerson(db.AuthPerson{Sub: email, Email: email, ConfirmedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.SessionPerson(sha(email), time.Now()); err != nil {
		if err := s.store.AddSession(sha(email), email, time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	return &http.Cookie{Name: "__Host-reviews_session", Value: email}
}

func adminCookie(t testing.TB, s *Server) *http.Cookie {
	t.Helper()
	if !s.isAdmin(root) {
		s.adminEmails = []string{root}
	}
	return cookieOf(t, s, root)
}

// asAdmin makes a request one that an admin's browser sends from the admin page.
func asAdmin(t testing.TB, s *Server, r *http.Request) {
	t.Helper()
	r.AddCookie(adminCookie(t, s))
	r.Header.Set("Origin", signInConfig.PublicURL)
}

func admin(t testing.TB, s *Server, method, path string, body any) (int, string) {
	t.Helper()
	raw, _ := json.Marshal(body)
	r := httptest.NewRequest(method, path, strings.NewReader(string(raw)))
	asAdmin(t, s, r)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w.Code, strings.TrimSpace(w.Body.String())
}

func person(login, email, slack, team string) map[string]string {
	return map[string]string{"login": login, "email": email, "slack_user_id": slack, "team": team}
}

func reads(s *Server, c *http.Cookie) int {
	r := httptest.NewRequest("GET", "/api/sets/ABC-123", nil)
	r.AddCookie(c)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w.Code
}

func TestATeamLetsAPersonIn(t *testing.T) {
	s, store := setsServer(t, filepath.Join(sampleDir, "results"), "tok")
	s.slackMappings = map[string]nag.Person{"dave": {SlackID: "U1000004"}}
	bob := cookieOf(t, s, "bob@example.com")
	if got := reads(s, bob); got != 401 {
		t.Fatalf("on no team: %d", got)
	}
	if err := store.AskToSignIn("bob@example.com", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, body := admin(t, s, "GET", "/api/admin/people", nil); !strings.Contains(body, `"waiting":[{"email":"bob@example.com"`) {
		t.Errorf("bob isn't waiting: %s", body)
	}
	// A login alone goes on no team.
	if code, why := admin(t, s, "POST", "/api/admin/team/member", map[string]string{"team": "sample", "username": "bob"}); code != 409 || !strings.Contains(why, "an email and a Slack account first") {
		t.Errorf("a bare login: %d %s", code, why)
	}
	if code, _ := admin(t, s, "POST", "/api/admin/team/member", map[string]string{"team": "sample", "username": "dave"}); code != 409 {
		t.Errorf("a login without an email: %d", code)
	}
	for name, p := range map[string]map[string]string{
		"no login": person("", "bob@example.com", "U1000002", "sample"), "no email": person("bob", "", "U1000002", "sample"),
		"no Slack": person("bob", "bob@example.com", "", "sample"), "a Slack name": person("bob", "bob@example.com", "bob", "sample"),
		"another domain": person("bob", "bob@elsewhere.example", "U1000002", "sample"), "two emails": person("bob", "x@y@example.com", "U1000002", "sample"),
		"no such team": person("bob", "bob@example.com", "U1000002", "nope"), "markup": person("<b>", "bob@example.com", "U1000002", "sample"),
	} {
		if code, why := admin(t, s, "POST", "/api/admin/person", p); code != 400 {
			t.Errorf("%s: %d %s", name, code, why)
		}
	}
	for name, p := range map[string]map[string]string{
		"alice's email": person("bob", "Alice@example.com", "U1000002", "sample"), "alice's Slack": person("bob", "bob@example.com", "U1000001", "sample"),
		"not the settings' Slack": person("Dave", "dave@example.com", "U1000009", "sample"),
	} {
		if code, why := admin(t, s, "POST", "/api/admin/person", p); code != 409 {
			t.Errorf("%s: %d %s", name, code, why)
		}
	}
	if got := reads(s, bob); got != 401 {
		t.Fatalf("a refused change let bob in: %d", got)
	}

	// Known but on no team: still out.
	if code, why := admin(t, s, "POST", "/api/admin/person", person("bob", "Bob@Example.com", "U1000002", "")); code != 204 {
		t.Fatalf("%d %s", code, why)
	}
	if got := reads(s, bob); got != 401 {
		t.Errorf("known, on no team: %d", got)
	}
	if code, why := admin(t, s, "POST", "/api/admin/team/member", map[string]string{"team": "sample", "username": "BOB"}); code != 204 {
		t.Fatalf("%d %s", code, why)
	}
	if got := reads(s, bob); got != 200 {
		t.Errorf("on a team: %d", got)
	}
	people, err := s.nagPeople()
	if err != nil || people["bob"].SlackID != "U1000002" {
		t.Errorf("the nag's bob: %+v %v", people["bob"], err)
	}
	if code, _ := admin(t, s, "DELETE", "/api/admin/person?login=bob", nil); code != 409 {
		t.Errorf("forgot someone on a team: %d", code)
	}
	if code, _ := admin(t, s, "DELETE", "/api/admin/team/member?team=sample&user=bob", nil); code != 204 {
		t.Errorf("off the team: %d", code)
	}
	if got := reads(s, bob); got != 401 {
		t.Errorf("off the team: %d", got)
	}
	if code, _ := admin(t, s, "DELETE", "/api/admin/person?login=Bob", nil); code != 204 {
		t.Errorf("forget: %d", code)
	}
	if login, err := store.LoginOf("bob@example.com"); login != "" || err != nil {
		t.Errorf("still known: %q %v", login, err)
	}
}

func TestWhoIsAnAdmin(t *testing.T) {
	s, _ := setsServer(t, filepath.Join(sampleDir, "results"), "tok")
	do := func(method, path, origin, bearer string, c *http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(`{"name":"new"}`))
		if c != nil {
			r.AddCookie(c)
		}
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	boss, alice, here := adminCookie(t, s), cookieOf(t, s, "alice@example.com"), signInConfig.PublicURL
	for _, c := range []struct {
		name, method, origin, bearer string
		who                          *http.Cookie
		want                         int
	}{
		{"nobody", "GET", "", "", nil, 401}, {"a team member", "GET", "", "", alice, 403}, {"an admin", "GET", "", "", boss, 200},
		{"nobody's change", "POST", here, "", nil, 401}, {"a team member's change", "POST", here, "", alice, 403},
		{"a neighbor site's page", "POST", "https://other.example.com", "", boss, 403}, {"no page at all", "POST", "", "", boss, 403},
		{"an app's token", "GET", "", "rva_tok", nil, 401}, {"the scheduler's token", "GET", "", "tok", nil, 401},
		{"an old admin cookie", "GET", "", "", &http.Cookie{Name: "reviews_admin", Value: "x"}, 401},
		{"an admin's change", "POST", here, "", boss, 204},
	} {
		path := "/api/admin/people"
		if c.method == "POST" {
			path = "/api/admin/team"
		}
		if got := do(c.method, path, c.origin, c.bearer, c.who); got.Code != c.want {
			t.Errorf("%s: %d, want %d: %s", c.name, got.Code, c.want, got.Body)
		}
	}
	// An admin on no team reads reviews, and one who was taken off the list does neither.
	if got := reads(s, boss); got != 200 {
		t.Errorf("an admin reads: %d", got)
	}
	s.adminEmails = []string{"", "other@example.com"}
	if got := do("GET", "/admin", "", "", boss); got.Code != 401 {
		t.Errorf("a former admin: %d", got.Code)
	}
	// An app's token of an admin's own is no admin either.
	s.adminEmails = []string{"ALICE@example.com"}
	if got := do("POST", "/api/admin/team", here, "rva_tok", nil); got.Code != 401 {
		t.Errorf("an admin's app: %d", got.Code)
	}
	if got := do("GET", "/admin", "", "", alice); got.Code != 200 || !strings.Contains(got.Body.String(), "alice@example.com") || got.Header().Get("X-Frame-Options") != "DENY" {
		t.Errorf("the page: %d", got.Code)
	}
	if got := do("POST", "/api/admin/login", here, "", nil); got.Code == 204 || got.Code == 200 {
		t.Errorf("the token login is still there: %d", got.Code)
	}

	r := httptest.NewRequest("GET", "/admin", nil)
	r.Header.Set("Accept", "text/html")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != 302 || w.Header().Get("Location") != "/auth/google/login?next="+url.QueryEscape("/admin") {
		t.Errorf("a browser: %d %s", w.Code, w.Header().Get("Location"))
	}
	s.auth = nil
	if got := do("GET", "/admin", "", "", boss); got.Code != 503 {
		t.Errorf("sign-in off: %d", got.Code)
	}
}

// DM links keep working when the key comes from the settings, and across restarts when it doesn't.
func TestLinkKey(t *testing.T) {
	_, store := setsServer(t, filepath.Join(sampleDir, "results"), "tok")
	key := func(set string) string { return New(store, nil, nil, Config{LinkKey: set}).linkKey }
	if key("set") != "set" || len(key("")) != 64 || key("") != key("") {
		t.Errorf("%q %q %q", key("set"), key(""), key(""))
	}
}

// Being on a team is what lets a person in, so deleting the team must end it on every connection of the pool.
func TestDeletingATeamEndsItsMembersAccess(t *testing.T) {
	s, store := setsServer(t, filepath.Join(sampleDir, "results"), "tok")
	bob := cookieOf(t, s, "bob@example.com")
	adminCookie(t, s)
	for i := range 10 {
		team := fmt.Sprintf("t%d", i)
		if err := store.CreateTeam(team); err != nil {
			t.Fatal(err)
		}
		if code, why := admin(t, s, "POST", "/api/admin/person", person("bob", "bob@example.com", "U1000002", team)); code != 204 || reads(s, bob) != 200 {
			t.Fatalf("on %s: %d %s, reads %d", team, code, why, reads(s, bob))
		}
		var wg sync.WaitGroup
		for range 8 { // page loads at once open more connections
			wg.Go(func() { s.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil)) })
		}
		wg.Wait()
		if code, why := admin(t, s, "DELETE", "/api/admin/team?name="+team, nil); code != 204 || reads(s, bob) != 401 {
			t.Fatalf("after deleting %s: %d %s, reads %d", team, code, why, reads(s, bob))
		}
	}
}

// A login has one person behind it, however it is written: another case, or the name from before a rename on GitHub.
func TestOnePersonUnderEverySpelling(t *testing.T) {
	setup := func(t *testing.T) (*Server, *db.Store, func(want int, method, path string, body any)) {
		s, store := setsServer(t, filepath.Join(sampleDir, "results"), "tok")
		return s, store, func(want int, method, path string, body any) {
			t.Helper()
			if code, why := admin(t, s, method, path, body); code != want {
				t.Errorf("%s %s: %d, want %d: %s", method, path, code, want, why)
			}
		}
	}
	renamed := func(t *testing.T) {
		stats.Aliases["bob-old"] = "bob"
		t.Cleanup(func() { delete(stats.Aliases, "bob-old") })
	}
	t.Run("renamed later", func(t *testing.T) {
		s, store, do := setup(t)
		do(204, "POST", "/api/admin/person", person("bob-old", "bob@example.com", "U1000002", "sample"))
		renamed(t)
		do(204, "POST", "/api/admin/person", person("bob", "bob@example.com", "U1000003", ""))
		do(204, "POST", "/api/admin/person", person("bob", "bob.new@example.com", "U1000003", "sample"))
		if a, b := reads(s, cookieOf(t, s, "bob@example.com")), reads(s, cookieOf(t, s, "bob.new@example.com")); a != 401 || b != 200 {
			t.Errorf("the old email reads %d, the new one %d", a, b)
		}
		if teams, _ := store.ListTeamMemberships(); !slices.Equal(teams["sample"], []string{"alice", "bob"}) {
			t.Errorf("on the team: %v", teams)
		}
	})
	t.Run("forgotten after a rename", func(t *testing.T) {
		_, store, do := setup(t)
		do(204, "POST", "/api/admin/person", person("bob-old", "bob@example.com", "U1000002", ""))
		renamed(t)
		do(204, "DELETE", "/api/admin/person?login=bob", nil)
		if login, _ := store.LoginOf("bob@example.com"); login != "" {
			t.Errorf("the email is still %s's", login)
		}
	})
	t.Run("the old name in another case", func(t *testing.T) {
		_, store, do := setup(t)
		renamed(t)
		do(204, "POST", "/api/admin/person", person("bob", "bob@example.com", "U1000002", "sample"))
		do(204, "POST", "/api/admin/person", person("Bob-Old", "bob@example.com", "U1000003", "sample"))
		if e, _ := store.Emails(); len(e) != 2 || e["bob"] != "bob@example.com" {
			t.Errorf("emails: %v", e)
		}
	})
	t.Run("Slack under the name on the PRs", func(t *testing.T) {
		s, store, do := setup(t)
		store.AddKnownAuthor("bob")
		store.AddTeamMembership("sample", "BOB")
		store.SetSlackMapping("Bob", "U1000002", "UTC")
		do(204, "POST", "/api/admin/person", person("boB", "bob@example.com", "U1000009", ""))
		np, err := s.nagPeople()
		if err != nil || np["bob"].SlackID != "U1000009" || np["Bob"].SlackID != "" {
			t.Errorf("DMs go to %v, %v", np, err)
		}
		do(404, "DELETE", "/api/admin/team/member?team=sample&user=carol", nil)
		do(204, "DELETE", "/api/admin/team/member?team=sample&user=BOB", nil)
		if got := reads(s, cookieOf(t, s, "bob@example.com")); got != 401 {
			t.Errorf("off the team bob reads %d", got)
		}
	})
	t.Run("PRs in two cases", func(t *testing.T) {
		s, store, do := setup(t)
		store.AddKnownAuthor("bob")
		store.AddKnownAuthor("Bob")
		store.SetSlackMapping("Bob", "U1000002", "UTC")
		store.SetSlackMapping("bob", "U1000002", "UTC")
		do(204, "POST", "/api/admin/person", person("Bob", "bob@example.com", "U1000009", ""))
		if np, err := s.nagPeople(); err != nil || np["bob"].SlackID != "U1000009" || np["Bob"].SlackID != "U1000009" {
			t.Errorf("DMs go to %v, %v", np, err)
		}
	})
	t.Run("PRs in another case than the settings", func(t *testing.T) {
		s, store, do := setup(t)
		renamed(t)
		store.SetSlackMapping("Bob-Old", "U1000002", "UTC") // as GitHub wrote it
		np, err := s.nagPeople()
		if who := stats.Canonical("Bob-Old"); err != nil || np[who].SlackID != "U1000002" || np["Bob-Old"].SlackID != "" {
			t.Errorf("the old login's: DMs for %s go to %v, %v", who, np, err)
		}
		store.AddKnownAuthor("bob-old")
		store.AddKnownAuthor("Bob")
		do(204, "POST", "/api/admin/person", person("Bob", "bob@example.com", "U1000003", ""))
		if np, err := s.nagPeople(); err != nil || np["Bob"].SlackID != "U1000003" {
			t.Errorf("the new login's: DMs go to %v, %v", np, err)
		}
	})
	t.Run("two old logins with Slack accounts", func(t *testing.T) {
		s, store, _ := setup(t)
		renamed(t)
		stats.Aliases["bob-older"] = "bob"
		t.Cleanup(func() { delete(stats.Aliases, "bob-older") })
		store.SetSlackMapping("bob-old", "U1000002", "UTC")
		store.SetSlackMapping("bob-older", "U1000003", "UTC")
		for range 20 {
			if np, err := s.nagPeople(); err != nil || np["bob"].SlackID != "U1000002" {
				t.Fatalf("not the same one each time: %v %v", np, err)
			}
		}
	})
	t.Run("taken off the team after a rename", func(t *testing.T) {
		s, store, do := setup(t)
		do(204, "POST", "/api/admin/person", person("bob-old", "bob@example.com", "U1000002", "sample"))
		renamed(t)
		do(204, "POST", "/api/admin/team/member", map[string]string{"team": "sample", "username": "bob"})
		do(204, "DELETE", "/api/admin/team/member?team=sample&user=bob", nil)
		if got := reads(s, cookieOf(t, s, "bob@example.com")); got != 401 {
			teams, _ := store.ListTeamMemberships()
			t.Errorf("off the team bob reads %d: %v", got, teams)
		}
	})
	t.Run("renamed twice", func(t *testing.T) {
		s, store, do := setup(t)
		do(204, "POST", "/api/admin/person", person("bob-older", "bob@example.com", "U1000002", "sample"))
		renamed(t)
		stats.Aliases["bob-older"] = "Bob-Old"
		t.Cleanup(func() { delete(stats.Aliases, "bob-older") })
		do(204, "POST", "/api/admin/person", person("bob", "bob.new@example.com", "U1000003", "sample"))
		if got := reads(s, cookieOf(t, s, "bob@example.com")); got != 401 {
			e, _ := store.Emails()
			t.Errorf("the replaced email reads %d: %v", got, e)
		}
	})
	t.Run("both logins had an email", func(t *testing.T) {
		_, store, do := setup(t)
		do(204, "POST", "/api/admin/person", person("bob-old", "bob@example.com", "U1000002", ""))
		do(204, "POST", "/api/admin/person", person("bob", "bob.new@example.com", "U1000003", ""))
		renamed(t)
		do(409, "POST", "/api/admin/person", person("carol", "bob@example.com", "U1000004", ""))
		do(409, "POST", "/api/admin/person", person("carol", "Bob.New@example.com", "U1000004", ""))
		do(204, "POST", "/api/admin/person", person("bob", "bob@example.com", "U1000003", ""))
		if e, _ := store.Emails(); len(e) != 2 || e["bob"] != "bob@example.com" {
			t.Errorf("emails: %v", e)
		}
	})
	t.Run("nobody gets what is someone else's", func(t *testing.T) {
		_, store, do := setup(t)
		do(204, "POST", "/api/admin/team", map[string]string{"name": "other"})
		do(204, "POST", "/api/admin/person", person("carol", "carol@example.com", "U1000004", "other"))
		do(204, "POST", "/api/admin/person", person("bob-old", "bob@example.com", "U1000002", "sample"))
		renamed(t)
		do(409, "POST", "/api/admin/person", person("BOB", "Carol@example.com", "U1000002", ""))
		do(409, "POST", "/api/admin/person", person("Bob-OLD", "bob@example.com", "U1000004", ""))
		do(409, "POST", "/api/admin/person", person("carol", "bob@example.com", "U1000004", ""))
		do(204, "POST", "/api/admin/person", person("BOB-old", "bob@example.com", "U1000002", ""))
		teams, _ := store.ListTeamMemberships()
		e, _ := store.Emails()
		if !slices.Equal(teams["other"], []string{"carol"}) || e["carol"] != "carol@example.com" || e["bob"] != "bob@example.com" {
			t.Errorf("%v %v", teams, e)
		}
	})
	t.Run("an apostrophe", func(t *testing.T) {
		_, _, do := setup(t)
		do(204, "POST", "/api/admin/person", person("mob", "m.o'brien@example.com", "U1000002", "sample"))
	})
	t.Run("two admins at once", func(t *testing.T) {
		s, _, _ := setup(t)
		adminCookie(t, s)
		for i := range 10 {
			codes := make([]int, 2)
			var wg sync.WaitGroup
			for j := range codes {
				wg.Go(func() {
					l := fmt.Sprintf("p%d-%d", i, j)
					codes[j], _ = admin(t, s, "POST", "/api/admin/person", person(l, l+"@example.com", fmt.Sprintf("U2%06d", i), ""))
				})
			}
			wg.Wait()
			if slices.Sort(codes); !slices.Equal(codes, []int{204, 409}) {
				t.Errorf("one Slack account for two people: %v", codes)
			}
		}
	})
}

// An old page still shows a team that is gone.
func TestAddingToATeamThatIsGone(t *testing.T) {
	s, store := setsServer(t, filepath.Join(sampleDir, "results"), "tok")
	if code, why := admin(t, s, "POST", "/api/admin/person", person("bob", "bob@example.com", "U1000002", "")); code != 204 {
		t.Fatalf("%d %s", code, why)
	}
	if code, why := admin(t, s, "POST", "/api/admin/team/member", map[string]string{"team": "gone", "username": "bob"}); code != 404 || why != "there is no team gone" {
		t.Errorf("%d %s", code, why)
	}
	if teams, _ := store.ListTeamMemberships(); len(teams["gone"]) != 0 {
		t.Errorf("stored anyway: %v", teams)
	}
}

// ADMIN_TOKEN signed the links in DMs before NAG_LINK_KEY did: with its value there, links already sent still work.
func TestLinksSignedWithTheOldKey(t *testing.T) {
	_, store := setsServer(t, filepath.Join(sampleDir, "results"), "tok")
	for key, works := range map[string]bool{"the-old-token": true, "another": false, "": false} {
		s := New(store, nil, nil, Config{LinkKey: key})
		sent := nag.Links{BaseURL: "https://reviews.example.com", Secret: "the-old-token", Now: time.Now().Add(-24 * time.Hour)}
		u, err := url.Parse(sent.MeURL("bob"))
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest("GET", u.RequestURI(), nil))
		if ok := w.Code == 200 && !strings.Contains(w.Body.String(), "Link expired or invalid"); ok != works {
			t.Errorf("key %q: works %v, want %v (%d)", key, ok, works, w.Code)
		}
	}
}

// Every admin route refuses everyone but an admin's browser on this site's own page.
func TestEveryAdminRouteIsGuarded(t *testing.T) {
	s, _ := setsServer(t, filepath.Join(sampleDir, "results"), "tok")
	boss, alice, out := adminCookie(t, s), cookieOf(t, s, "alice@example.com"), cookieOf(t, s, "out@example.com")
	do := func(route, origin, bearer string, c *http.Cookie) int {
		method, path, _ := strings.Cut(route, " ")
		r := httptest.NewRequest(method, path, strings.NewReader("{}"))
		if c != nil {
			r.AddCookie(c)
		}
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w.Code
	}
	here := signInConfig.PublicURL
	for _, route := range []string{"GET /admin", "GET /api/admin/people", "GET /admin/nag-plan", "GET /admin/review-load", "GET /admin/digest",
		"GET /admin/me-link?user=bob", "POST /api/admin/team", "DELETE /api/admin/team?name=sample", "POST /api/admin/team/member",
		"DELETE /api/admin/team/member?team=sample&user=alice", "POST /api/admin/person", "DELETE /api/admin/person?login=alice",
		"POST /api/admin/nag", "POST /api/admin/nag/away", "POST /api/admin/nag/ack"} {
		for _, c := range []struct {
			name, bearer string
			who          *http.Cookie
		}{{"nobody", "", nil}, {"someone off the teams", "", out}, {"a team member", "", alice}, {"an app", "rva_tok", nil}, {"the scheduler", "tok", nil}} {
			if got := do(route, here, c.bearer, c.who); got != 401 && got != 403 {
				t.Errorf("%s by %s: %d", route, c.name, got)
			}
		}
		if strings.HasPrefix(route, "GET") {
			continue
		}
		for _, from := range []string{"", "null", "https://other.example.com", "http://reviews.example.com", here + ".evil.example", here + ":444"} {
			if got := do(route, from, "", boss); got != 403 {
				t.Errorf("%s from %q: %d", route, from, got)
			}
		}
	}
}

// A database that can't be read is neither a yes nor a "sign in first".
func TestSignInWithoutTheDatabase(t *testing.T) {
	s, store := setsServer(t, filepath.Join(sampleDir, "results"), "tok")
	alice, boss := cookieOf(t, s, "alice@example.com"), adminCookie(t, s)
	store.Close()
	for _, c := range []*http.Cookie{alice, boss} {
		for _, path := range []string{"/api/sets/ABC-123", "/admin"} {
			r := httptest.NewRequest("GET", path, nil)
			r.AddCookie(c)
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			if w.Code != 503 {
				t.Errorf("%s as %s: %d", path, c.Value, w.Code)
			}
		}
	}
}

func TestAdminPageEscapesNames(t *testing.T) {
	s, store := setsServer(t, filepath.Join(sampleDir, "results"), "tok")
	bad := `x'"><img src=x onerror=alert(1)></script><script>alert(2)</script>`
	if code, why := admin(t, s, "POST", "/api/admin/team", map[string]string{"name": bad}); code != 204 {
		t.Fatalf("%d %s", code, why)
	}
	store.AddTeamMembership(bad, bad)
	store.AddKnownAuthor(bad)
	if _, page := admin(t, s, "GET", "/admin", nil); !strings.Contains(page, "onerror") || strings.Contains(page, "<img") || strings.Contains(page, "<script>alert") {
		t.Error("the page has the name as markup, or not at all")
	}
}
