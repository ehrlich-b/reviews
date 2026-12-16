package auth

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/fakegoogle"
)

// site is the sign-in on a real port, the stand-in for Google on another, and one browser.
type site struct {
	t       *testing.T
	store   *db.Store
	auth    *Auth
	google  *fakegoogle.Google
	url     string
	browser *http.Client
	config  Config
	handler http.Handler
	skew    time.Duration
	mu      sync.Mutex
}

const back = "http://localhost:3118/callback"

func newSite(t *testing.T) *site {
	t.Helper()
	s := &site{t: t}
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.google.ServeHTTP(w, r) }))
	t.Cleanup(provider.Close)
	var err error
	if s.google, err = fakegoogle.New(provider.URL); err != nil {
		t.Fatal(err)
	}
	s.google.ClientID, s.google.Secret, s.google.Now = "client", "secret", s.now
	if s.store, err = db.Open(filepath.Join(t.TempDir(), "reviews.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.store.Close() })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.handler.ServeHTTP(w, r) }))
	t.Cleanup(srv.Close)
	s.url = srv.URL
	s.config = Config{ClientID: "client", ClientSecret: "secret", Domain: "example.com", PublicURL: srv.URL, Issuer: provider.URL, Now: s.now,
		Allowed: func(string) (bool, error) { return true, nil }}
	s.restart()
	s.newBrowser()
	return s
}

func (s *site) now() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return time.Now().Add(s.skew)
}

func (s *site) later(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.skew += d
}

// restart builds the sign-in again over the same database, as a restarted service does.
func (s *site) restart() {
	s.t.Helper()
	a, err := New(s.store, s.config)
	if err != nil {
		s.t.Fatal(err)
	}
	mux := http.NewServeMux()
	a.Routes(mux)
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "dashboard") })
	s.auth, s.handler = a, mux
}

