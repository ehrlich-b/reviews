// Package fakegoogle stands in for Google's sign-in, in tests and in the sample server: an OpenID Connect provider with
// made-up accounts and a key made when it starts. It checks what Google checks (the redirect, the secret, PKCE, a code's
// single use), so a client that gets through here isn't only talking to itself.
package fakegoogle

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html/template"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Account is someone who can sign in. Hosted is the organization's domain, "" for a private account.
type Account struct {
	Sub, Email, Hosted string
	Unverified, Closed bool
}

// Accounts are the made-up people, by the name ?account= picks them with.
func Accounts() map[string]*Account {
	return map[string]*Account{
		"alice":    {Sub: "1001", Email: "alice@example.com", Hosted: "example.com"},
		"bob":      {Sub: "1002", Email: "bob@example.com", Hosted: "example.com"},
		"outsider": {Sub: "1003", Email: "mallory@elsewhere.example", Hosted: "elsewhere.example"},
		// A private account made with a work address: only the missing hosted domain gives it away.
		"private":    {Sub: "1004", Email: "carol@example.com"},
		"unverified": {Sub: "1005", Email: "dave@example.com", Hosted: "example.com", Unverified: true},
	}
}

// Google is the provider. Set its fields before it serves, or under Do.
type Google struct {
	URL      string // its own address, which is its issuer
	ClientID string // "" takes any
	Secret   string
	People   map[string]*Account
	Tamper   func(header, claims map[string]any) // changes an ID token before it is signed
	SignWith *rsa.PrivateKey                     // signs instead of the published key
	NoToken  bool                                // gives no refresh token
	Bare     bool                                // a refresh's ID token has no email or hosted domain
	NoID     bool                                // a refresh gives no ID token
	Down     bool
	Asked    int // calls of the token endpoint
	Now      func() time.Time

	mu    sync.Mutex
	key   *rsa.PrivateKey
	codes map[string]grant
	long  map[string]string // refresh token -> account name
	short map[string]string // access token -> account name
}

type grant struct{ account, nonce, challenge, redirect, client string }

// New makes a provider that is reached at base.
func New(base string) (*Google, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	return &Google{URL: base, People: Accounts(), key: key, codes: map[string]grant{}, long: map[string]string{}, short: map[string]string{}, Now: time.Now}, nil
}

// Do changes the provider while it serves.
func (g *Google) Do(f func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	f()
}

func (g *Google) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.Down {
		http.Error(w, "down", http.StatusServiceUnavailable)
		return
	}
	switch r.URL.Path {
	case "/.well-known/openid-configuration":
		answer(w, 200, map[string]any{"issuer": g.URL, "authorization_endpoint": g.URL + "/auth", "token_endpoint": g.URL + "/token", "jwks_uri": g.URL + "/keys",
			"userinfo_endpoint": g.URL + "/userinfo"})
	case "/keys":
		e := big.NewInt(int64(g.key.E)).Bytes()
		answer(w, 200, map[string]any{"keys": []map[string]any{{"kty": "RSA", "alg": "RS256", "use": "sig", "kid": "k1", "n": b64(g.key.N.Bytes()), "e": b64(e)}}})
	case "/auth":
		g.authorize(w, r)
	case "/token":
		g.token(w, r)
	case "/userinfo":
		a := g.People[g.short[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]]
		if a == nil || a.Closed {
			answer(w, 401, map[string]any{"error": "invalid_token"})
			return
		}
		answer(w, 200, a.claims())
	case "/close": // an account that is suspended or deleted
		if a := g.People[r.URL.Query().Get("account")]; a != nil {
			a.Closed = true
		}
	default:
		http.NotFound(w, r)
	}
}

var choose = template.Must(template.New("").Parse(`<!doctype html><title>Not Google</title><h1>Not Google: pick a made-up account</h1>
{{range $name, $a := .People}}<p><a href="?{{$.Query}}&amp;account={{$name}}">{{$a.Email}}</a> ({{$name}})</p>{{end}}`))

func (g *Google) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("response_type") != "code" || q.Get("state") == "" || q.Get("nonce") == "" || q.Get("code_challenge_method") != "S256" || (g.ClientID != "" && q.Get("client_id") != g.ClientID) {
		http.Error(w, "bad request", 400)
		return
	}
	a := g.People[q.Get("account")]
	if a == nil {
		w.Header().Set("Content-Type", "text/html")
		choose.Execute(w, map[string]any{"People": g.People, "Query": template.URL(r.URL.RawQuery)})
		return
	}
	code := token()
	g.codes[code] = grant{q.Get("account"), q.Get("nonce"), q.Get("code_challenge"), q.Get("redirect_uri"), q.Get("client_id")}
	http.Redirect(w, r, q.Get("redirect_uri")+"?"+url.Values{"code": {code}, "state": {q.Get("state")}}.Encode(), http.StatusFound)
}

func (g *Google) token(w http.ResponseWriter, r *http.Request) {
	g.Asked++
	r.ParseForm()
	f := r.PostForm
	if f.Get("client_secret") == "" || (g.ClientID != "" && (f.Get("client_id") != g.ClientID || f.Get("client_secret") != g.Secret)) {
		answer(w, 401, map[string]any{"error": "invalid_client"})
		return
	}
	refused := func() { answer(w, 400, map[string]any{"error": "invalid_grant"}) }
	out, name, nonce := map[string]any{"token_type": "Bearer", "expires_in": 3600, "access_token": token()}, "", ""
	switch f.Get("grant_type") {
	case "authorization_code":
		c, ok := g.codes[f.Get("code")]
		delete(g.codes, f.Get("code"))
		sum := sha256.Sum256([]byte(f.Get("code_verifier")))
		if !ok || c.client != f.Get("client_id") || c.redirect != f.Get("redirect_uri") || c.challenge != b64(sum[:]) {
			refused()
			return
		}
		name, nonce = c.account, c.nonce
		if !g.NoToken {
			long := token()
			g.long[long], out["refresh_token"] = name, long
		}
	case "refresh_token":
		name = g.long[f.Get("refresh_token")]
	}
	a := g.People[name]
	if a == nil || a.Closed {
		refused()
		return
	}
	g.short[out["access_token"].(string)] = name
	refresh := f.Get("grant_type") == "refresh_token"
	if refresh && g.NoID {
		answer(w, 200, out)
		return
	}
	now := g.Now()
	head := map[string]any{"alg": "RS256", "kid": "k1", "typ": "JWT"}
	claims := a.claims()
	if refresh && g.Bare {
		claims = map[string]any{"sub": a.Sub}
	}
	claims["iss"], claims["aud"], claims["azp"] = g.URL, f.Get("client_id"), f.Get("client_id")
	claims["iat"], claims["exp"] = now.Unix(), now.Add(time.Hour).Unix()
	if nonce != "" {
		claims["nonce"] = nonce
	}
	if g.Tamper != nil {
		g.Tamper(head, claims)
	}
	key := g.key
	if g.SignWith != nil {
		key = g.SignWith
	}
	h, _ := json.Marshal(head)
	c, _ := json.Marshal(claims)
	signed := b64(h) + "." + b64(c)
	sum := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	out["id_token"] = signed + "." + b64(sig)
	answer(w, 200, out)
}

// claims are what the provider says about an account.
func (a *Account) claims() map[string]any {
	c := map[string]any{"sub": a.Sub, "email": a.Email, "email_verified": !a.Unverified}
	if a.Hosted != "" {
		c["hd"] = a.Hosted
	}
	return c
}

func answer(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func token() string {
	b := make([]byte, 16)
	rand.Read(b)
	return fmt.Sprintf("fake-%x", b)
}
