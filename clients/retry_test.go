package clients

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// quick is a copy of the program that waits a tenth as long, so its tests take seconds.
func quick(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("reviews-token")
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	for old, short := range map[string]string{`"timeout": 25}`: `"timeout": 2.5}`, "RETRY_PAUSE = 5 ": "RETRY_PAUSE = 0.5 ", "LOCK_WAIT = 90 ": "LOCK_WAIT = 9 "} {
		if strings.Count(s, old) != 1 {
			t.Fatalf("%q isn't there once", old)
		}
		s = strings.Replace(s, old, short, 1)
	}
	path := filepath.Join(t.TempDir(), "reviews-token")
	if err := os.WriteFile(path, []byte(s), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

// All tries of a refresh fit in the time the service takes a used token again, and a second run waits for all of them.
func TestTheWaitsFitTogether(t *testing.T) {
	out, err := exec.Command("python3", "-c", `import runpy
m = runpy.run_path("reviews-token")
print(m["REFRESH"]["tries"] * m["REFRESH"]["timeout"] + (m["REFRESH"]["tries"] - 1) * m["RETRY_PAUSE"], m["LOCK_WAIT"])`).Output()
	if err != nil {
		t.Skip("no python3: ", err)
	}
	var longest, lock int
	if _, err := fmt.Sscan(string(out), &longest, &lock); err != nil {
		t.Fatal(err)
	}
	if longest >= lock || longest >= 120 { // refreshAgain in internal/auth
		t.Errorf("a refresh can take %d s, another run waits %d s and the service 120 s", longest, lock)
	}
}

// A refresh whose answer doesn't arrive, against a service that takes a used token again for a tenth of the real time.
func TestARefreshThatGoesWrong(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3")
	}
	program := quick(t)
	for _, c := range []struct {
		name   string
		slow   time.Duration // each answer takes this long
		lose   int           // the service does this many refreshes whose answers are lost
		status int           // what a proxy says instead; 0: the connection breaks
		down   time.Duration // and then nothing answers for this long
		runs   int
		want   int
	}{
		{"lost once", 0, 1, 0, 0, 1, 0},
		{"lost, then a restart", 0, 1, 0, 700 * time.Millisecond, 1, 0},
		{"lost twice", 0, 2, 0, 0, 1, 0},
		{"a proxy's 502", 0, 1, 502, 0, 1, 0},
		{"a proxy's 504", 0, 1, 504, 0, 1, 0},
		{"the service's 503", 0, 1, 503, 0, 1, 1}, // it says when to come back: not at once
		{"slow, with two runs", 1200 * time.Millisecond, 0, 0, 0, 2, 0},
		{"never", 0, 9, 0, 0, 1, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			var mu sync.Mutex
			used := map[string]time.Time{}
			lose, downUntil := c.lose, time.Time{}
			site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				form, _ := url.ParseQuery(string(raw))
				time.Sleep(c.slow)
				mu.Lock()
				defer mu.Unlock()
				if time.Now().Before(downUntil) {
					panic(http.ErrAbortHandler)
				}
				tok := form.Get("refresh_token")
				if at, ok := used[tok]; ok && time.Since(at) > 12*time.Second {
					w.WriteHeader(400)
					io.WriteString(w, `{"error":"invalid_grant"}`)
					return
				} else if !ok {
					used[tok] = time.Now()
				}
				if lose > 0 {
					lose--
					downUntil = time.Now().Add(c.down)
					if c.status == 0 {
						panic(http.ErrAbortHandler)
					}
					w.WriteHeader(c.status)
					return
				}
				json.NewEncoder(w).Encode(map[string]any{"access_token": "rva_new", "refresh_token": tok + "x", "expires_in": 1800})
			}))
			defer site.Close()
			dir := t.TempDir()
			state := filepath.Join(dir, "reviews-token", url.QueryEscape(strings.TrimPrefix(site.URL, "http://"))+".json")
			if err := os.MkdirAll(filepath.Dir(state), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(state, []byte(`{"access":"rva_old","refresh":"rvr_1","client":"c","expires":0}`), 0o600); err != nil {
				t.Fatal(err)
			}
			var wg sync.WaitGroup
			for range c.runs {
				wg.Go(func() {
					cmd := exec.Command(python, program, "--no-login")
					cmd.Env = []string{"REVIEWS_URL=" + site.URL, "XDG_CONFIG_HOME=" + dir, "PATH=" + dir, "HOME=" + dir}
					var out, errs bytes.Buffer
					cmd.Stdout, cmd.Stderr = &out, &errs
					cmd.Run()
					if got := cmd.ProcessState.ExitCode(); got != c.want || (got == 0) != (out.String() == "rva_new\n") {
						t.Errorf("exit %d, want %d: %q %q", got, c.want, out.String(), errs.String())
					}
				})
			}
			wg.Wait()
			mu.Lock() // the service may still be at a try the program gave up on
			defer mu.Unlock()
			if len(used) != 1 {
				t.Errorf("more than one refresh token was used: %d", len(used))
			}
		})
	}
}

// Tokens don't follow a redirect to another host.
func TestARedirectGetsNoTokens(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3")
	}
	program := quick(t)
	for _, code := range []int{301, 302, 303, 307, 308} {
		var mu sync.Mutex
		seen := ""
		other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			seen += r.RequestURI + string(raw)
			mu.Unlock()
			io.WriteString(w, "{}")
		}))
		site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			w.Header().Set("Location", other.URL+"/x")
			w.WriteHeader(code)
		}))
		dir := t.TempDir()
		state := filepath.Join(dir, "reviews-token", url.QueryEscape(strings.TrimPrefix(site.URL, "http://"))+".json")
		os.MkdirAll(filepath.Dir(state), 0o700)
		if err := os.WriteFile(state, []byte(`{"access":"rva_secret","refresh":"rvr_secret","client":"c","expires":0}`), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(python, program, "--no-login")
		cmd.Env = []string{"REVIEWS_URL=" + site.URL, "XDG_CONFIG_HOME=" + dir, "PATH=" + dir, "HOME=" + dir}
		out, _ := cmd.Output()
		if cmd.ProcessState.ExitCode() != 1 || len(out) > 0 || strings.Contains(seen, "secret") {
			t.Errorf("%d: exit %d, %q, the other host saw %q", code, cmd.ProcessState.ExitCode(), out, seen)
		}
		site.Close()
		other.Close()
	}
}