func (s *site) newBrowser() {
	jar, _ := cookiejar.New(nil)
	s.browser = &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (s *site) get(u string) (int, string, string) {
	s.t.Helper()
	if strings.HasPrefix(u, "/") {
		u = s.url + u
	}
	res, err := s.browser.Get(u)
	if err != nil {
		s.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return res.StatusCode, res.Header.Get("Location"), string(raw)
}

func (s *site) post(path string, form url.Values) (int, map[string]any, http.Header) {
	s.t.Helper()
	res, err := s.browser.PostForm(s.url+path, form)
	if err != nil {
		s.t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out, res.Header
}

func (s *site) register(redirects ...string) string {
	s.t.Helper()
	raw, _ := json.Marshal(map[string]any{"client_name": "Test app", "redirect_uris": redirects, "token_endpoint_auth_method": "client_secret_basic"})
	res, err := http.Post(s.url+"/oauth/register", "application/json", strings.NewReader(string(raw)))
	if err != nil {
		s.t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	json.NewDecoder(res.Body).Decode(&out)
	if res.StatusCode != 201 || out["token_endpoint_auth_method"] != "none" || out["client_secret"] != nil {
		s.t.Fatalf("register: %d %v", res.StatusCode, out)
	}
	return out["client_id"].(string)
}

const verifier = "a-verifier-that-is-long-enough-for-pkce-0123456789"

func askFor(client string, change ...string) url.Values {
	v := url.Values{"response_type": {"code"}, "client_id": {client}, "redirect_uri": {back}, "state": {"st"}, "scope": {Scope},
		"code_challenge": {challenge(verifier)}, "code_challenge_method": {"S256"}}
	for i := 0; i < len(change); i += 2 {
		v.Set(change[i], change[i+1])
		if change[i+1] == "" {
			v.Del(change[i])
		}
	}
	return v
}

// signIn walks the browser through Google and back, to wherever the callback sends it or to an error page.
func (s *site) signIn(path, account string) (int, string, string) {
	s.t.Helper()
	code, to, body := s.get(path)
	if code != 302 {
		return code, to, body
	}
	if _, to, body = s.get(to + "&account=" + account); to == "" {
		s.t.Fatalf("the provider refused: %s", body)
	}
	return s.get(to)
}

var hidden = regexp.MustCompile(`name="([a-z_]+)" value="([^"]*)"`)

// approval is the form on the approval page.
func (s *site) approval(q url.Values, account string) url.Values {
	s.t.Helper()
	path := authorizePath + "?" + q.Encode()
	code, _, body := s.get(path)
	if code == 302 {
		var to string
		if code, to, body = s.signIn(path, account); code != 302 {
			s.t.Fatalf("sign-in: %d %s", code, body)
		}
		code, _, body = s.get(to)
	}
	if code != 200 || !strings.Contains(body, "Test app") || !strings.Contains(body, "<strong>"+s.google.People[account].Email) {
		s.t.Fatalf("approval page: %d %s", code, body)
	}
	if !strings.Contains(body, "learns your email address") {
		s.t.Error("the page doesn't say that the app gets the email")
	}
	form := url.Values{}
	for _, m := range hidden.FindAllStringSubmatch(body, -1) {
		if m[1] != "answer" {
			form.Set(m[1], strings.ReplaceAll(strings.ReplaceAll(m[2], "&amp;", "&"), "&#43;", "+"))
		}
	}
	form.Set("answer", "approve")
	return form
}

// code approves and returns the authorization code.
func (s *site) code(client, account string) string {
	s.t.Helper()
	code, _, head := s.post(authorizePath, s.approval(askFor(client), account))
	to, _ := url.Parse(head.Get("Location"))
	if code != 303 || !strings.HasPrefix(to.String(), back+"?") || to.Query().Get("state") != "st" || to.Query().Get("iss") != s.url {
		s.t.Fatalf("approve: %d %s", code, to)
	}
	return to.Query().Get("code")
}

func trade(client, code string) url.Values {
	return url.Values{"grant_type": {"authorization_code"}, "client_id": {client}, "code": {code}, "redirect_uri": {back}, "code_verifier": {verifier}}
}

func refreshForm(client string, tokens map[string]any) url.Values {
	return url.Values{"grant_type": {"refresh_token"}, "client_id": {client}, "refresh_token": {tokens["refresh_token"].(string)}}
}

// tokens signs account in to a new app.
func (s *site) tokens(account string) (string, map[string]any) {
	s.t.Helper()
	client := s.register("http://localhost/callback")
	code, out, _ := s.post("/oauth/token", trade(client, s.code(client, account)))
	if code != 200 {
		s.t.Fatalf("token: %d %v", code, out)
	}
	return client, out
}

func (s *site) refresh(client string, tokens map[string]any, want int) map[string]any {
	s.t.Helper()
	code, out, _ := s.post("/oauth/token", refreshForm(client, tokens))
	if code != want {
		s.t.Fatalf("refresh: %d %v, want %d", code, out, want)
	}
	return out
}

// who is whose access token it is, "" for nobody.
func (s *site) who(tokens map[string]any) string {
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Authorization", "Bearer "+tokens["access_token"].(string))
	p, _ := s.auth.Bearer(r)
	return p.Email
}

func TestSignInApproveAndRefresh(t *testing.T) {
	s := newSite(t)
	client, tokens := s.tokens("alice")
	if s.who(tokens) != "alice@example.com" || tokens["expires_in"] != 1800.0 || tokens["token_type"] != "Bearer" {
		t.Fatalf("%v is %q's", tokens, s.who(tokens))
	}
	s.restart() // nobody is signed out
	if s.who(tokens) != "alice@example.com" {
		t.Error("the restart lost the access token")
	}
	next := s.refresh(client, tokens, 200) // without resource
	if s.who(next) != "alice@example.com" || next["refresh_token"] == tokens["refresh_token"] {
		t.Errorf("refreshed: %v", next)
	}
	form := refreshForm(client, next)
	form.Set("resource", s.url+"/mcp")
	code, next, _ := s.post("/oauth/token", form)
	if code != 200 {
		t.Errorf("with resource: %d %v", code, next)
	}
	form = refreshForm(client, next)
	form.Set("resource", "https://elsewhere.example/mcp")
	if code, out, _ := s.post("/oauth/token", form); code != 400 || out["error"] != "invalid_target" {
		t.Errorf("another resource: %d %v", code, out)
	}
	s.later(accessLife + time.Second)
	if s.who(next) != "" {
		t.Error("the access token never ends")
	}
	s.later(refreshLife)
	s.refresh(client, next, 400)
}

func TestNothingIsStoredInTheClear(t *testing.T) {
	s := newSite(t)
	_, tokens := s.tokens("alice")
	var dump strings.Builder
	for _, q := range []string{`SELECT hash || grant_id FROM auth_tokens`, `SELECT hash || challenge FROM auth_codes`, `SELECT hash FROM auth_sessions`, `SELECT CAST(google_token AS TEXT) FROM auth_people`} {
		rows, err := s.store.DB().Query(q)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var v string
			rows.Scan(&v)
			dump.WriteString(v)
		}
		rows.Close()
	}
	for _, k := range []string{"access_token", "refresh_token"} {
		if strings.Contains(dump.String(), tokens[k].(string)) {
			t.Errorf("%s is in the database", k)
		}
	}
	if strings.Contains(dump.String(), "fake-") {
		t.Error("Google's token is in the database unencrypted")
	}
}

func TestAReusedRefreshTokenEndsTheSignIn(t *testing.T) {
	s := newSite(t)
	client, first := s.tokens("alice")
	second := s.refresh(client, first, 200)
	again := s.refresh(client, first, 200) // at once: a lost answer, or two processes at the same time
	if s.who(second) == "" || s.who(again) == "" {
		t.Error("a retry signed someone out")
	}
	s.later(refreshAgain - 5*time.Second)
	s.refresh(client, first, 200) // a program's last try
	s.later(7 * time.Second)
	if out := s.refresh(client, first, 400); out["error"] != "invalid_grant" {
		t.Errorf("%v", out)
	}
	if s.who(second) != "" || s.who(again) != "" {
		t.Error("the access tokens still work")
	}
	s.refresh(client, second, 400)
}

// Browsers leave the default port out of Origin, so an address with it written out must mean the same.
func TestTheDefaultPortInPublicURL(t *testing.T) {
	for in, want := range map[string]string{"https://reviews.example.com:443": "https://reviews.example.com", "http://localhost:80/": "http://localhost",
		"https://reviews.example.com:8443": "https://reviews.example.com:8443"} {
		if got, err := origin(in); got != want || err != nil {
			t.Errorf("%s: %q %v", in, got, err)
		}
	}
}

func TestRefreshesAtOnce(t *testing.T) {
	s := newSite(t)
	client, tokens := s.tokens("alice")
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if code, out, _ := s.post("/oauth/token", refreshForm(client, tokens)); code != 200 {
				t.Errorf("%d %v", code, out)
			}
		})
	}
	wg.Wait()
}

