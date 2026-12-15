package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/auth"
)

var reviewRoutes = []string{"/api/sets/ABC-123", "/api/prs/acme/web/17/review"}
var kickRoutes = []string{"/api/sets/web-21/kick", "/api/prs/acme/web/21/kick"}

func sha(v string) string {
	h := sha256.Sum256([]byte(v))
	return hex.EncodeToString(h[:])
}

func TestWhoMayRead(t *testing.T) {
	srv, _ := setsServer(t, filepath.Join(sampleDir, "results"), "tok")
	for _, c := range []struct {
		auth         string
		list, review int
	}{
		{"Bearer rva_tok", 200, 200}, {"bearer rva_tok", 200, 200},
		{"Bearer tok", 200, 403}, // the scheduler's
		{"", 401, 401}, {"Bearer", 401, 401}, {"Bearer ", 401, 401}, {"Bearer to", 401, 401}, {"Bearer tokk", 401, 401},
		{"Bearer rva_nope", 401, 401}, {"Basic rva_tok", 401, 401}, {"Basic tok", 401, 401}, {"rva_tok", 401, 401},
		{"Bearer refresh rva_tok", 401, 401}, // a refresh token isn't an access token
	} {
		check := func(p string, want int) {
			rec := getAuth(t, srv, p, c.auth)
			if rec.Code != want {
				t.Errorf("GET %s with %q: %d, want %d", p, c.auth, rec.Code, want)
			}
			if want != 200 && strings.Contains(rec.Body.String(), "ABC-123") {
				t.Errorf("GET %s with %q leaked: %s", p, c.auth, rec.Body)
			}
			if h := rec.Header().Get("WWW-Authenticate"); want == 401 && !strings.Contains(h, `resource_metadata="https://reviews.example.com/.well-known/oauth-protected-resource/mcp"`) {
				t.Errorf("GET %s with %q: WWW-Authenticate %q", p, c.auth, h)
			}
		}
		check("/api/sets", c.list)
		for _, p := range reviewRoutes {
			check(p, c.review)
		}
	}
}

func TestWhoMayKick(t *testing.T) {
	srv, store, _, _ := kickServer(t)
	for _, path := range kickRoutes {
		for token, want := range map[string]int{"": 401, "nope": 401, "rva_nope": 401, "tok": 403} {
			if code, _ := postKick(srv, path, token, ""); code != want {
				t.Errorf("%s with %q: %d, want %d", path, token, code, want)
			}
		}
	}
	if kicks, _ := store.Kicks(time.Time{}); len(kicks) != 0 {
		t.Errorf("a refused kick was stored: %v", kicks)
	}
}

func TestAKickIsTheSignedInPersons(t *testing.T) {
	srv, store, _, _ := kickServer(t)
	for _, body := range []string{`{"by":"bob@example.com"}`, `{"by":"alice"}`, `{"by":7}`, `nonsense`, `{"by":"` + strings.Repeat("a", 5000) + `"}`} {
		if code, _ := postKick(srv, kickRoutes[0], "rva_tok", body); code != 400 {
			t.Errorf("%.40s: %d, want 400", body, code)
		}
	}
	if kicks, _ := store.Kicks(time.Time{}); len(kicks) != 0 {
		t.Fatalf("a refused kick was stored: %v", kicks)
	}
	if code, out := postKick(srv, kickRoutes[0], "rva_tok", `{"by":"Alice@Example.com"}`); code != 202 || out["outcome"] != "accepted" {
		t.Errorf("%d %v", code, out)
	}
	if code, out := postKick(srv, kickRoutes[0], "rva_tok", "{}"); code != 202 || out["outcome"] != "already_coming" {
		t.Errorf("%d %v", code, out)
	}
	if kicks, _ := store.Kicks(time.Time{}); len(kicks) != 1 || kicks[0].By != "alice@example.com" {
		t.Errorf("%+v", kicks)
	}
}

