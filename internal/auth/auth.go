// Package auth is the service's sign-in: people sign in with Google, and let an app (an MCP client) act as them through
// OAuth 2.1 with PKCE. It answers one question for the rest of the service: whose request is this?
//
// Without a Google client it isn't built at all, and the service has no sign-in routes.
package auth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
)

const (
	sessionLife = 12 * time.Hour // a browser's sign-in
	signInLife  = 10 * time.Minute
	codeLife    = 2 * time.Minute
	accessLife  = 30 * time.Minute
	refreshLife = 30 * 24 * time.Hour // since the last refresh
	// refreshAgain is how long a used refresh token still works: an answer can get lost, and several processes of one
	// client share a token and refresh at the same moment. clients/reviews-token tries again within this time. Later than
	// this it means the token leaked.
	refreshAgain = 2 * time.Minute
	// confirmGrace is how long the last yes from Google stands while Google can't be asked.
	confirmGrace = 24 * time.Hour

	// GoogleIssuer is where people sign in unless Config says otherwise.
	GoogleIssuer = "https://accounts.google.com"

	// Scope is the only one there is.
	Scope = "reviews"
)

// Config is the sign-in's settings.
type Config struct {
	ClientID     string // GOOGLE_CLIENT_ID
	ClientSecret string // GOOGLE_CLIENT_SECRET
	Domain       string // ALLOWED_EMAIL_DOMAIN: whose accounts get in; empty lets nobody in
	PublicURL    string // PUBLIC_URL: where people reach the service
	Issuer       string // GOOGLE_ISSUER; empty is Google. Another one is for tests.
	Now          func() time.Time
	// Allowed says whether someone of the domain may come in. It is asked on every request, so a no counts at once. Required.
	Allowed func(email string) (bool, error)
}

// Off is why there is no sign-in with these settings, "" when there is.
func (c Config) Off() string {
	var missing []string
	for _, s := range []struct{ name, value string }{{"GOOGLE_CLIENT_ID", c.ClientID}, {"GOOGLE_CLIENT_SECRET", c.ClientSecret}, {"PUBLIC_URL", c.PublicURL}} {
		if strings.TrimSpace(s.value) == "" {
			missing = append(missing, s.name)
		}
	}
	if len(missing) > 0 {
		return strings.Join(missing, ", ") + " not set"
	}
	if _, err := origin(c.PublicURL); err != nil {
		return "PUBLIC_URL " + err.Error()
	}
	if c.Issuer != "" && !secureURL(c.Issuer) {
		return "GOOGLE_ISSUER must be https"
	}
	return ""
}

// Person is who a request comes from.
type Person struct{ Sub, Email string }

// Auth serves the sign-in routes and checks tokens and sessions.
type Auth struct {
	store     *db.Store
	google    *google
	domain    string
	allow     func(email string) (bool, error)
	base      string // the public URL, scheme and host only
	secure    bool
	now       func() time.Time
	clientKey []byte      // signs client ids
	formKey   []byte      // signs approval forms
	nextKey   []byte      // makes a refresh token's successor
	seal      cipher.AEAD // the sign-in cookie and Google's tokens
	mux       *http.ServeMux

	pruneMu sync.Mutex
	pruned  time.Time
}