func TestACodeWorksOnce(t *testing.T) {
	s := newSite(t)
	client := s.register("http://localhost/callback")
	code := s.code(client, "alice")
	for name, change := range map[string][2]string{"verifier": {"code_verifier", strings.Repeat("x", 50)}, "no verifier": {"code_verifier", ""},
		"redirect": {"redirect_uri", "http://localhost:9999/callback"}, "client": {"client_id", s.register("http://localhost/callback", "http://localhost/b")}} {
		form := trade(client, code)
		form.Set(change[0], change[1])
		if got, out, _ := s.post("/oauth/token", form); got != 400 || out["error"] != "invalid_grant" {
			t.Errorf("wrong %s: %d %v", name, got, out)
		}
	}
	got, tokens, _ := s.post("/oauth/token", trade(client, code))
	if got != 200 {
		t.Fatalf("%d %v", got, tokens)
	}
	if got, out, _ := s.post("/oauth/token", trade(client, code)); got != 400 || out["error"] != "invalid_grant" {
		t.Errorf("replayed: %d %v", got, out)
	}
	if s.who(tokens) != "" {
		t.Error("the replay left the first tokens working")
	}
	code = s.code(client, "alice")
	s.later(codeLife + time.Second)
	if got, _, _ := s.post("/oauth/token", trade(client, code)); got != 400 {
		t.Errorf("an old code: %d", got)
	}
}