// Without a Google client nothing is different from a service without tokens, but the scheduler's list.
func TestSignInOff(t *testing.T) {
	results := filepath.Join(sampleDir, "results")
	_, store := setsServer(t, results, "tok")
	half := signInConfig
	half.ClientSecret = ""
	plain := signInConfig
	plain.PublicURL = "http://reviews.example.com"
	for name, c := range map[string]auth.Config{"nothing set": {}, "only the public URL": {PublicURL: "https://reviews.example.com"}, "no secret": half, "not https": plain} {
		var logged bytes.Buffer
		before := log.Writer()
		log.SetOutput(&logged)
		srv := New(store, nil, []string{"acme"}, Config{ChunkResultsDir: results, SignIn: c})
		log.SetOutput(before)
		if n := strings.Count(logged.String(), "sign-in is off"); n != 1 {
			t.Errorf("%s: logged %d times: %s", name, n, &logged)
		}
		for _, a := range []string{"", "Bearer rva_tok", "Bearer tok", "Bearer ", "Bearer"} {
			for _, p := range append([]string{"/api/sets"}, reviewRoutes...) {
				if rec := getAuth(t, srv, p, a); rec.Code != 404 || !strings.Contains(rec.Body.String(), "not configured") {
					t.Errorf("%s: GET %s with %q: %d %s", name, p, a, rec.Code, rec.Body)
				}
			}
		}
		for _, p := range kickRoutes {
			if code, _ := postKick(srv, p, "rva_tok", ""); code != 404 {
				t.Errorf("%s: POST %s: %d, want 404", name, p, code)
			}
		}
		for _, p := range []string{"/mcp", "/oauth/token", "/oauth/register", "/oauth/authorize"} { // as any address it doesn't have
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, httptest.NewRequest("POST", p, nil))
			if rec.Code != 405 {
				t.Errorf("%s: POST %s: %d, want 405", name, p, rec.Code)
			}
		}
		// The scheduler reads its list, and that's all its token does.
		srv = New(store, nil, []string{"acme"}, Config{ChunkResultsDir: results, ResultsAPIToken: "tok", SignIn: c})
		for a, want := range map[string]int{"Bearer tok": 200, "": 401, "Bearer rva_tok": 401} {
			if rec := getAuth(t, srv, "/api/sets", a); rec.Code != want {
				t.Errorf("%s: the list with %q: %d, want %d", name, a, rec.Code, want)
			}
		}
		for _, p := range reviewRoutes {
			if rec := getAuth(t, srv, p, "Bearer tok"); rec.Code != 404 {
				t.Errorf("%s: GET %s with the scheduler's token: %d", name, p, rec.Code)
			}
		}
	}
}

// Only reviews and kicks need a sign-in.
func TestOpenPagesStayOpen(t *testing.T) {
	srv, _ := setsServer(t, filepath.Join(sampleDir, "results"), "tok")
	for _, p := range []string{"/", "/nag", "/me?user=alice", "/metrics", "/api/prs/acme/web/17/chunks"} {
		if rec := getAuth(t, srv, p, ""); rec.Code == 401 || rec.Code == 403 || rec.Code == 302 {
			t.Errorf("GET %s: %d", p, rec.Code)
		}
	}
}

