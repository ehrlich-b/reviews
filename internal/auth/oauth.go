package auth

import (
	"crypto/hmac"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ehrlich-b/reviews/internal/db"
)

// The authorization server of the MCP endpoint: OAuth 2.1 for public clients, with PKCE S256, dynamic client registration
// (RFC 7591) and the metadata documents MCP clients look for (RFC 9728, RFC 8414).

const (
	accessPrefix  = "rva_"
	refreshPrefix = "rvr_"
	clientPrefix  = "c1."
	maxForm       = 16 << 10
)

// client is a registered app. Its id holds these fields and a signature, so registering stores nothing: anyone may do it,
// and there is no table to fill up.
type client struct {
	Name      string   `json:"n"`
	Redirects []string `json:"r"`
}

func (a *Auth) clientID(c client) string {
	raw, _ := json.Marshal(c)
	body := base64.RawURLEncoding.EncodeToString(raw)
	return clientPrefix + body + "." + sign(a.clientKey, body)
}

func (a *Auth) client(id string) (client, bool) {
	var c client
	body, sig, ok := strings.Cut(strings.TrimPrefix(id, clientPrefix), ".")
	if !ok || !strings.HasPrefix(id, clientPrefix) || !hmac.Equal([]byte(sig), []byte(sign(a.clientKey, body))) {
		return c, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	return c, err == nil && json.Unmarshal(raw, &c) == nil
}

// allows says whether the app registered that address. It must be the same string, but a program on the person's own
// machine listens on whatever port is free (RFC 8252).
func (c client) allows(redirect string) bool {
	if !redirectOK(redirect) {
		return false
	}
	for _, r := range c.Redirects {
		if r == redirect || (portless(r) != "" && portless(r) == portless(redirect)) {
			return true
		}
	}
	return false
}

// portless is a loopback address without its port, "" for any other.
func portless(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || !loopback(u.Hostname()) {
		return ""
	}
	rest := strings.TrimPrefix(raw, "http://"+u.Host)
	return "http://" + strings.ToLower(u.Hostname()) + "\x00" + rest
}

var plainHost = regexp.MustCompile(`^[A-Za-z0-9.:\[\]-]+$`)

// redirectOK is an address a code may be sent to: https, or http on the person's own machine.
func redirectOK(raw string) bool {
	if len(raw) > 500 || strings.ContainsAny(raw, "\\#") || strings.ContainsFunc(raw, func(r rune) bool { return r <= ' ' || r >= 0x7f }) {
		return false
	}
	u, err := url.Parse(raw)
	// Parsing decodes %XX in a host. The approval page shows the host, so it must be plain: xn-- for other alphabets.
	return err == nil && u.Opaque == "" && u.Hostname() != "" && plainHost.MatchString(u.Host) && secureURL(raw)
}

func (a *Auth) handleResource(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"resource":                 a.base + MCPPath,
		"authorization_servers":    []string{a.base},
		"scopes_supported":         []string{Scope},
		"bearer_methods_supported": []string{"header"},
		"resource_name":            "Reviews",
	})
}

func (a *Auth) handleServer(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                         a.base,
		"authorization_endpoint":                         a.base + authorizePath,
		"token_endpoint":                                 a.base + "/oauth/token",
		"registration_endpoint":                          a.base + "/oauth/register",
		"revocation_endpoint":                            a.base + "/oauth/revoke",
		"response_types_supported":                       []string{"code"},
		"response_modes_supported":                       []string{"query"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          []string{"none"},
		"revocation_endpoint_auth_methods_supported":     []string{"none"},
		"scopes_supported":                               []string{Scope},
		"authorization_response_iss_parameter_supported": true,
	})
}