func TestWhoGetsIn(t *testing.T) {
	s := newSite(t)
	for account, want := range map[string]int{"alice": 302, "outsider": 403, "private": 403, "unverified": 403} {
		s.newBrowser()
		if code, _, body := s.signIn(loginPath+"?next=/api/sets", account); code != want {
			t.Errorf("%s: %d %s", account, code, body)
		}
		_, err := s.auth.Session(s.request())
		if (err == nil) != (want == 302) {
			t.Errorf("%s: session %v", account, err)
		}
	}
	for _, domain := range []string{"", " ", "@"} {
		s.config.Domain = domain
		s.restart()
		s.newBrowser()
		if code, _, body := s.signIn(loginPath+"?next=/api/sets", "alice"); code != 403 {
			t.Errorf("domain %q: %d %s", domain, code, body)
		}
	}
}

// request carries the browser's cookies.
func (s *site) request() *http.Request {
	r := httptest.NewRequest("GET", "/", nil)
	u, _ := url.Parse(s.url)
	for _, c := range s.browser.Jar.Cookies(u) {
		r.AddCookie(c)
	}
	return r
}

func TestEveryClaimIsChecked(t *testing.T) {
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	s := newSite(t)
	set := func(k string, v any) func(h, c map[string]any) { return func(h, c map[string]any) { c[k] = v } }
	for name, tamper := range map[string]func(h, c map[string]any){
		"issuer": set("iss", "https://evil.example"), "audience": set("aud", "another"), "two audiences": set("aud", []string{"client", "another"}),
		"authorized party": set("azp", "another"), "expired": set("exp", time.Now().Add(-2*time.Minute).Unix()), "no expiry": set("exp", 0),
		"from the future": set("iat", time.Now().Add(time.Hour).Unix()), "nonce": set("nonce", "another"), "no nonce": set("nonce", ""),
		"no subject": set("sub", ""), "unverified": set("email_verified", false), "verified as text": set("email_verified", "true"),
		"verified missing": func(h, c map[string]any) { delete(c, "email_verified") },
		"hosted domain":    set("hd", "elsewhere.example"), "no hosted domain": func(h, c map[string]any) { delete(c, "hd") },
		"another address": set("email", "alice@elsewhere.example"), "a longer domain": set("email", "alice@evil-example.com"),
		"a subdomain": set("email", "alice@a.example.com"), "two ats": set("email", "alice@example.com@evil.example"),
		"no algorithm": func(h, c map[string]any) { h["alg"] = "none" }, "another algorithm": func(h, c map[string]any) { h["alg"] = "HS256" },
		"unknown key": func(h, c map[string]any) { h["kid"] = "k9" }, "critical": func(h, c map[string]any) { h["crit"] = []string{"x"} },
	} {
		s.google.Do(func() { s.google.Tamper = tamper })
		s.newBrowser()
		code, _, _ := s.signIn(loginPath+"?next=/api/sets", "alice")
		if _, err := s.auth.Session(s.request()); code < 400 || err == nil {
			t.Errorf("%s: %d, session %v", name, code, err)
		}
	}
	s.google.Do(func() { s.google.Tamper, s.google.SignWith = nil, other })
	s.newBrowser()
	if code, _, _ := s.signIn(loginPath+"?next=/api/sets", "alice"); code < 400 {
		t.Errorf("another key: %d", code)
	}
	s.google.Do(func() { s.google.SignWith = nil })
	s.newBrowser()
	if code, _, body := s.signIn(loginPath+"?next=/api/sets", "alice"); code != 302 {
		t.Errorf("untouched: %d %s", code, body)
	}
}

