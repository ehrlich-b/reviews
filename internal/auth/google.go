package auth

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
)

// clockSkew is how far Google's clock and this one may be apart.
const clockSkew = time.Minute

// errRefused is a definite no from Google or from the checks on what it said, unlike a failure to ask.
var errRefused = errors.New("refused")

// google is the OpenID Connect client. It reads nothing from the network until someone signs in.
type google struct {
	issuer, clientID, secret, callback string
	now                                func() time.Time
	http                               *http.Client

	mu      sync.Mutex
	ends    endpoints
	endsAt  time.Time
	keys    map[string]*rsa.PublicKey
	keysAt  time.Time
	keysTTL time.Duration
}

type endpoints struct {
	Issuer string `json:"issuer"`
	Auth   string `json:"authorization_endpoint"`
	Token  string `json:"token_endpoint"`
	Keys   string `json:"jwks_uri"`
}

func newGoogle(issuer, id, secret, callback string, now func() time.Time) *google {
	return &google{issuer: strings.TrimRight(issuer, "/"), clientID: id, secret: secret, callback: callback, now: now,
		http: &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

// claims are what the checks need of an ID token.
type claims struct {
	Issuer        string   `json:"iss"`
	Audience      audience `json:"aud"`
	AuthorizedFor string   `json:"azp"`
	Subject       string   `json:"sub"`
	Expires       int64    `json:"exp"`
	Issued        int64    `json:"iat"`
	Nonce         string   `json:"nonce"`
	Email         string   `json:"email"`
	EmailVerified *bool    `json:"email_verified"`
	HostedDomain  string   `json:"hd"`
}

// audience is one string or a list of them.
type audience []string

func (a *audience) UnmarshalJSON(raw []byte) error {
	var one string
	if json.Unmarshal(raw, &one) == nil {
		*a = audience{one}
		return nil
	}
	return json.Unmarshal(raw, (*[]string)(a))
}

func (g *google) get(ctx context.Context, u string, into any) (http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	res, err := g.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %d", u, res.StatusCode)
	}
	return res.Header, json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(into)
}

// endpoints reads the issuer's discovery document, once a day. When that fails the one from before stands.
func (g *google) endpoints(ctx context.Context) (endpoints, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.ends.Token != "" && g.now().Sub(g.endsAt) < 24*time.Hour {
		return g.ends, nil
	}
	var e endpoints
	_, err := g.get(ctx, g.issuer+"/.well-known/openid-configuration", &e)
	if err == nil && strings.TrimRight(e.Issuer, "/") != g.issuer {
		err = fmt.Errorf("it names the issuer %q", e.Issuer)
	}
	if err == nil && (!secureURL(e.Auth) || !secureURL(e.Token) || !secureURL(e.Keys)) {
		err = errors.New("an address in it is missing or not https")
	}
	if err != nil {
		if g.ends.Token != "" {
			return g.ends, nil
		}
		return e, fmt.Errorf("discovery: %w", err)
	}
	g.ends, g.endsAt = e, g.now()
	return e, nil
}

// key is the signing key with that id. An id it doesn't know makes it read the keys again, at most once a minute.
func (g *google) key(ctx context.Context, id string) (*rsa.PublicKey, error) {
	e, err := g.endpoints(ctx)
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	age := g.now().Sub(g.keysAt)
	if k := g.keys[id]; k != nil && age < g.keysTTL {
		return k, nil
	}
	if g.keys != nil && age >= 0 && age < time.Minute {
		return nil, fmt.Errorf("no signing key %q", id)
	}
	var doc struct {
		Keys []struct {
			Kid string `json:"kid"`
			Kty string `json:"kty"`
			Alg string `json:"alg"`
			Use string `json:"use"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	header, err := g.get(ctx, e.Keys, &doc)
	if err != nil {
		return nil, fmt.Errorf("signing keys: %w", err)
	}
	keys := map[string]*rsa.PublicKey{}
	for _, k := range doc.Keys {
		if k.Kty != "RSA" || (k.Alg != "" && k.Alg != "RS256") || (k.Use != "" && k.Use != "sig") {
			continue
		}
		n, errN := base64.RawURLEncoding.DecodeString(k.N)
		x, errE := base64.RawURLEncoding.DecodeString(k.E)
		if errN != nil || errE != nil || len(x) == 0 || len(x) > 4 {
			continue
		}
		pub := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(x).Int64())}
		if pub.N.BitLen() >= 2048 && pub.E >= 3 {
			keys[k.Kid] = pub
		}
	}
	g.keys, g.keysAt, g.keysTTL = keys, g.now(), maxAge(header)
	if k := keys[id]; k != nil {
		return k, nil
	}
	return nil, fmt.Errorf("no signing key %q", id)
}

// maxAge is how long the keys may be kept: what the answer says, between five minutes and a day.
func maxAge(h http.Header) time.Duration {
	ttl := time.Hour
	for _, d := range strings.Split(h.Get("Cache-Control"), ",") {
		var n int64
		if _, err := fmt.Sscanf(strings.ToLower(strings.TrimSpace(d)), "max-age=%d", &n); err == nil && n < 1<<31 {
			ttl = time.Duration(n) * time.Second
		}
	}
	return min(max(ttl, 5*time.Minute), 24*time.Hour)
}

// verify checks an ID token's signature, issuer, audience and times. Who the person is comes after.
func (g *google) verify(ctx context.Context, token string) (claims, error) {
	var c claims
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return c, errors.New("ID token: not a signed token")
	}
	var head struct {
		Alg  string          `json:"alg"`
		Kid  string          `json:"kid"`
		Crit json.RawMessage `json:"crit"`
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil || json.Unmarshal(raw, &head) != nil {
		return c, errors.New("ID token: unreadable header")
	}
	if head.Alg != "RS256" || head.Crit != nil {
		return c, fmt.Errorf("ID token: signed with %q, want RS256", head.Alg)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return c, errors.New("ID token: unreadable signature")
	}
	key, err := g.key(ctx, head.Kid)
	if err != nil {
		return c, fmt.Errorf("ID token: %w", err)
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(key, crypto.SHA256, sum[:], sig) != nil {
		return c, errors.New("ID token: the signature is wrong")
	}
	if raw, err = base64.RawURLEncoding.DecodeString(parts[1]); err != nil || json.Unmarshal(raw, &c) != nil {
		return c, errors.New("ID token: unreadable claims")
	}
	now := g.now()
	switch {
	// Google documents both spellings of its own name.
	case c.Issuer != g.issuer && !(g.issuer == GoogleIssuer && c.Issuer == "accounts.google.com"):
		return c, fmt.Errorf("ID token: issued by %q", c.Issuer)
	case len(c.Audience) != 1 || c.Audience[0] != g.clientID || (c.AuthorizedFor != "" && c.AuthorizedFor != g.clientID):
		return c, errors.New("ID token: meant for another app")
	case c.Expires == 0 || !now.Before(time.Unix(c.Expires, 0).Add(clockSkew)):
		return c, errors.New("ID token: expired")
	case time.Unix(c.Issued, 0).After(now.Add(clockSkew)):
		return c, errors.New("ID token: issued in the future")
	case c.Subject == "":
		return c, errors.New("ID token: names nobody")
	}
	return c, nil
}

type tokenAnswer struct {
	IDToken      string `json:"id_token"`
	RefreshToken string `json:"refresh_token"`
	Error        string `json:"error"`
}

// token calls the token endpoint. errRefused when the code or refresh token itself is no good.
func (g *google) token(ctx context.Context, form url.Values) (tokenAnswer, error) {
	var out tokenAnswer
	e, err := g.endpoints(ctx)
	if err != nil {
		return out, err
	}
	form.Set("client_id", g.clientID)
	form.Set("client_secret", g.secret)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.Token, strings.NewReader(form.Encode()))
	if err != nil {
		return out, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := g.http.Do(req)
	if err != nil {
		return out, err
	}
	defer res.Body.Close()
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&out); err != nil {
		return out, fmt.Errorf("token endpoint: %d with an unreadable body", res.StatusCode)
	}
	switch {
	case res.StatusCode == http.StatusOK:
		return out, nil
	case out.Error == "invalid_grant":
		return out, fmt.Errorf("token endpoint: %s: %w", out.Error, errRefused)
	}
	return out, fmt.Errorf("token endpoint: %d %.100q", res.StatusCode, out.Error)
}

// signIn is the state of one browser's sign-in, kept in its cookie: the callback must come back to the same browser.
type signIn struct {
	State, Nonce, Verifier, Next string
	Expires                      int64
}

// handleLogin sends the browser to Google.
func (a *Auth) handleLogin(w http.ResponseWriter, r *http.Request) {
	a.startSignIn(w, r, r.URL.Query().Get("next"))
}

func (a *Auth) startSignIn(w http.ResponseWriter, r *http.Request, next string) {
	if !localPath(next) {
		a.page(w, http.StatusBadRequest, "Can't sign in", "That address to return to isn't one of this site's.")
		return
	}
	if a.domain == "" {
		a.page(w, http.StatusForbidden, "Nobody can sign in yet", "This site has no allowed email domain set.")
		return
	}
	e, err := a.google.endpoints(r.Context())
	if err != nil {
		log.Printf("sign-in: %v", err)
		a.page(w, http.StatusBadGateway, "Can't reach Google", "Try again in a minute.")
		return
	}
	s := signIn{State: random(), Nonce: random(), Verifier: random(), Next: next, Expires: a.now().Add(signInLife).Unix()}
	raw, _ := json.Marshal(s)
	a.setCookie(w, "signin", base64.RawURLEncoding.EncodeToString(a.sealed("sign-in", raw)), signInLife)
	to, err := url.Parse(e.Auth)
	if err != nil {
		a.page(w, http.StatusBadGateway, "Can't reach Google", "Try again in a minute.")
		return
	}
	q := to.Query()
	for k, v := range map[string]string{"response_type": "code", "client_id": a.google.clientID, "redirect_uri": a.google.callback,
		"scope": "openid email", "state": s.State, "nonce": s.Nonce, "code_challenge": challenge(s.Verifier), "code_challenge_method": "S256",
		"hd": a.domain, // only a hint for Google's account list; the claims are checked on the way back
		// A token to ask later whether the account still exists. Google gives one only with consent.
		"access_type": "offline", "prompt": "select_account consent"} {
		q.Set(k, v)
	}
	to.RawQuery = q.Encode()
	noStore(w)
	http.Redirect(w, r, to.String(), http.StatusFound)
}

// handleCallback takes the browser back from Google, checks who it is and starts their session.
func (a *Auth) handleCallback(w http.ResponseWriter, r *http.Request) {
	again := func(why string) {
		log.Printf("sign-in: refused: %s", why)
		a.page(w, http.StatusBadRequest, "The sign-in didn't finish", "It took too long, or another tab started a newer one. Start again from the app or page that sent you here.")
	}
	q := r.URL.Query()
	var s signIn
	c, err := r.Cookie(a.cookieName("signin"))
	if err != nil {
		again("the browser has no sign-in under way")
		return
	}
	a.setCookie(w, "signin", "", 0) // once only
	raw, err := base64.RawURLEncoding.DecodeString(c.Value)
	if err == nil {
		raw, err = a.opened("sign-in", raw)
	}
	if err != nil || json.Unmarshal(raw, &s) != nil || a.now().Unix() >= s.Expires {
		again("the sign-in cookie is damaged or has expired")
		return
	}
	if s.State == "" || subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(s.State)) != 1 {
		again("the state is another sign-in's")
		return
	}
	if q.Get("error") != "" || q.Get("code") == "" {
		again(fmt.Sprintf("Google answered %.60q", q.Get("error")))
		return
	}
	answer, err := a.google.token(r.Context(), url.Values{"grant_type": {"authorization_code"}, "code": {q.Get("code")},
		"redirect_uri": {a.google.callback}, "code_verifier": {s.Verifier}})
	if errors.Is(err, errRefused) {
		again(err.Error())
		return
	}
	var who claims
	if err == nil {
		who, err = a.google.verify(r.Context(), answer.IDToken)
	}
	if err == nil && (s.Nonce == "" || subtle.ConstantTimeCompare([]byte(who.Nonce), []byte(s.Nonce)) != 1) {
		err = errors.New("ID token: the nonce is another sign-in's")
	}
	if err != nil {
		log.Printf("sign-in: %v", err)
		a.page(w, http.StatusBadGateway, "Google's answer can't be used", "Try again in a minute.")
		return
	}
	if why := a.refuses(who); why != "" {
		log.Printf("sign-in: refused %.100q: %s", who.Email, why)
		a.page(w, http.StatusForbidden, "This account can't sign in", "Use your "+a.domain+" Google account.")
		return
	}
	p := db.AuthPerson{Sub: who.Subject, Email: who.Email, ConfirmedAt: a.now()}
	if answer.RefreshToken != "" {
		p.GoogleToken = a.sealed("google "+p.Sub, []byte(answer.RefreshToken))
	} else {
		log.Printf("sign-in: Google gave no refresh token for %q: its account can't be checked again later, so apps ask to sign in again after a day", p.Email)
	}
	session := random()
	if err = a.store.SavePerson(p); err == nil {
		err = a.store.AddSession(hash(session), p.Sub, a.now().Add(sessionLife))
	}
	if err != nil {
		log.Printf("sign-in: %v", err)
		a.page(w, http.StatusInternalServerError, "Something went wrong", "The sign-in could not be stored.")
		return
	}
	log.Printf("sign-in: %q signed in", p.Email)
	a.prune()
	a.setCookie(w, "session", session, sessionLife)
	noStore(w)
	http.Redirect(w, r, s.Next, http.StatusFound)
}

// refuses is why someone who signed in with Google may not come in, "" when they may. The hosted domain is Google's word
// that the account belongs to that organization; an address alone can be a private account's.
func (a *Auth) refuses(c claims) string {
	switch {
	case c.EmailVerified == nil || !*c.EmailVerified:
		return "the email address isn't verified"
	case a.domain == "" || !strings.EqualFold(c.HostedDomain, a.domain):
		return "the account isn't one of the allowed domain"
	case !a.allowed(c.Email):
		return "the email address isn't in the allowed domain"
	}
	return ""
}

var errUnavailable = errors.New("Google can't be asked")

// confirm asks Google whether an account is still good, before an app gets new tokens for it. errRefused ends the person's
// sign-ins. While Google can't be asked, its last yes stands for a day.
func (a *Auth) confirm(ctx context.Context, p db.AuthPerson) error {
	if !a.allowed(p.Email) {
		return fmt.Errorf("%q is not in the allowed domain: %w", p.Email, errRefused)
	}
	fresh := a.now().Sub(p.ConfirmedAt) < confirmGrace
	token, err := a.opened("google "+p.Sub, p.GoogleToken)
	if err != nil { // none was given, or the client secret changed since
		if fresh {
			return nil
		}
		return fmt.Errorf("no token to ask Google about %q with: %w", p.Email, errRefused)
	}
	answer, err := a.google.token(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {string(token)}})
	if errors.Is(err, errRefused) {
		return fmt.Errorf("Google no longer vouches for %q: %w", p.Email, err)
	}
	var who claims
	if err == nil && answer.IDToken != "" {
		who, err = a.google.verify(ctx, answer.IDToken)
	}
	if err != nil {
		log.Printf("sign-in: checking %q again: %v", p.Email, err)
		if fresh {
			return nil
		}
		return errUnavailable
	}
	if answer.IDToken != "" {
		if who.Subject != p.Sub {
			return fmt.Errorf("Google answered for another account than %q: %w", p.Email, errRefused)
		}
		// What a repeated ID token leaves out was checked at the sign-in; what it says counts.
		if (who.HostedDomain != "" && !strings.EqualFold(who.HostedDomain, a.domain)) ||
			(who.Email != "" && !a.allowed(who.Email)) || (who.EmailVerified != nil && !*who.EmailVerified) {
			return fmt.Errorf("%q left the allowed domain: %w", p.Email, errRefused)
		}
		if who.Email != "" {
			p.Email = who.Email
		}
	}
	p.ConfirmedAt, p.GoogleToken = a.now(), nil // nil keeps the stored one
	if answer.RefreshToken != "" {
		p.GoogleToken = a.sealed("google "+p.Sub, []byte(answer.RefreshToken))
	}
	return a.store.SavePerson(p)
}

func challenge(verifier string) string {
	h := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(h[:])
}

// localPath is an address of this site that a sign-in may return to. Its length is bounded by the cookie that holds it.
func localPath(next string) bool {
	u, err := url.Parse(next)
	if err != nil || len(next) > 2800 || u.Scheme != "" || u.Host != "" || u.User != nil || strings.ContainsAny(next, "\\\r\n\t") {
		return false
	}
	return strings.HasPrefix(next, authorizePath+"?") || strings.HasPrefix(next, "/api/sets") || strings.HasPrefix(next, "/api/prs/")
}
