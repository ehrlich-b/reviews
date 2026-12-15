package auth

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"
)

// An account that left the organization but kept its address has no hosted domain any more.
func TestARefreshNeedsTheHostedDomain(t *testing.T) {
	for _, how := range []string{"full", "bare", "no ID token"} {
		s := newSite(t)
		client, tokens := s.tokens("alice")
		s.google.Do(func() { s.google.Bare, s.google.NoID = how == "bare", how == "no ID token" })
		tokens = s.refresh(client, tokens, 200) // what the ID token leaves out is asked for
		s.google.Do(func() { s.google.People["alice"].Hosted = "" })
		if code, _, _ := s.post("/oauth/token", refreshForm(client, tokens)); code != 400 {
			t.Errorf("%s: %d, want 400", how, code)
		}
	}
}

func TestErrorsGoStraightOnlyToThisComputer(t *testing.T) {
	s := newSite(t)
	evil := "https://evil.example/phish"
	client := s.register(evil)
	if code, loc, _ := s.get(authorizePath + "?" + url.Values{"client_id": {client}, "redirect_uri": {evil}}.Encode()); code != 400 || loc != "" {
		t.Errorf("no session, no click: %d to %q", code, loc)
	}
	if code, _, head := s.post(authorizePath, url.Values{"client_id": {client}, "redirect_uri": {evil}}); code != 400 || head.Get("Location") != "" {
		t.Errorf("posted: %d to %q", code, head.Get("Location"))
	}
}

// The approval page shows the host, so one that only looks like another can't be registered. As xn-- it can: that is shown.
func TestALookAlikeHostIsRefused(t *testing.T) {
	for host, ok := range map[string]bool{"cl%D0%B0ude.ai": false, "app.example%E2%80%AE": false, "xn--clude-6nf.ai": true, "app.example:8443": true, "[::1]:80": true} {
		if got := redirectOK("https://" + host + "/cb"); got != ok {
			t.Errorf("%s: %v", host, got)
		}
	}
}

// A thief who uses a copied refresh token right after its owner did must not get a sign-in of their own.
func TestARetryDoesNotSplitTheSignIn(t *testing.T) {
	s := newSite(t)
	client, stolen := s.tokens("alice")
	owner := s.refresh(client, stolen, 200)
	s.later(20 * time.Second)
	thief := s.refresh(client, stolen, 200)
	s.later(time.Hour)
	owner = s.refresh(client, owner, 200)
	s.later(time.Hour)
	if code, _, _ := s.post("/oauth/token", refreshForm(client, thief)); code != 400 {
		t.Errorf("the second chain goes on: %d", code)
	}
	if s.who(owner) != "" {
		t.Error("the theft was not noticed")
	}
}

func TestAClosedAccountsBrowserIsOut(t *testing.T) {
	s := newSite(t)
	client := s.register("http://localhost/callback")
	code := s.code(client, "alice")
	s.google.Do(func() { s.google.People["alice"].Closed = true })
	if got, out, _ := s.post("/oauth/token", trade(client, code)); got != 400 {
		t.Errorf("an app approved just before got tokens: %d %v", got, out)
	}
	s = newSite(t)
	s.signIn(loginPath+"?next=/api/sets", "alice")
	s.google.Do(func() { s.google.People["alice"].Closed = true })
	s.later(accessLife + time.Minute)
	if p, err := s.auth.Session(s.request()); err == nil {
		t.Errorf("the browser still reads as %q", p.Email)
	}
}

// While Google hangs, logins anyone can start must not hold up a refresh.
func TestLoginsDontBlockARefresh(t *testing.T) {
	s := newSite(t)
	client, tokens := s.tokens("alice")
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer hang.Close()
	s.config.Issuer = hang.URL
	s.restart()
	const timeout = 300 * time.Millisecond // 10 s in the service
	s.auth.google.http.Timeout = timeout
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if res, err := http.Get(s.url + loginPath + "?next=/api/sets"); err == nil {
				res.Body.Close()
			}
		})
	}
	time.Sleep(50 * time.Millisecond)
	start := time.Now()
	code, _, _ := s.post("/oauth/token", refreshForm(client, tokens))
	if took := time.Since(start); code != 200 || took > 4*timeout {
		t.Errorf("the refresh answered %d after %.1f timeouts", code, float64(took)/float64(timeout))
	}
	wg.Wait()
}