func TestTheCallbackBelongsToOneBrowser(t *testing.T) {
	s := newSite(t)
	_, to, _ := s.get(loginPath + "?next=/api/sets")
	_, callback, _ := s.get(to + "&account=alice")
	mine := s.browser
	s.newBrowser() // someone else is sent the link: they must not end up signed in as alice
	if code, _, _ := s.get(callback); code != 400 {
		t.Errorf("another browser: %d", code)
	}
	s.browser = mine
	if code, _, _ := s.get(strings.Replace(callback, "state=", "state=x", 1)); code != 400 {
		t.Errorf("another state: %d", code)
	}
	if code, _, _ := s.get(callback); code != 400 { // the cookie works once
		t.Errorf("after a failure: %d", code)
	}
	_, to, _ = s.get(loginPath + "?next=/api/sets")
	s.later(signInLife + time.Second)
	_, callback, _ = s.get(to + "&account=alice")
	if code, _, _ := s.get(callback); code != 400 {
		t.Errorf("too late: %d", code)
	}
}

func TestSignInReturnsOnlyHere(t *testing.T) {
	s := newSite(t)
	for _, next := range []string{"", "https://evil.example", "//evil.example", "/\\evil.example", "/", "/administrator", "//admin", "/auth/google/login", "/oauth/authorize", "/api/sets\\@evil", "javascript:alert(1)", "/api/sets?" + strings.Repeat("a", 3000)} {
		if code, _, _ := s.get(loginPath + "?next=" + url.QueryEscape(next)); code != 400 {
			t.Errorf("%.40q: %d", next, code)
		}
	}
	for _, next := range []string{"/admin", "/admin?x=1", "/admin/nag-plan", "/api/sets/ABC-123?format=md", "/api/prs/acme/web/17/review"} {
		s.newBrowser()
		if code, to, _ := s.signIn(loginPath+"?next="+url.QueryEscape(next), "alice"); code != 302 || to != next {
			t.Errorf("%q: %d, back at %q", next, code, to)
		}
	}
}

func TestRedirects(t *testing.T) {
	s := newSite(t)
	client := s.register("http://localhost/callback", "http://127.0.0.1:7000/cb?x=1", "https://app.example/cb")
	for to, ok := range map[string]bool{
		"http://localhost:3118/callback": true, "http://localhost/callback": true, "http://127.0.0.1:9/cb?x=1": true, "https://app.example/cb": true,
		"https://app.example:444/cb": false, "https://app.example/cb/": false, "https://app.example/CB": false, "https://app.example/cb?x=1": false,
		"https://app.example.evil.example/cb": false, "https://app.example@evil.example/cb": false, "https://evil.example/cb": false, "http://app.example/cb": false,
		"http://localhost:3118/other": false, "http://localhost:3118/callback?x=1": false, "http://localhost:3118/callback#f": false, "http://localhost:3118/callback/../x": false,
		"http://localhost.evil.example/callback": false, "http://localhost:1@evil.example/callback": false, "http://127.0.0.1/callback": false, "https://localhost/callback": false,
		"http://localhost:3118\\@evil.example/callback": false, "": false,
	} {
		code, loc, body := s.get(authorizePath + "?" + askFor(client, "redirect_uri", to).Encode())
		if sent := code == 302 && strings.HasPrefix(loc, s.google.URL); sent != ok || (!ok && (code != 400 || loc != "")) {
			t.Errorf("%q: %d to %q %.80s, want %v", to, code, loc, body, ok)
		}
	}
	for _, bad := range []string{"http://app.example/cb", "javascript:alert(1)", "myapp://cb", "https://a.example/cb#f", "https://u:p@a.example/cb", "/cb", "", "https://a.example/ cb", "http://10.0.0.1/cb"} {
		raw, _ := json.Marshal(map[string]any{"redirect_uris": []string{bad}})
		res, err := http.Post(s.url+"/oauth/register", "application/json", strings.NewReader(string(raw)))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 400 {
			t.Errorf("registered %q: %d", bad, res.StatusCode)
		}
	}
	forged := client[:len(client)-3] + "AAA"
	if code, _, _ := s.get(authorizePath + "?" + askFor(forged).Encode()); code != 400 {
		t.Errorf("a forged client id: %d", code)
	}
}