func TestABrowserIsSentToSignIn(t *testing.T) {
	srv, store := setsServer(t, filepath.Join(sampleDir, "results"), "tok")
	get := func(path string, set func(*http.Request)) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Accept", "text/html,*/*")
		set(req)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
	rec := get("/api/sets/ABC-123?format=md", func(*http.Request) {})
	if rec.Code != 302 || rec.Header().Get("Location") != "/auth/google/login?next=%2Fapi%2Fsets%2FABC-123%3Fformat%3Dmd" {
		t.Errorf("%d %s", rec.Code, rec.Header().Get("Location"))
	}
	session := "a-session"
	if err := store.AddSession(sha("a-session"), "sample alice@example.com", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	cookie := func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: "__Host-reviews_session", Value: session})
	}
	if rec = get("/api/sets/ABC-123", cookie); rec.Code != 200 {
		t.Errorf("signed in: %d", rec.Code)
	}
	// The same cookie kicks nothing: another site's page could have made the browser send it.
	req := httptest.NewRequest("POST", kickRoutes[0], nil)
	cookie(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Errorf("a kick with a cookie: %d, want 401", rec.Code)
	}
	req = httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	cookie(req)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Errorf("MCP with a cookie: %d, want 401", rec.Code)
	}
}

func rpc(t *testing.T, srv *Server, token, body string, head map[string]string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest("POST", "/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range head {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	var out map[string]any
	json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// tool calls one tool as alice and returns its text and whether it failed.
func tool(t *testing.T, srv *Server, name string, args any) (string, bool) {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 7, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	code, out := rpc(t, srv, "rva_tok", string(raw), nil)
	res, ok := out["result"].(map[string]any)
	if code != 200 || !ok {
		t.Fatalf("%s %v: %d %v", name, args, code, out)
	}
	return res["content"].([]any)[0].(map[string]any)["text"].(string), res["isError"].(bool)
}

func TestMCPProtocol(t *testing.T) {
	srv, _, _, _ := kickServer(t)
	for _, c := range []struct {
		token, body string
		head        map[string]string
		code        int
		want        string
	}{
		{"", `{"jsonrpc":"2.0","id":1,"method":"initialize"}`, nil, 401, ""},
		{"tok", `{"jsonrpc":"2.0","id":1,"method":"initialize"}`, nil, 401, ""}, // the scheduler's
		{"rva_tok", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`, nil, 200, `"protocolVersion":"2025-06-18"`},
		{"rva_tok", `{"jsonrpc":"2.0","id":"a","method":"initialize","params":{"protocolVersion":"2099-01-01"}}`, map[string]string{"MCP-Protocol-Version": "2099-01-01"}, 200, `"protocolVersion":"2025-11-25"`},
		{"rva_tok", `{"jsonrpc":"2.0","method":"notifications/initialized"}`, nil, 202, ""},
		{"rva_tok", `{"jsonrpc":"2.0","id":2,"method":"ping"}`, map[string]string{"MCP-Protocol-Version": "2025-11-25"}, 200, `"result":{}`},
		{"rva_tok", `{"jsonrpc":"2.0","id":2,"method":"ping"}`, map[string]string{"MCP-Protocol-Version": "1999-01-01"}, 400, "unsupported"},
		{"rva_tok", `{"jsonrpc":"2.0","id":2,"method":"ping"}`, map[string]string{"Origin": "https://evil.example"}, 403, ""},
		{"rva_tok", `{"jsonrpc":"2.0","id":2,"method":"ping"}`, map[string]string{"Origin": "https://reviews.example.com"}, 200, ""},
		{"rva_tok", `{"jsonrpc":"2.0","id":3,"method":"resources/list"}`, nil, 200, "-32601"},
		{"rva_tok", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"nope"}}`, nil, 200, "-32602"},
		{"rva_tok", `[{"jsonrpc":"2.0","id":3,"method":"ping"}]`, nil, 400, "-32700"},
		{"rva_tok", `{`, nil, 400, "-32700"},
	} {
		code, out := rpc(t, srv, c.token, c.body, c.head)
		raw, _ := json.Marshal(out)
		if code != c.code || !strings.Contains(string(raw), c.want) {
			t.Errorf("%s %s %v: %d %s, want %d with %s", c.token, c.body, c.head, code, raw, c.code, c.want)
		}
	}
	for _, m := range []string{"GET", "DELETE"} {
		req := httptest.NewRequest(m, "/mcp", nil)
		req.Header.Set("Authorization", "Bearer rva_tok")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != 405 {
			t.Errorf("%s /mcp: %d, want 405", m, rec.Code)
		}
	}
}

func TestMCPToolsAnswerLikeTheRoutes(t *testing.T) {
	srv, _, _, _ := kickServer(t)
	for _, c := range []struct {
		tool string
		args map[string]any
		path string
	}{
		{"list_sets", nil, "/api/sets"},
		{"list_sets", map[string]any{"ticket": "abc-123"}, "/api/sets?ticket=abc-123"},
		{"list_sets", map[string]any{"ticket": ""}, "/api/sets?ticket="},
		{"get_review", map[string]any{"set": "ABC-123", "chunks": true}, "/api/sets/ABC-123"},
		{"get_review", map[string]any{"set": "ABC-123"}, "/api/sets/ABC-123?chunks=false"},
		{"get_review", map[string]any{"ticket": "abc-123", "format": "md"}, "/api/sets/ABC-123?format=md"},
		{"get_review", map[string]any{"repository": "acme/web", "number": 17}, "/api/prs/acme/web/17/review?chunks=false"},
		{"get_review", map[string]any{"set": "ABC-130"}, "/api/sets/ABC-130"},                                 // running: a 404 over REST
		{"get_review", map[string]any{"repository": "acme/web", "number": 21}, "/api/prs/acme/web/21/review"}, // none yet
	} {
		text, failed := tool(t, srv, c.tool, c.args)
		if want := getAuth(t, srv, c.path, "Bearer rva_tok").Body.String(); failed || text != want {
			t.Errorf("%s %v: failed %v\n%.300s\nwant\n%.300s", c.tool, c.args, failed, text, want)
		}
	}
	if text, _ := tool(t, srv, "get_review", map[string]any{"set": "ABC-123"}); !strings.Contains(text, `"chunks":null`) || !strings.Contains(text, `"findings":[{`) {
		t.Errorf("without chunks: %.300s", text)
	}
	for _, args := range []map[string]any{{}, {"set": "a", "ticket": "ABC-1"}, {"repository": "acme/web"}, {"number": 3}, {"repository": "web", "number": 3},
		{"repository": "../x", "number": 3}, {"set": "../x"}, {"set": 5}, {"set": "ABC-123", "format": "xml"}, {"set": "ABC-123", "who": "bob"}} {
		if text, failed := tool(t, srv, "get_review", args); !failed {
			t.Errorf("%v: %.200s", args, text)
		}
	}
}

func TestMCPKick(t *testing.T) {
	srv, store, _, _ := kickServer(t)
	if text, failed := tool(t, srv, "kick_review", map[string]any{"set": "web-21", "by": "bob@example.com"}); !failed || !strings.Contains(text, `no argument "by"`) {
		t.Errorf("by: %v %s", failed, text)
	}
	if text, failed := tool(t, srv, "kick_review", map[string]any{"set": "NOPE-1"}); !failed || !strings.Contains(text, "review channel") {
		t.Errorf("not posted: %v %s", failed, text)
	}
	if kicks, _ := store.Kicks(time.Time{}); len(kicks) != 0 {
		t.Fatalf("stored: %+v", kicks)
	}
	for i, want := range []string{"accepted", "already_coming"} {
		if text, failed := tool(t, srv, "kick_review", map[string]any{"repository": "acme/web", "number": 21}); failed || !strings.Contains(text, `"outcome":"`+want+`"`) {
			t.Errorf("kick %d: %v %s", i, failed, text)
		}
	}
	if text, failed := tool(t, srv, "kick_review", map[string]any{"set": "api-52"}); failed || !strings.Contains(text, `"outcome":"current"`) {
		t.Errorf("current: %v %s", failed, text)
	}
	if kicks, _ := store.Kicks(time.Time{}); len(kicks) != 1 || kicks[0].By != "alice@example.com" {
		t.Errorf("%+v", kicks)
	}
	if text, failed := tool(t, srv, "get_review", map[string]any{"set": "web-21"}); failed || !strings.Contains(text, `"status":"pending"`) {
		t.Errorf("after the kick: %v %s", failed, text)
	}
}

// A signed-in person can't write a log line that says someone else kicked.
func TestAPathCantForgeALogLine(t *testing.T) {
	srv, _ := setsServer(t, filepath.Join(sampleDir, "results"), "tok")
	var logged bytes.Buffer
	before := log.Writer()
	log.SetOutput(&logged)
	defer log.SetOutput(before)
	getAuth(t, srv, "/api/sets/x%0Akick:%20set%20web-21%20by%20%22bob@example.com%22", "Bearer rva_tok")
	if strings.Contains(logged.String(), "\nkick: ") {
		t.Errorf("forged: %s", logged.String())
	}
}
