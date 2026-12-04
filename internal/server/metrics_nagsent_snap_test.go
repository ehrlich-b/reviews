package server

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/nag"
	"github.com/ehrlich-b/reviews/internal/reviewsposted"
)

// The snapshot tests replay a deployment's database snapshot through /metrics. They need two private files and skip
// without them:
//   - REVIEWS_SNAPSHOT: a copy of the deployment's SQLite database.
//   - REVIEWS_SNAPSHOT_EXPECTED: a JSON file (snapCase) with the deployment's settings at the snapshot and the series
//     values counted by hand from the snapshot's nag_plan and nag_log.
// NAG_LIVE_ALLOWLIST isn't in a snapshot: everyone with a Slack mapping is allowed. Risk tiers aren't either, so the
// plan is without them.

// snapCase is the REVIEWS_SNAPSHOT_EXPECTED file.
type snapCase struct {
	At            time.Time          `json:"at"`             // when the snapshot was taken
	Since         string             `json:"since"`          // NAG_REVIEWS_SINCE, YYYY-MM-DD
	PolicyRepos   []string           `json:"policy_repos"`   // NAG_POLICY_REPOS
	AdminLogin    string             `json:"admin_login"`    // NAG_ADMIN_LOGIN
	TeamsOff      string             `json:"teams_off"`      // NAG_TEAMS_OFF
	ThresholdDays int                `json:"threshold_days"` // NAG_THRESHOLD_DAYS
	SplitTimes    []time.Time        `json:"split_times"`    // more times at which the SLA split must sum exactly
	Series        map[string]float64 `json:"series"`         // series at At
	NextDay       map[string]float64 `json:"next_day"`       // series a day after At, with no new DM in the data
}

// snapServer opens a copy of the snapshot with the deployment's settings (live mode, daily cadence) and the
// #reviews posts the snapshot holds.
func snapServer(t *testing.T) (*Server, snapCase) {
	t.Helper()
	src, exp := os.Getenv("REVIEWS_SNAPSHOT"), os.Getenv("REVIEWS_SNAPSHOT_EXPECTED")
	if src == "" || exp == "" {
		t.Skip("set REVIEWS_SNAPSHOT (a database snapshot) and REVIEWS_SNAPSHOT_EXPECTED (its expectations) to run")
	}
	var c snapCase
	raw, err := os.ReadFile(exp)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatalf("%s: %v", exp, err)
	}
	in, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	dir := t.TempDir()
	path := filepath.Join(dir, "snap.db")
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, in); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	posted, err := reviewsposted.Posted(store)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for k, at := range posted {
		lines = append(lines, k+" "+at.UTC().Format(time.RFC3339))
	}
	sort.Strings(lines)
	pf := filepath.Join(dir, "posted.txt")
	if err := os.WriteFile(pf, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	maps, err := store.ListSlackMappings()
	if err != nil {
		t.Fatal(err)
	}
	allow := map[string]bool{}
	for _, m := range maps {
		allow[m.GithubUsername] = true
	}
	since, err := time.ParseInLocation("2006-01-02", c.Since, nag.Location(""))
	if err != nil {
		t.Fatalf("since: %v", err)
	}
	st := nag.Settings{Mode: nag.Live, Cadence: nag.Daily, AdminLogin: c.AdminLogin, Allowlist: allow, PublicURL: "https://reviews.example.com",
		TeamsOff: nag.ParseTeamsOff(c.TeamsOff)}
	s := &Server{store: store, dm: &fakeSlack{}, nagSettings: st, nagThresholdDays: c.ThresholdDays, policyRepos: c.PolicyRepos,
		publicURL: "https://reviews.example.com", posted: &postedGate{path: pf, since: since, store: store},
		fullSyncOK: c.At.Add(-8 * time.Minute)}
	return s, c
}