func TestBadRequestsGoBackToTheApp(t *testing.T) {
	s := newSite(t)
	client := s.register("http://localhost/callback")
	for name, c := range map[string]struct{ key, value, want string }{
		"no PKCE": {"code_challenge", "", "invalid_request"}, "plain PKCE": {"code_challenge_method", "plain", "invalid_request"},
		"no method": {"code_challenge_method", "", "invalid_request"}, "implicit": {"response_type", "token", "unsupported_response_type"},
		"another resource": {"resource", "https://elsewhere.example/mcp", "invalid_target"},
	} {
		code, loc, _ := s.get(authorizePath + "?" + askFor(client, c.key, c.value).Encode())
		u, _ := url.Parse(loc)
		if code != 303 || !strings.HasPrefix(loc, back) || u.Query().Get("error") != c.want || u.Query().Get("state") != "st" {
			t.Errorf("%s: %d %s", name, code, loc)
		}
	}
}

func TestOnlyTheShownPageApproves(t *testing.T) {
	s := newSite(t)
	client := s.register("http://localhost/callback", "https://app.example/cb")
	form := s.approval(askFor(client), "alice")
	for _, c := range []struct{ key, value string }{{"form", ""}, {"form", "x"}, {"redirect_uri", "https://app.example/cb"}, {"code_challenge", challenge("another")}, {"state", "x"},
		{"client_id", s.register("http://localhost/callback")}} {
		bad := url.Values{}
		for k, v := range form {
			bad[k] = v
		}
		bad.Set(c.key, c.value)
		if code, _, head := s.post(authorizePath, bad); code != 403 && code != 303 || strings.Contains(head.Get("Location"), "code=") {
			t.Errorf("%s=%.20s: %d %s", c.key, c.value, code, head.Get("Location"))
		}
	}
	mine := s.browser
	s.newBrowser()
	s.signIn(loginPath+"?next=/api/sets", "bob")
	if code, _, _ := s.post(authorizePath, form); code != 403 {
		t.Errorf("bob's browser with alice's page: %d", code)
	}
	s.browser = mine
	form.Set("answer", "deny")
	if _, _, head := s.post(authorizePath, form); !strings.Contains(head.Get("Location"), "error=access_denied") {
		t.Errorf("cancel: %s", head.Get("Location"))
	}
	res, err := s.browser.Get(s.url + authorizePath + "?" + askFor(client).Encode())
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.Header.Get("X-Frame-Options") != "DENY" || !strings.Contains(res.Header.Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Errorf("the page can be framed: %v", res.Header)
	}
}