// handleRegister registers an app. Every app is a public one: whatever way to authenticate it asks for, it gets none.
func (a *Auth) handleRegister(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Redirects []string `json:"redirect_uris"`
		Name      string   `json:"client_name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxForm)).Decode(&in); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "the body is not a JSON object of client metadata")
		return
	}
	total := 0
	for _, u := range in.Redirects {
		total += len(u)
		if !redirectOK(u) {
			oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", "a redirect_uri must be https, or http on localhost, without a fragment")
			return
		}
	}
	if len(in.Redirects) == 0 || len(in.Redirects) > 10 || total > 800 {
		oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", "want 1 to 10 redirect_uris, 800 characters together")
		return
	}
	c := client{Name: cleanName(in.Name), Redirects: in.Redirects}
	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id":                  a.clientID(c),
		"client_id_issued_at":        a.now().Unix(),
		"client_name":                c.Name,
		"redirect_uris":              c.Redirects,
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
		"scope":                      Scope,
	})
}

// cleanName is an app's name as the approval page shows it: one short line, without characters that hide or reorder text.
func cleanName(s string) string {
	var b strings.Builder
	n := 0
	for _, r := range strings.TrimSpace(s) {
		if n == 60 {
			break
		}
		if r == utf8.RuneError || (!unicode.IsPrint(r) && r != ' ') {
			continue
		}
		b.WriteRune(r)
		n++
	}
	if strings.TrimSpace(b.String()) == "" {
		return "an app without a name"
	}
	return b.String()
}

// ask is an app's request for approval.
type ask struct {
	ClientID, Redirect, Challenge, State, Resource string
	client                                         client
}

var challengeRe = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

// readAsk checks an authorization request. Until the app and its address are known to belong together, an error is shown to
// the person and goes nowhere; after that it goes back to an app on the person's own machine. ok is false when an answer was written.
func (a *Auth) readAsk(w http.ResponseWriter, r *http.Request, v url.Values) (ask, bool) {
	q := ask{ClientID: v.Get("client_id"), Redirect: v.Get("redirect_uri"), Challenge: v.Get("code_challenge"), State: v.Get("state"), Resource: v.Get("resource")}
	var known bool
	if q.client, known = a.client(q.ClientID); !known || len(v["client_id"]) != 1 {
		a.page(w, http.StatusBadRequest, "This app isn't registered here", "Sign out of this site in the app, or remove it there and add it again, then sign in.")
		return q, false
	}
	if len(v["redirect_uri"]) != 1 || !q.client.allows(q.Redirect) {
		log.Printf("sign-in: %q asked to send a code to an address it didn't register", q.client.Name)
		a.page(w, http.StatusBadRequest, "The app's return address is wrong", "It isn't one the app registered, so nothing was sent to it.")
		return q, false
	}
	fail := func(code, why string) (ask, bool) {
		// Anyone can register any https address, so without a click this site sends nobody there.
		if u, err := url.Parse(q.Redirect); err != nil || !loopback(u.Hostname()) {
			a.page(w, http.StatusBadRequest, "The app's request can't be used", "It said: "+why+".")
			return q, false
		}
		a.answerApp(w, r, q, url.Values{"error": {code}, "error_description": {why}})
		return q, false
	}
	for _, k := range []string{"response_type", "code_challenge", "code_challenge_method", "state", "resource", "scope"} {
		if len(v[k]) > 1 {
			return fail("invalid_request", k+" is there twice")
		}
	}
	switch {
	case v.Get("response_type") != "code":
		return fail("unsupported_response_type", "response_type must be code")
	case v.Get("code_challenge_method") != "S256" || !challengeRe.MatchString(q.Challenge):
		return fail("invalid_request", "a code_challenge with code_challenge_method S256 is required")
	case !a.resourceOK(q.Resource):
		return fail("invalid_target", "resource must be "+a.base+MCPPath)
	}
	return q, true
}

// resourceOK accepts this service's names, and none: some clients leave resource out, at the sign-in or at a refresh, and a
// token here is for this service whatever they say.
func (a *Auth) resourceOK(res string) bool {
	res = strings.TrimSuffix(res, "/")
	return res == "" || strings.EqualFold(res, a.base) || res == a.base+MCPPath
}

// answerApp sends the browser back to the app.
func (a *Auth) answerApp(w http.ResponseWriter, r *http.Request, q ask, v url.Values) {
	if q.State != "" {
		v.Set("state", q.State)
	}
	v.Set("iss", a.base)
	sep := "?"
	if strings.Contains(q.Redirect, "?") {
		sep = "&"
	}
	noStore(w)
	http.Redirect(w, r, q.Redirect+sep+v.Encode(), http.StatusSeeOther)
}

// handleAuthorize shows the approval page, after a sign-in when the browser has none. Nothing is ever approved without it.
func (a *Auth) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	q, ok := a.readAsk(w, r, r.URL.Query())
	if !ok {
		return
	}
	p, err := a.Session(r)
	if errors.Is(err, ErrNobody) {
		a.startSignIn(w, r, r.URL.RequestURI())
		return
	}
	if err != nil {
		log.Printf("sign-in: %v", err)
		a.page(w, http.StatusInternalServerError, "Something went wrong", "Try again in a minute.")
		return
	}
	where := "an app on this computer"
	if u, err := url.Parse(q.Redirect); err == nil && !loopback(u.Hostname()) {
		where = u.Host
	}
	a.render(w, http.StatusOK, approvePage, map[string]any{"Ask": q, "Name": q.client.Name, "Email": p.Email, "Where": where,
		"Form": a.formToken(r, q), "Other": loginPath + "?next=" + url.QueryEscape(r.URL.RequestURI())})
}

// formToken ties an approval to the browser's session and to exactly what its page showed.
func (a *Auth) formToken(r *http.Request, q ask) string {
	session := ""
	if c, err := r.Cookie(a.cookieName("session")); err == nil {
		session = c.Value
	}
	return sign(a.formKey, session, q.ClientID, q.Redirect, q.Challenge, q.State, q.Resource)
}

// handleApprove takes the page's answer.
func (a *Auth) handleApprove(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxForm)
	if err := r.ParseForm(); err != nil {
		a.page(w, http.StatusBadRequest, "That form can't be read", "Start again from the app.")
		return
	}
	q, ok := a.readAsk(w, r, r.PostForm)
	if !ok {
		return
	}
	p, err := a.Session(r)
	if err != nil || subtle.ConstantTimeCompare([]byte(r.PostForm.Get("form")), []byte(a.formToken(r, q))) != 1 {
		a.page(w, http.StatusForbidden, "That page is out of date", "Start again from the app.")
		return
	}
	if r.PostForm.Get("answer") != "approve" {
		a.answerApp(w, r, q, url.Values{"error": {"access_denied"}, "error_description": {"the person said no"}})
		return
	}
	code, now := random(), a.now()
	g := db.AuthGrant{ID: random(), Sub: p.Sub, ClientHash: hash(q.ClientID), ClientName: q.client.Name}
	if err := a.store.AddGrant(g, hash(code), q.Redirect, q.Challenge, now, now.Add(codeLife)); err != nil {
		log.Printf("sign-in: %v", err)
		a.answerApp(w, r, q, url.Values{"error": {"server_error"}})
		return
	}
	log.Printf("sign-in: %q approved %q", p.Email, q.client.Name)
	a.answerApp(w, r, q, url.Values{"code": {code}})
}

// handleToken trades a code or a refresh token for new tokens.
func (a *Auth) handleToken(w http.ResponseWriter, r *http.Request) {
	form, ok := readForm(w, r)
	if !ok {
		return
	}
	if _, known := a.client(form.Get("client_id")); !known {
		oauthError(w, http.StatusUnauthorized, "invalid_client", "this client_id was not registered here")
		return
	}
	if !a.resourceOK(form.Get("resource")) {
		oauthError(w, http.StatusBadRequest, "invalid_target", "resource must be "+a.base+MCPPath)
		return
	}
	a.prune()
	switch form.Get("grant_type") {
	case "authorization_code":
		a.tradeCode(w, r, form)
	case "refresh_token":
		a.tradeRefresh(w, r, form)
	default:
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type", "grant_type is authorization_code or refresh_token")
	}
}

func readForm(w http.ResponseWriter, r *http.Request) (url.Values, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, maxForm)
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "the body is not a form")
		return nil, false
	}
	for k, v := range r.PostForm {
		if len(v) > 1 {
			oauthError(w, http.StatusBadRequest, "invalid_request", "a parameter is there twice: "+cleanName(k))
			return nil, false
		}
	}
	return r.PostForm, true
}

func (a *Auth) tradeCode(w http.ResponseWriter, r *http.Request, form url.Values) {
	bad := func(why string) { oauthError(w, http.StatusBadRequest, "invalid_grant", why) }
	h, now := hash(form.Get("code")), a.now()
	c, err := a.store.Code(h)
	if err != nil {
		a.storeError(w, err, "the code is wrong or has expired")
		return
	}
	if c.Used {
		a.revoke(c.Grant, "its code was used twice")
		bad("the code was used already")
		return
	}
	v := form.Get("code_verifier")
	switch {
	case c.Grant.ClientHash != hash(form.Get("client_id")):
		bad("the code was given to another client")
		return
	case c.RedirectURI != form.Get("redirect_uri"):
		bad("redirect_uri is not the one the code was sent to")
		return
	case len(v) < 43 || len(v) > 128 || subtle.ConstantTimeCompare([]byte(challenge(v)), []byte(c.Challenge)) != 1:
		bad("code_verifier doesn't match the code_challenge")
		return
	}
	p, err := a.store.Person(c.Grant.Sub)
	if err != nil {
		a.storeError(w, err, "the person is gone")
		return
	}
	if !a.checked(w, r, p) {
		return
	}
	pair, answer := a.newPair(random())
	err = a.store.UseCode(h, pair, now)
	if errors.Is(err, db.ErrAuthGone) { // expired, or two requests had the same code and the other one was first
		if again, err := a.store.Code(h); err == nil && again.Used {
			a.revoke(c.Grant, "its code was used twice")
		}
	}
	if err != nil {
		a.storeError(w, err, "the code has expired or was used already")
		return
	}
	answer["email"] = p.Email // so a program can say whose sign-in it got
	writeJSON(w, http.StatusOK, answer)
}

func (a *Auth) tradeRefresh(w http.ResponseWriter, r *http.Request, form url.Values) {
	bad := func(why string) { oauthError(w, http.StatusBadRequest, "invalid_grant", why) }
	h, now := hash(form.Get("refresh_token")), a.now()
	t, err := a.store.Refresh(h)
	if err != nil {
		a.storeError(w, err, "the refresh token is wrong or has expired")
		return
	}
	switch {
	case t.Grant.ClientHash != hash(form.Get("client_id")):
		bad("the refresh token was given to another client")
		return
	case t.Grant.Revoked || !now.Before(t.Expires):
		bad("the sign-in has ended")
		return
	case !t.UsedAt.IsZero() && t.UsedAt.Before(now.Add(-refreshAgain)):
		// Someone else has a copy: which of the two is the thief can't be told, so both are out.
		a.revoke(t.Grant, "a used refresh token came back")
		bad("the refresh token was used already, so the sign-in has ended")
		return
	}
	p, err := a.store.Person(t.Grant.Sub)
	if err != nil {
		a.storeError(w, err, "the person is gone")
		return
	}
	if !a.checked(w, r, p) {
		return
	}
	now = a.now()
	// A retry gets the same next refresh token, so a copied one can't start a chain of its own beside its owner's.
	pair, answer := a.newPair(sign(a.nextKey, form.Get("refresh_token")))
	if err := a.store.UseRefresh(h, pair, now, now.Add(-refreshAgain)); err != nil {
		a.storeError(w, err, "the refresh token was used already or has expired")
		return
	}
	writeJSON(w, http.StatusOK, answer)
}

// checked asks Google about the person before an app gets tokens for them. False when it answered the app instead.
func (a *Auth) checked(w http.ResponseWriter, r *http.Request, p db.AuthPerson) bool {
	err := a.stillGood(r.Context(), p)
	switch {
	case err == nil:
		return true
	case errors.Is(err, errRefused):
		oauthError(w, http.StatusBadRequest, "invalid_grant", "this account can't sign in any more")
	default:
		log.Printf("sign-in: tokens for %q: %v", p.Email, err)
		w.Header().Set("Retry-After", "60")
		oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "the account can't be checked right now")
	}
	return false
}

// newPair makes an access token and, from next, a refresh token: their rows, and the answer that holds them.
func (a *Auth) newPair(next string) (db.AuthPair, map[string]any) {
	access, refresh, now := accessPrefix+random(), refreshPrefix+next, a.now()
	return db.AuthPair{Access: hash(access), Refresh: hash(refresh), AccessExpires: now.Add(accessLife), RefreshExpires: now.Add(refreshLife)},
		map[string]any{"access_token": access, "token_type": "Bearer", "expires_in": int(accessLife.Seconds()), "refresh_token": refresh, "scope": Scope}
}

func (a *Auth) revoke(g db.AuthGrant, why string) {
	log.Printf("sign-in: ended %q's sign-in %.8s: %s", g.ClientName, hash(g.ID), why)
	if err := a.store.RevokeGrant(g.ID, a.now()); err != nil {
		log.Printf("sign-in: %v", err)
	}
}

// handleRevoke signs an app out (RFC 7009). It answers the same whether the token was one or not.
func (a *Auth) handleRevoke(w http.ResponseWriter, r *http.Request) {
	form, ok := readForm(w, r)
	if !ok {
		return
	}
	g, err := a.store.TokenGrant(hash(form.Get("token")))
	if err == nil && g.ClientHash == hash(form.Get("client_id")) {
		a.revoke(g, "the app signed out")
	}
	noStore(w)
	w.WriteHeader(http.StatusOK)
}

func (a *Auth) storeError(w http.ResponseWriter, err error, gone string) {
	if errors.Is(err, db.ErrAuthGone) {
		oauthError(w, http.StatusBadRequest, "invalid_grant", gone)
		return
	}
	log.Printf("sign-in: %v", err)
	oauthError(w, http.StatusInternalServerError, "server_error", "the sign-in can't be read or stored right now")
}

func oauthError(w http.ResponseWriter, code int, name, why string) {
	writeJSON(w, code, map[string]string{"error": name, "error_description": why})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	noStore(w)
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func noStore(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("X-Content-Type-Options", "nosniff")
}

const pageHead = `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Reviews</title><style>
:root{color-scheme:light dark}
body{font:16px/1.5 system-ui,sans-serif;max-width:28rem;margin:12vh auto;padding:0 1rem}
h1{font-size:1.3rem}button{font:inherit;padding:.5rem 1.1rem;margin-right:.5rem;cursor:pointer}.small{font-size:.85rem;opacity:.75}
</style></head><body>`

var messagePage = template.Must(template.New("message").Parse(pageHead + `<h1>{{.Title}}</h1><p>{{.Text}}</p></body></html>`))

var approvePage = template.Must(template.New("approve").Parse(pageHead + `<h1>Let “{{.Name}}” use Reviews as you?</h1>
<p>You are signed in as <strong>{{.Email}}</strong>.</p>
<p>It could read every stored review, unfixed security findings included, and ask for new reviews, which cost money. Those are recorded under your name.</p>
<p>It also learns your email address.</p>
<p>The name is what the app calls itself. Your approval is sent to <strong>{{.Where}}</strong>. Approve only if you started this just now.</p>
<form method="post" action="/oauth/authorize">
<input type="hidden" name="response_type" value="code"><input type="hidden" name="code_challenge_method" value="S256">
<input type="hidden" name="client_id" value="{{.Ask.ClientID}}"><input type="hidden" name="redirect_uri" value="{{.Ask.Redirect}}">
<input type="hidden" name="code_challenge" value="{{.Ask.Challenge}}"><input type="hidden" name="state" value="{{.Ask.State}}">
<input type="hidden" name="resource" value="{{.Ask.Resource}}"><input type="hidden" name="form" value="{{.Form}}">
<button name="answer" value="approve">Approve</button><button name="answer" value="deny">Cancel</button></form>
<p class="small"><a href="{{.Other}}">Use another account</a></p></body></html>`))

func (a *Auth) page(w http.ResponseWriter, code int, title, text string) {
	a.render(w, code, messagePage, map[string]any{"Title": title, "Text": text})
}

func (a *Auth) render(w http.ResponseWriter, code int, t *template.Template, data any) {
	var b strings.Builder
	if err := t.Execute(&b, data); err != nil {
		log.Printf("sign-in: page: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	noStore(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// No form-action: browsers apply it to where a form's answer redirects too, which is the app's own address.
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; frame-ancestors 'none'")
	w.Header().Set("X-Frame-Options", "DENY")
	w.WriteHeader(code)
	io.WriteString(w, b.String())
}