// scrape is the /metrics series writeStatsMetrics writes at now, by their full name with labels.
func scrape(t *testing.T, s *Server, now time.Time) map[string]float64 {
	t.Helper()
	var b strings.Builder
	if err := s.writeStatsMetrics(&b, now); err != nil {
		t.Fatal(err)
	}
	return parseSeries(t, b.String())
}

func parseSeries(t *testing.T, text string) map[string]float64 {
	t.Helper()
	out := map[string]float64{}
	sc := bufio.NewScanner(strings.NewReader(text))
	for sc.Scan() {
		line := sc.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		i := strings.LastIndexByte(line, ' ')
		v, err := strconv.ParseFloat(line[i+1:], 64)
		if err != nil {
			t.Fatalf("series %q: %v", line, err)
		}
		if _, dup := out[line[:i]]; dup {
			t.Fatalf("series %s written twice", line[:i])
		}
		out[line[:i]] = v
	}
	return out
}

// sumOf adds every series named name (any labels).
func sumOf(m map[string]float64, name string) float64 {
	n := 0.0
	for k, v := range m {
		if k == name || strings.HasPrefix(k, name+"{") {
			n += v
		}
	}
	return n
}

func dumpSeries(m map[string]float64, prefixes ...string) string {
	var keys []string
	for k := range m {
		for _, p := range prefixes {
			if strings.HasPrefix(k, p) {
				keys = append(keys, k)
			}
		}
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "%s %g\n", k, m[k])
	}
	return b.String()
}

// At the snapshot, every series in the expectations file has its counted value.
func TestSnapshotNagSentSeries(t *testing.T) {
	s, c := snapServer(t)
	m := scrape(t, s, c.At)
	checkSeries(t, m, c.Series)
	if t.Failed() {
		t.Log("\n" + dumpSeries(m, "reviews_nag_sent", "reviews_sla_waiting_nag_prs", "reviews_first_review_sla_waiting_prs"))
	}
}

func checkSeries(t *testing.T, m, want map[string]float64) {
	t.Helper()
	if len(want) == 0 {
		t.Fatal("the expectations file lists no series")
	}
	for k, v := range want {
		if got, ok := m[k]; !ok || got != v {
			t.Errorf("%s = %v (present %v), want %v", k, got, ok, v)
		}
	}
}

// The split sums to reviews_first_review_sla_waiting_prs{business_hours="4"} exactly, at the snapshot and at the
// other times the expectations file lists.
func TestSnapshotSLASplitSums(t *testing.T) {
	s, c := snapServer(t)
	for _, at := range append([]time.Time{c.At}, c.SplitTimes...) {
		s.slaPlan = nil
		// The sync keeps succeeding, so the gate is open and the split classifies against a real plan (not gate-closed).
		s.fullSyncOK = at.Add(-4 * time.Minute)
		for _, r := range s.policyRepos {
			s.store.SetSyncState(r, at.Add(-4*time.Minute).UTC().Format(time.RFC3339))
		}
		m := scrape(t, s, at)
		want := m[`reviews_first_review_sla_waiting_prs{business_hours="4"}`]
		if m[`reviews_sla_waiting_nag_prs{status="held",reason="gate-closed"}`] > 0 || m[`reviews_sla_waiting_nag_prs{status="held",reason="unplanned"}`] > 0 {
			t.Errorf("%s: gate-closed or unplanned with the gate open\n%s", at.Format(time.RFC3339), dumpSeries(m, "reviews_sla_waiting_nag_prs"))
		}
		if got := sumOf(m, "reviews_sla_waiting_nag_prs"); got != want || want == 0 {
			t.Errorf("%s: split sums to %v, SLA waiting is %v\n%s", at.Format(time.RFC3339), got, want,
				dumpSeries(m, "reviews_sla_waiting_nag_prs"))
		}
	}
}

// A day later with no new DM in the data: the expectations file's next_day series.
func TestSnapshotNagSentNextDay(t *testing.T) {
	s, c := snapServer(t)
	checkSeries(t, scrape(t, s, c.At.Add(24*time.Hour)), c.NextDay)
}