func TestAnAppsNameIsOnlyText(t *testing.T) {
	for in, want := range map[string]string{"": "an app without a name", " ‮​ ": "an app without a name", "Claude‮edoC\n": "ClaudeedoC", strings.Repeat("a", 99): strings.Repeat("a", 60)} {
		if got := cleanName(in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}

// Every refresh asks Google whether the account is still there.
func TestARefreshAsksGoogle(t *testing.T) {
	s := newSite(t)
	client, tokens := s.tokens("alice")
	_, laptop := s.tokens("alice")
	asked := s.google.Asked
	tokens = s.refresh(client, tokens, 200)
	if s.google.Asked != asked+1 {
		t.Errorf("asked %d times", s.google.Asked-asked)
	}
	// Google is down: yesterday's yes stands for a day, then the app is told to try later, not to sign in again.
	s.google.Do(func() { s.google.Down = true })
	s.later(confirmGrace - time.Hour)
	tokens = s.refresh(client, tokens, 200)
	s.later(2 * time.Hour)
	if out := s.refresh(client, tokens, 503); out["error"] != "temporarily_unavailable" {
		t.Errorf("%v", out)
	}
	s.google.Do(func() { s.google.Down = false })
	s.later(failPause)
	tokens = s.refresh(client, tokens, 200)
	// The account moves to another domain, or is closed.
	s.google.Do(func() { s.google.People["alice"].Hosted = "elsewhere.example" })
	s.refresh(client, tokens, 400)
	if s.who(tokens) != "" || s.who(laptop) != "" {
		t.Error("tokens outlive the account")
	}
	if _, err := s.auth.Session(s.request()); err == nil {
		t.Error("the browser session outlives the account")
	}
	s.google.Do(func() { s.google.People["alice"].Hosted = "example.com" })
	client, tokens = s.tokens("alice") // back again
	s.google.Do(func() { s.google.People["alice"].Closed = true })
	s.refresh(client, tokens, 400)
}

func TestRefreshWithoutATokenFromGoogle(t *testing.T) {
	s := newSite(t)
	s.google.Do(func() { s.google.NoToken = true })
	client, tokens := s.tokens("alice")
	tokens = s.refresh(client, tokens, 200)
	s.later(confirmGrace + time.Minute)
	if out := s.refresh(client, tokens, 400); out["error"] != "invalid_grant" { // signs in again, rather than never being checked
		t.Errorf("%v", out)
	}
}

func TestTheDomainSettingCountsAtOnce(t *testing.T) {
	s := newSite(t)
	client, tokens := s.tokens("alice")
	s.config.Domain = "other.example"
	s.restart()
	if s.who(tokens) != "" {
		t.Error("the access token outlives the domain setting")
	}
	s.refresh(client, tokens, 400)
}

func TestRevoke(t *testing.T) {
	s := newSite(t)
	client, tokens := s.tokens("alice")
	_, other := s.tokens("alice")
	for _, form := range []url.Values{{"token": {"nope"}, "client_id": {client}}, {"token": {tokens["refresh_token"].(string)}, "client_id": {"nope"}}} {
		if code, _, _ := s.post("/oauth/revoke", form); code != 200 || s.who(tokens) == "" {
			t.Errorf("%v: %d", form, code)
		}
	}
	s.post("/oauth/revoke", url.Values{"token": {tokens["refresh_token"].(string)}, "client_id": {client}})
	if s.who(tokens) != "" || s.who(other) == "" {
		t.Error("want this app signed out, and only this one")
	}
}

func TestMetadata(t *testing.T) {
	s := newSite(t)
	for _, p := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-authorization-server"} {
		code, _, body := s.get(p)
		var doc map[string]any
		if json.Unmarshal([]byte(body), &doc) != nil || code != 200 {
			t.Fatalf("%s: %d %s", p, code, body)
		}
		if strings.Contains(p, "protected") {
			if doc["resource"] != s.url+"/mcp" || fmt.Sprint(doc["authorization_servers"]) != "["+s.url+"]" {
				t.Errorf("%s: %v", p, doc)
			}
		} else if doc["issuer"] != s.url || fmt.Sprint(doc["code_challenge_methods_supported"]) != "[S256]" || doc["registration_endpoint"] == nil {
			t.Errorf("%s: %v", p, doc)
		}
	}
	if code, _, _ := s.get("/.well-known/openid-configuration"); code != 404 { // the dashboard's page would confuse a client
		t.Errorf("openid-configuration: %d", code)
	}
}

func TestPruneKeepsWhatWorks(t *testing.T) {
	s := newSite(t)
	client, tokens := s.tokens("alice")
	s.later(25 * time.Hour)
	tokens = s.refresh(client, tokens, 200)
	s.later(2 * time.Hour)
	tokens = s.refresh(client, tokens, 200)
	if s.who(tokens) == "" {
		t.Error("pruning ended a sign-in")
	}
	s.later(refreshLife + 48*time.Hour)
	if err := s.store.PruneAuth(s.now()); err != nil {
		t.Fatal(err)
	}
	var left int
	s.store.DB().QueryRow(`SELECT (SELECT COUNT(*) FROM auth_tokens) + (SELECT COUNT(*) FROM auth_grants) + (SELECT COUNT(*) FROM auth_codes) + (SELECT COUNT(*) FROM auth_sessions)`).Scan(&left)
	if left != 0 {
		t.Errorf("%d rows are left", left)
	}
}

func TestOff(t *testing.T) {
	good := Config{ClientID: "a", ClientSecret: "b", PublicURL: "https://reviews.example.com/"}
	if why := good.Off(); why != "" {
		t.Errorf("%q", why)
	}
	for _, change := range []func(*Config){func(c *Config) { c.ClientID = " " }, func(c *Config) { c.ClientSecret = "" }, func(c *Config) { c.PublicURL = "" },
		func(c *Config) { c.PublicURL = "http://reviews.example.com" }, func(c *Config) { c.PublicURL = "https://example.com/reviews" },
		func(c *Config) { c.PublicURL = "reviews.example.com" }, func(c *Config) { c.Issuer = "http://issuer.example" }} {
		c := good
		change(&c)
		if c.Off() == "" {
			t.Errorf("%+v is on", c)
		}
	}
}

// Google's yes isn't enough: the site says who may come in, at the sign-in, on every request and at every refresh.
func TestTheSitesWordCountsAtOnce(t *testing.T) {
	s := newSite(t)
	in, fail := map[string]bool{"alice@example.com": true}, error(nil)
	s.config.Allowed = func(email string) (bool, error) { return in[email], fail }
	s.restart()
	if code, _, body := s.signIn(loginPath+"?next=/api/sets", "bob"); code != 403 || !strings.Contains(body, "bob@example.com") {
		t.Errorf("bob: %d %s", code, body)
	}
	if _, err := s.auth.Session(s.request()); err == nil {
		t.Error("bob has a session")
	}
	s.newBrowser()
	for _, account := range []string{"outsider", "private"} { // not of the domain: the admins never hear of them
		s.signIn(loginPath+"?next=/api/sets", account)
		s.newBrowser()
	}
	if asked, err := s.store.SignInRequests(); err != nil || len(asked) != 1 || asked[0].Email != "bob@example.com" {
		t.Errorf("waiting: %v %v", asked, err)
	}

	client, tokens := s.tokens("alice")
	if s.who(tokens) != "alice@example.com" {
		t.Fatal("alice is out")
	}
	// A database that can't answer says neither yes nor no, and ends nothing.
	fail = errors.New("busy")
	r := s.request()
	r.Header.Set("Authorization", "Bearer "+tokens["access_token"].(string))
	if _, err := s.auth.Bearer(r); err == nil || errors.Is(err, ErrNobody) {
		t.Errorf("a token nobody could check: %v", err)
	}
	s.refresh(client, tokens, 503)
	fail = nil
	if s.who(tokens) != "alice@example.com" {
		t.Error("a failed check ended the sign-in")
	}
	in["alice@example.com"] = false
	if s.who(tokens) != "" {
		t.Error("the access token outlives the site's yes")
	}
	s.refresh(client, tokens, 400)
}
