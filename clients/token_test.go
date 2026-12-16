// Package clients holds programs for people who call the service. They are no part of it.
package clients

import (
	"bufio"
	"bytes"
	"errors"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/auth"
	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/fakegoogle"
	"github.com/ehrlich-b/reviews/internal/sample"
	"github.com/ehrlich-b/reviews/internal/server"
)

var hidden = regexp.MustCompile(`type="hidden" name="([^"]+)" value="([^"]*)"`)

// browse is a person in a browser: it opens the address, signs in as account and gives answer on the approval page.
func browse(t *testing.T, address, account, answer string) string {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar, Timeout: 10 * time.Second, CheckRedirect: func(r *http.Request, _ []*http.Request) error {
		if r.URL.Path == "/auth" {
			r.URL.RawQuery += "&account=" + account
		}
		return nil
	}}
	read := func(res *http.Response, err error) (string, *url.URL) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		return string(raw), res.Request.URL
	}
	page, at := read(c.Get(address))
	form := url.Values{"answer": {answer}}
	for _, m := range hidden.FindAllStringSubmatch(page, -1) {
		form.Set(m[1], html.UnescapeString(m[2]))
	}
	if len(form) == 1 {
		return page // no approval page
	}
	if !strings.Contains(page, "reviews-token on ") {
		t.Errorf("the page doesn't name the program: %s", page)
	}
	page, _ = read(c.PostForm(at.Scheme+"://"+at.Host+at.Path, form))
	return page
}