// New builds the sign-in. Config.Off must be "".
func New(store *db.Store, c Config) (*Auth, error) {
	if why := c.Off(); why != "" {
		return nil, errors.New(why)
	}
	if c.Allowed == nil {
		return nil, errors.New("Config.Allowed is missing")
	}
	base, err := origin(c.PublicURL)
	if err != nil {
		return nil, err
	}
	key, err := store.AuthKey("sign-in")
	if err != nil {
		return nil, err
	}
	a := &Auth{store: store, base: base, secure: strings.HasPrefix(base, "https:"), now: c.Now, allow: c.Allowed,
		domain: strings.ToLower(strings.TrimPrefix(strings.TrimSpace(c.Domain), "@"))}
	if a.now == nil {
		a.now = time.Now
	}
	issuer := strings.TrimSpace(c.Issuer)
	if issuer == "" {
		issuer = GoogleIssuer
	}
	a.google = newGoogle(issuer, strings.TrimSpace(c.ClientID), strings.TrimSpace(c.ClientSecret), base+callbackPath, a.now)
	if a.clientKey, err = hkdf.Key(sha256.New, key, nil, "client ids", 32); err != nil {
		return nil, err
	}
	if a.formKey, err = hkdf.Key(sha256.New, key, nil, "approval forms", 32); err != nil {
		return nil, err
	}
	if a.nextKey, err = hkdf.Key(sha256.New, []byte(a.google.secret), key, "next refresh tokens", 32); err != nil {
		return nil, err
	}
	// With the client secret in it, the database alone opens nothing.
	sealKey, err := hkdf.Key(sha256.New, []byte(a.google.secret), key, "sealed values", 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(sealKey)
	if err != nil {
		return nil, err
	}
	if a.seal, err = cipher.NewGCM(block); err != nil {
		return nil, err
	}
	if a.domain == "" {
		log.Printf("sign-in: ALLOWED_EMAIL_DOMAIN is not set, so nobody can sign in")
	}
	a.routes()
	return a, nil
}

// Routes adds the sign-in's routes to the service's.
func (a *Auth) Routes(mux *http.ServeMux) {
	for _, p := range []string{"/auth/", "/oauth/", "/.well-known/"} {
		mux.Handle("GET "+p, a.mux)
		mux.Handle("POST "+p, a.mux)
	}
}

const (
	callbackPath  = "/auth/google/callback"
	loginPath     = "/auth/google/login"
	authorizePath = "/oauth/authorize"
	// MCPPath is the MCP endpoint, the resource tokens are for.
	MCPPath = "/mcp"
)

func (a *Auth) routes() {
	a.mux = http.NewServeMux()
	a.mux.HandleFunc("GET "+loginPath, a.handleLogin)
	a.mux.HandleFunc("GET "+callbackPath, a.handleCallback)
	a.mux.HandleFunc("GET "+authorizePath, a.handleAuthorize)
	a.mux.HandleFunc("POST "+authorizePath, a.handleApprove)
	a.mux.HandleFunc("POST /oauth/token", a.handleToken)
	a.mux.HandleFunc("POST /oauth/register", a.handleRegister)
	a.mux.HandleFunc("POST /oauth/revoke", a.handleRevoke)
	a.mux.HandleFunc("GET /.well-known/oauth-protected-resource", a.handleResource)
	a.mux.HandleFunc("GET /.well-known/oauth-protected-resource"+MCPPath, a.handleResource)
	a.mux.HandleFunc("GET /.well-known/oauth-authorization-server", a.handleServer)
}

// Challenge is the WWW-Authenticate header of a 401: it tells a client where to find out how to sign in.
func (a *Auth) Challenge(r *http.Request) string {
	h := `Bearer resource_metadata="` + a.base + `/.well-known/oauth-protected-resource` + MCPPath + `", scope="` + Scope + `"`
	if r.Header.Get("Authorization") != "" {
		h += `, error="invalid_token", error_description="The access token is missing, wrong or has expired"`
	}
	return h
}

// ErrNobody is a request without a token or session that works. Any other error means it couldn't be checked.
var ErrNobody = errors.New("not signed in")

// Bearer is whose access token a request carries.
func (a *Auth) Bearer(r *http.Request) (Person, error) {
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	token = strings.TrimSpace(token)
	if !strings.EqualFold(scheme, "Bearer") || !strings.HasPrefix(token, accessPrefix) {
		return Person{}, ErrNobody
	}
	return a.person(a.store.AccessPerson(hash(token), a.now()))
}

// Session is who is signed in in the browser a request comes from. Google is asked about them again as often as an app's
// access token runs out.
func (a *Auth) Session(r *http.Request) (Person, error) {
	c, err := r.Cookie(a.cookieName("session"))
	if err != nil {
		return Person{}, ErrNobody
	}
	p, err := a.store.SessionPerson(hash(c.Value), a.now())
	if err == nil && a.now().Sub(p.ConfirmedAt) >= accessLife {
		if err := a.stillGood(r.Context(), p); errors.Is(err, errRefused) {
			return Person{}, ErrNobody
		} else if err != nil {
			return Person{}, err
		}
	}
	return a.person(p, err)
}

// person checks the domain and the admins' word again: both may have changed since they signed in.
func (a *Auth) person(p db.AuthPerson, err error) (Person, error) {
	if errors.Is(err, db.ErrAuthGone) {
		return Person{}, ErrNobody
	}
	if err != nil {
		return Person{}, err
	}
	if in, err := a.letIn(p.Email); err != nil {
		return Person{}, err
	} else if !in {
		return Person{}, ErrNobody
	}
	return Person{Sub: p.Sub, Email: p.Email}, nil
}

// letIn says whether someone Google vouched for may come in.
func (a *Auth) letIn(email string) (bool, error) {
	if !a.InDomain(email) {
		return false, nil
	}
	in, err := a.allow(email)
	if err != nil {
		return false, fmt.Errorf("may %q come in: %w", email, err)
	}
	return in, nil
}

// LoginURL is where a browser goes to sign in and come back to r.
func (a *Auth) LoginURL(r *http.Request) string {
	return loginPath + "?next=" + url.QueryEscape(r.URL.RequestURI())
}

// SameOrigin is false for a request that a page of another site made.
func (a *Auth) SameOrigin(r *http.Request) bool {
	o := r.Header.Get("Origin")
	return o == "" || o == a.base
}

// InDomain says whether an address is in the allowed domain. No domain allows none.
func (a *Auth) InDomain(email string) bool {
	at := strings.LastIndexByte(email, '@')
	return a.domain != "" && at > 0 && strings.EqualFold(email[at+1:], a.domain)
}

func (a *Auth) cookieName(what string) string {
	if a.secure {
		return "__Host-reviews_" + what // a browser takes it only over https, for this host alone
	}
	return "reviews_" + what
}

func (a *Auth) setCookie(w http.ResponseWriter, what, value string, life time.Duration) {
	c := &http.Cookie{Name: a.cookieName(what), Value: value, Path: "/", HttpOnly: true, Secure: a.secure,
		SameSite: http.SameSiteLaxMode, MaxAge: int(life.Seconds())}
	if value == "" {
		c.MaxAge = -1
	}
	http.SetCookie(w, c)
}

// sealed encrypts a value for one purpose; opened reads it back.
func (a *Auth) sealed(purpose string, v []byte) []byte {
	nonce := make([]byte, a.seal.NonceSize())
	rand.Read(nonce)
	return a.seal.Seal(nonce, nonce, v, []byte(purpose))
}

func (a *Auth) opened(purpose string, v []byte) ([]byte, error) {
	n := a.seal.NonceSize()
	if len(v) < n {
		return nil, errors.New("too short")
	}
	return a.seal.Open(nil, v[:n], v[n:], []byte(purpose))
}

// prune deletes expired rows, at most once an hour.
func (a *Auth) prune() {
	a.pruneMu.Lock()
	defer a.pruneMu.Unlock()
	now := a.now()
	if now.Sub(a.pruned) < time.Hour {
		return
	}
	a.pruned = now
	if err := a.store.PruneAuth(now); err != nil {
		log.Printf("sign-in: %v", err)
	}
}

func hash(secret string) string {
	h := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(h[:])
}

func random() string {
	b := make([]byte, 32)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func sign(key []byte, parts ...string) string {
	m := hmac.New(sha256.New, key)
	for _, p := range parts {
		fmt.Fprintf(m, "%d:%s", len(p), p) // lengths, so moving a character between parts changes it
	}
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// origin is a public URL's scheme and host. The sign-in's addresses are at the root, so it can have no path.
func origin(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.Trim(u.Path, "/") != "" {
		return "", errors.New("must be like https://reviews.example.com")
	}
	if !secureURL(raw) {
		return "", errors.New("must be https")
	}
	host := strings.ToLower(u.Host)
	if port := u.Port(); (u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80") {
		host = strings.TrimSuffix(host, ":"+port) // as a browser writes it
	}
	return strings.ToLower(u.Scheme) + "://" + host, nil
}

// secureURL is an https URL, or an http one on this machine.
func secureURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && u.Host != "" && u.User == nil && (u.Scheme == "https" || (u.Scheme == "http" && loopback(u.Hostname())))
}

func loopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