func TestReviewsToken(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3")
	}
	dir := t.TempDir()
	store, err := db.Open(filepath.Join(dir, "reviews.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := sample.Load(store, "../testdata/sample/prs.json"); err != nil {
		t.Fatal(err)
	}
	if err := sample.SignIn(store, "alice@example.com", "rva_sample"); err != nil {
		t.Fatal(err)
	}
	var google *fakegoogle.Google
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { google.ServeHTTP(w, r) }))
	defer provider.Close()
	if google, err = fakegoogle.New(provider.URL); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var skew time.Duration
	later := func(d time.Duration) { mu.Lock(); skew += d; mu.Unlock() }
	now := func() time.Time { mu.Lock(); defer mu.Unlock(); return time.Now().Add(skew) }
	google.Now = now
	refreshes, lose := 0, false
	site := httptest.NewUnstartedServer(nil)
	here := "http://" + site.Listener.Addr().String()
	srv := server.New(store, nil, []string{"acme"}, server.Config{ChunkResultsDir: "../testdata/sample/results", SignIn: auth.Config{
		ClientID: "id", ClientSecret: "secret", Domain: "example.com", PublicURL: here, Issuer: provider.URL, Now: now}})
	site.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth/token" {
			raw, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(raw))
			if bytes.Contains(raw, []byte("grant_type=refresh_token")) {
				mu.Lock()
				refreshes++
				lost := lose
				lose = false
				mu.Unlock()
				if lost { // the service did it and the answer never arrives
					srv.ServeHTTP(httptest.NewRecorder(), r)
					panic(http.ErrAbortHandler)
				}
			}
		}
		srv.ServeHTTP(w, r)
	})
	site.Start()
	defer site.Close()

	// No browser is on the path: the test opens the address the program prints.
	program := quick(t)
	start := func(args ...string) (*exec.Cmd, *bytes.Buffer, *bufio.Reader) {
		cmd := exec.Command(python, append([]string{program}, args...)...)
		cmd.Env = []string{"REVIEWS_URL=" + site.URL, "XDG_CONFIG_HOME=" + dir, "PATH=" + dir, "HOME=" + dir}
		var out bytes.Buffer
		cmd.Stdout = &out
		errs, err := cmd.StderrPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		return cmd, &out, bufio.NewReader(errs)
	}
	end := func(cmd *exec.Cmd, errs *bufio.Reader) (int, string) {
		said, _ := io.ReadAll(errs)
		var bad *exec.ExitError
		if err := cmd.Wait(); err != nil && !errors.As(err, &bad) {
			t.Fatal(err)
		}
		return cmd.ProcessState.ExitCode(), string(said)
	}
	run := func(args ...string) (int, string, string) {
		cmd, out, errs := start(args...)
		code, said := end(cmd, errs)
		return code, out.String(), said
	}
	signIn := func(account, answer string) (int, string, string) {
		cmd, out, errs := start()
		for {
			line, err := errs.ReadString('\n')
			if err != nil {
				t.Fatalf("no address to open: %v", err)
			}
			if strings.HasPrefix(line, "http") {
				browse(t, strings.TrimSpace(line), account, answer)
				break
			}
		}
		code, said := end(cmd, errs)
		return code, out.String(), said
	}
	works := func(token string) int {
		r, _ := http.NewRequest("GET", site.URL+"/api/sets", nil)
		r.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token))
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}

	if code, out, said := run("--no-login"); code != 3 || out != "" || !strings.Contains(said, "sign in") {
		t.Fatalf("nobody signed in: %d %q %q", code, out, said)
	}
	if code, out, said := signIn("alice", "deny"); code != 3 || out != "" || !strings.Contains(said, "not signed in") {
		t.Fatalf("refused: %d %q %q", code, out, said)
	}
	// While someone's sign-in is open, a script that can't sign in waits only as long as a refresh could take. That was 5
	// seconds once: shorter than a slow refresh, which then looked like a sign-in nobody was there for.
	open, _, errs := start()
	if _, err := errs.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	if code, out, said := run("--no-login"); code != 3 || out != "" || !strings.Contains(said, "another reviews-token") {
		t.Errorf("behind an open sign-in: %d %q %q", code, out, said)
	}
	open.Process.Kill()
	open.Wait()
	// The service's answer goes only to the address this sign-in is for.
	wait, out, errs := start()
	for at := ""; at == ""; {
		line, err := errs.ReadString('\n')
		if err != nil {
			t.Fatalf("no address to open: %v", err)
		}
		if strings.HasPrefix(line, "http") {
			at = strings.TrimSpace(line)
			u, _ := url.Parse(at)
			for _, q := range []string{"?code=x", "?code=x&state=", "?code=x&state=wrong", "?error=denied&state=wrong"} {
				res, err := http.Get(u.Query().Get("redirect_uri") + q)
				if err != nil {
					t.Fatal(err)
				}
				if res.Body.Close(); res.StatusCode != 404 {
					t.Errorf("a wrong answer %s: %d", q, res.StatusCode)
				}
			}
			browse(t, at, "alice", "approve")
		}
	}
	if code, said := end(wait, errs); code != 0 || works(out.String()) != 200 {
		t.Errorf("the real answer after wrong ones: %d %q", code, said)
	}
	if code, _, said := run("--logout"); code != 0 {
		t.Fatalf("%d %q", code, said)
	}
	code, first, said := signIn("alice", "approve")
	if code != 0 || !regexp.MustCompile(`^rva_[A-Za-z0-9_-]+\n$`).MatchString(first) || works(first) != 200 {
		t.Fatalf("%d %q %q", code, first, said)
	}
	if !strings.Contains(said, "Signed in as alice@example.com.") {
		t.Errorf("it doesn't say whose sign-in it is: %s", said)
	}
	if strings.Contains(said, "rva_") || strings.Contains(said, "rvr_") {
		t.Errorf("a token is in the messages: %s", said)
	}
	kept, err := filepath.Glob(filepath.Join(dir, "reviews-token", "*.json"))
	if err != nil || len(kept) != 1 {
		t.Fatal(kept, err)
	}
	if st, _ := os.Stat(kept[0]); st.Mode().Perm() != 0o600 {
		t.Errorf("the file's mode is %v", st.Mode())
	}
	if _, again, _ := run("--no-login"); again != first || refreshes != 0 {
		t.Errorf("a token that still works was replaced")
	}

	// It runs out, and five scripts ask at once: one refresh, one answer.
	later(31 * time.Minute)
	expire(t, kept[0])
	var wg sync.WaitGroup
	got := make([]string, 5)
	for i := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, _ := func() ([]byte, error) {
				cmd := exec.Command(python, program, "--no-login")
				cmd.Env = []string{"REVIEWS_URL=" + site.URL, "XDG_CONFIG_HOME=" + dir, "PATH=" + dir, "HOME=" + dir}
				return cmd.Output()
			}()
			got[i] = string(out)
		}()
	}
	wg.Wait()
	for _, g := range got {
		if g != got[0] || g == first || works(g) != 200 {
			t.Errorf("at once: %q", got)
			break
		}
	}
	if refreshes != 1 {
		t.Errorf("%d refreshes, want 1", refreshes)
	}

	// The answer to a refresh is lost: asked again at once, so the sign-in outlives it.
	expire(t, kept[0])
	mu.Lock()
	lose = true
	mu.Unlock()
	if code, out, said := run("--no-login"); code != 0 || works(out) != 200 {
		t.Errorf("a lost answer: %d %q", code, said)
	}

	// Google is away: the sign-in is kept for later.
	later(25 * time.Hour)
	expire(t, kept[0])
	google.Do(func() { google.Down = true })
	if code, out, said := run("--no-login"); code != 1 || out != "" || !strings.Contains(said, "503") {
		t.Errorf("Google away: %d %q %q", code, out, said)
	}
	google.Do(func() { google.Down = false })
	if code, out, said := run("--no-login"); code != 0 || works(out) != 200 {
		t.Errorf("Google back: %d %q %q", code, out, said)
	}

	// Off the team: the next refresh is refused, and a person is asked for.
	if err := store.RemoveTeamMembership("sample", "alice"); err != nil {
		t.Fatal(err)
	}
	expire(t, kept[0])
	if code, out, _ := run("--no-login"); code != 3 || out != "" {
		t.Errorf("off the team: %d %q", code, out)
	}
	if err := store.AddTeamMembership("sample", "alice"); err != nil {
		t.Fatal(err)
	}
	code, last, said := signIn("alice", "approve")
	if code != 0 || works(last) != 200 {
		t.Fatalf("back on it: %d %q", code, said)
	}
	if code, _, said := run("--logout"); code != 0 || works(last) != 401 {
		t.Errorf("signed out: %d %q", code, said)
	}
	if code, _, _ := run("--no-login"); code != 3 {
		t.Errorf("after signing out: %d", code)
	}
	for _, raw := range []string{"", "[]", `{"access":"rva_x","refresh":"rvr_x","expires":"soon"}`, `{"access":7,"expires":9e99}`} {
		if err := os.WriteFile(kept[0], []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		if code, out, said := run("--no-login"); code != 3 || out != "" || strings.Contains(said, "Traceback") {
			t.Errorf("a damaged file %q: %d %q %q", raw, code, out, said)
		}
	}
}

var expires = regexp.MustCompile(`"expires": [0-9.e+]+`)

// expire makes the program think its access token ran out.
func expire(t *testing.T, path string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !expires.Match(raw) {
		t.Fatalf("no expiry in the file")
	}
	if err := os.WriteFile(path, expires.ReplaceAll(raw, []byte(`"expires": 0`)), 0o600); err != nil {
		t.Fatal(err)
	}
}
