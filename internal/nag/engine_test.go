package nag

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
)

// fakeSlack records every DM instead of sending it.
type fakeSlack struct{ sent []string }

func (f *fakeSlack) SendDM(userID, text string) error {
	f.sent = append(f.sent, userID+": "+text)
	return nil
}

func (f *fakeSlack) to() []string {
	var out []string
	for _, s := range f.sent {
		out = append(out, s[:strings.Index(s, ":")])
	}
	return out
}

func testStore(t *testing.T) *db.Store {
	t.Helper()
	s, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// Tuesday 2026-11-03 14:00 in New York: inside everyone's window.
var tuesday2pm = time.Date(2026, 11, 3, 19, 0, 0, 0, time.UTC)

func people(logins ...string) map[string]Person {
	p := map[string]Person{}
	for _, l := range logins {
		p[l] = Person{SlackID: "U-" + l, TZ: "America/New_York"}
	}
	return p
}

func entriesFor(recipients ...string) []Entry {
	var out []Entry
	for i, r := range recipients {
		out = append(out, Entry{Recipient: r, Repo: "acme/catalog", Number: 100 + i, Court: "reviewer",
			Role: "routed", Reason: "needs first review", Since: tuesday2pm.Add(-48 * time.Hour)})
	}
	return out
}

func settings(mode Mode, allow ...string) Settings {
	st := Settings{Mode: mode, AdminLogin: "admin-login", Allowlist: map[string]bool{}, PublicURL: "https://reviews.example.com"}
	for _, a := range allow {
		st.Allowlist[a] = true
	}
	return st
}

func run(t *testing.T, store *db.Store, slack *fakeSlack, st Settings, mode Mode, entries []Entry) Result {
	t.Helper()
	res := runAt(t, store, slack, st, mode, entries, tuesday2pm)
	// The admin's digest goes out between 17:00 and 18:00 New York.
	runAt(t, store, slack, st, mode, nil, tuesday2pm.Add(3*time.Hour+5*time.Minute))
	return res
}

func runAt(t *testing.T, store *db.Store, slack *fakeSlack, st Settings, mode Mode, entries []Entry, now time.Time) Result {
	t.Helper()
	tick := &Tick{Store: store, Sender: slack, Settings: st, Mode: mode, Now: now,
		RunID: fmt.Sprint(time.Now().UnixNano()), People: people("alice", "bob", "carol", "admin-login"), Reread: noChange}
	res, err := tick.Run(entries)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	return res
}

func TestModesSendOnlyWhatTheyAllow(t *testing.T) {
	plan := func() []Entry { return entriesFor("alice", "bob", "admin-login") }
	tests := []struct {
		name string
		mode Mode
		st   Settings
		want []string
	}{
		{"off sends nothing", Off, settings(Off), nil},
		{"shadow sends nothing", Shadow, settings(Shadow), nil},
		{"digest sends only to the admin", Digest, settings(Digest), []string{"U-admin-login"}},
		// and, at 17:05, the admin's own daily digest (the admin hears about stuck work in live too).
		{"live sends only to the allowlist", Live, settings(Live, "bob"), []string{"U-bob", "U-admin-login"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, slack := testStore(t), &fakeSlack{}
			res := run(t, store, slack, tt.st, tt.mode, plan())
			if got := strings.Join(slack.to(), ","); got != strings.Join(tt.want, ",") {
				t.Fatalf("sent to %q, want %q", got, strings.Join(tt.want, ","))
			}
			rows, _ := store.ListNagPlan("")
			if tt.mode == Off && len(rows) != 0 {
				t.Fatalf("off wrote %d plan rows", len(rows))
			}
			if tt.mode != Off && res.WouldDM != 3 {
				t.Fatalf("would DM %d, want 3", res.WouldDM)
			}
			// A second tick the same day sends nothing new.
			run(t, store, slack, tt.st, tt.mode, plan())
			if len(slack.sent) != len(tt.want) {
				t.Fatalf("second tick sent again: %v", slack.sent)
			}
		})
	}
}

func TestDigestListsWhoWouldBeTold(t *testing.T) {
	store, slack := testStore(t), &fakeSlack{}
	run(t, store, slack, settings(Digest), Digest, entriesFor("alice", "bob"))
	if len(slack.sent) != 1 || !strings.Contains(slack.sent[0], "alice:") || !strings.Contains(slack.sent[0], "bob:") {
		t.Fatalf("digest = %q", slack.sent)
	}
}

func TestPerTickCapAbortsAndTrips(t *testing.T) {
	store, slack := testStore(t), &fakeSlack{}
	var many []string
	for i := 0; i < MaxDMsPerTick+1; i++ {
		many = append(many, fmt.Sprintf("dev%d", i))
	}
	res := run(t, store, slack, settings(Live, many...), Live, entriesFor(many...))
	if res.Tripped == "" {
		t.Fatal("cap did not trip")
	}
	for _, s := range slack.sent {
		if !strings.HasPrefix(s, "U-admin-login:") {
			t.Fatalf("sent to someone other than the admin after a trip: %q", s)
		}
	}
	if v, _ := store.GetConfig(TrippedKey); v == "" {
		t.Fatal("trip not stored")
	}
	rows, _ := store.ListNagPlan("")
	for _, r := range rows {
		if r.WouldSend || r.SuppressedBy != "cap-abort" {
			t.Fatalf("row not aborted: %+v", r)
		}
	}
	m, why := settings(Live, "dev1").Effective(false, true, true)
	if m != Shadow || why != "circuit tripped" {
		t.Fatalf("tripped mode = %s (%s), want shadow", m, why)
	}
}

func TestPerDayCapAborts(t *testing.T) {
	store, slack := testStore(t), &fakeSlack{}
	var all []string
	for batch := 0; batch < 5; batch++ {
		for i := 0; i < 10; i++ {
			all = append(all, fmt.Sprintf("dev%d-%d", batch, i))
		}
	}
	st := settings(Live, all...)
	ps := people(all...)
	ps["one-too-many"] = Person{SlackID: "U-one-too-many"}
	st.Allowlist["one-too-many"] = true
	for batch := 0; batch < 4; batch++ {
		tick := &Tick{Store: store, Sender: slack, Settings: st, Mode: Live, Now: tuesday2pm.Add(time.Duration(batch) * time.Minute),
			RunID: fmt.Sprint("b", batch), People: ps, Reread: noChange}
		if res, _ := tick.Run(entriesFor(all[batch*10 : batch*10+10]...)); res.Tripped != "" {
			t.Fatalf("batch %d tripped early: %s", batch, res.Tripped)
		}
	}
	tick := &Tick{Store: store, Sender: slack, Settings: st, Mode: Live, Now: tuesday2pm.Add(5 * time.Minute),
		RunID: "last", People: ps, Reread: noChange}
	if res, _ := tick.Run(entriesFor("one-too-many")); res.Tripped == "" {
		t.Fatal("41st DM in a day did not trip")
	}
	if len(slack.sent) != 40 {
		t.Fatalf("sent %d DMs, want 40", len(slack.sent))
	}
}

// The daily cap counts DMs the mode sends. A shadow plan listing more than 40 people a day is normal (one DM
// per person, spread over everyone's slots) and must not trip the circuit that later blocks digest and live.
func TestShadowNeverTripsTheDailyCap(t *testing.T) {
	store, slack := testStore(t), &fakeSlack{}
	for batch := 0; batch < 6; batch++ {
		var who []string
		for i := 0; i < 10; i++ {
			who = append(who, fmt.Sprintf("dev%d-%d", batch, i))
		}
		if res := runAt(t, store, slack, settings(Shadow), Shadow, entriesFor(who...), tuesday2pm.Add(time.Duration(batch)*5*time.Minute)); res.Tripped != "" {
			t.Fatalf("shadow batch %d tripped: %s", batch, res.Tripped)
		}
	}
}

// In live, planned digests to people off the allowlist aren't DMs and don't use up the volunteers' cap.
func TestLiveCapCountsOnlyAllowlisted(t *testing.T) {
	store, slack := testStore(t), &fakeSlack{}
	for batch := 0; batch < 6; batch++ {
		var who []string
		for i := 0; i < 10; i++ {
			who = append(who, fmt.Sprintf("dev%d-%d", batch, i))
		}
		if res := runAt(t, store, slack, settings(Live, "alice"), Live, entriesFor(who...), tuesday2pm.Add(time.Duration(batch)*5*time.Minute)); res.Tripped != "" {
			t.Fatalf("batch %d tripped on people who are never DMed: %s", batch, res.Tripped)
		}
	}
	runAt(t, store, slack, settings(Live, "alice"), Live, entriesFor("alice"), tuesday2pm.Add(time.Hour))
	if got := strings.Join(slack.to(), ","); got != "U-alice" {
		t.Fatalf("sent to %q, want alice", got)
	}
}

// A tick that trips tells the admin, even though the trip it just stored makes the recheck read shadow.
func TestTripTellsTheAdmin(t *testing.T) {
	store, slack := testStore(t), &fakeSlack{}
	var many []string
	for i := 0; i < MaxDMsPerTick+1; i++ {
		many = append(many, fmt.Sprintf("dev%d", i))
	}
	st := settings(Live, many...)
	tick := &Tick{Store: store, Sender: slack, Settings: st, Mode: Live, Now: tuesday2pm, RunID: "r",
		People: people("admin-login"), Reread: noChange,
		Recheck: func() Mode {
			tripped, _ := store.GetConfig(TrippedKey)
			m, _ := st.Effective(false, tripped != "", true)
			return m
		}}
	res, err := tick.Run(entriesFor(many...))
	if err != nil || res.Tripped == "" {
		t.Fatalf("tripped %q, err %v", res.Tripped, err)
	}
	if got := strings.Join(slack.to(), ","); got != "U-admin-login" {
		t.Fatalf("trip notice sent to %q, want the admin", got)
	}
}

// Live never sends without the pre-send re-read: a tick built without one drops every entry.
func TestLiveNeedsReread(t *testing.T) {
	store, slack := testStore(t), &fakeSlack{}
	tick := &Tick{Store: store, Sender: slack, Settings: settings(Live, "alice"), Mode: Live, Now: tuesday2pm,
		RunID: "r", People: people("alice")}
	if _, err := tick.Run(entriesFor("alice")); err != nil {
		t.Fatal(err)
	}
	if len(slack.sent) != 0 {
		t.Fatalf("sent without a re-read: %v", slack.sent)
	}
}

func noChange([]Entry) (map[string]bool, error) { return map[string]bool{}, nil }

func TestFivePRsPerDM(t *testing.T) {
	store, slack := testStore(t), &fakeSlack{}
	var es []Entry
	for i := 0; i < 7; i++ {
		es = append(es, entriesFor("alice")[0])
		es[i].Number = 200 + i
	}
	run(t, store, slack, settings(Live, "alice"), Live, es)
	// alice's DM, then (17:05) the admin's daily digest.
	if len(slack.sent) != 2 || slack.to()[1] != "U-admin-login" || strings.Count(slack.sent[0], "acme/catalog#") != 5 || !strings.Contains(slack.sent[0], "and 2 more") {
		t.Fatalf("dm = %q", slack.sent)
	}
}

func TestRereadDropsChangedPRs(t *testing.T) {
	store, slack := testStore(t), &fakeSlack{}
	tick := &Tick{Store: store, Sender: slack, Settings: settings(Live, "alice", "bob"), Mode: Live, Now: tuesday2pm,
		RunID: "r1", People: people("alice", "bob"),
		Reread: func(es []Entry) (map[string]bool, error) { return map[string]bool{"acme/catalog#100": true}, nil }}
	if _, err := tick.Run(entriesFor("alice", "bob")); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(slack.to(), ","); got != "U-bob" {
		t.Fatalf("sent to %q, want only bob", got)
	}
}

func TestEffectiveMode(t *testing.T) {
	tests := []struct {
		name     string
		st       Settings
		adminOff bool
		canSend  bool
		want     Mode
	}{
		{"default is off", Settings{AdminLogin: "admin-login"}, false, true, Off},
		{"NAG_ENABLED=false caps live at shadow", Settings{Mode: Live, Disabled: true, AdminLogin: "admin-login", Allowlist: map[string]bool{"a": true}}, false, true, Shadow},
		{"NAG_ENABLED=false keeps shadow", Settings{Mode: Shadow, Disabled: true}, false, true, Shadow},
		{"NAG_ENABLED=false caps digest", Settings{Mode: Digest, Disabled: true, AdminLogin: "admin-login"}, false, true, Shadow},
		{"dry run caps live", Settings{Mode: Live, DryRun: true, AdminLogin: "admin-login", Allowlist: map[string]bool{"a": true}}, false, true, Shadow},
		{"live refused without allowlist", Settings{Mode: Live, AdminLogin: "admin-login"}, false, true, Shadow},
		{"live with allowlist", Settings{Mode: Live, AdminLogin: "admin-login", Allowlist: map[string]bool{"a": true}, PublicURL: "https://x"}, false, true, Live},
		{"live refused without PUBLIC_URL", Settings{Mode: Live, AdminLogin: "admin-login", Allowlist: map[string]bool{"a": true}}, false, true, Shadow},
		{"no slack client", Settings{Mode: Digest, AdminLogin: "admin-login"}, false, false, Shadow},
		{"admin off beats everything", Settings{Mode: Shadow}, true, true, Off},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got, why := tt.st.Effective(tt.adminOff, false, tt.canSend); got != tt.want {
				t.Fatalf("mode = %s (%s), want %s", got, why, tt.want)
			}
		})
	}
	if _, err := ParseMode("loud"); err == nil {
		t.Fatal("unknown mode accepted")
	}
}

func TestGate(t *testing.T) {
	now := tuesday2pm
	repos := []string{"acme/catalog", "acme/bolt"}
	fresh := map[string]time.Time{"acme/catalog": now.Add(-time.Minute), "acme/bolt": now.Add(-2 * time.Minute)}
	tests := []struct {
		name string
		in   GateInput
		open bool
		tier bool
	}{
		{"no sync since start, even with fresh rows from before the restart",
			GateInput{Now: now, PolicyRepos: repos, RepoSynced: fresh, TierRunAt: now}, false, true},
		{"synced and fresh", GateInput{Now: now, FullSyncOK: now, PolicyRepos: repos, RepoSynced: fresh, TierRunAt: now}, true, true},
		{"one repo stale", GateInput{Now: now, FullSyncOK: now, PolicyRepos: repos,
			RepoSynced: map[string]time.Time{"acme/catalog": now, "acme/bolt": now.Add(-16 * time.Minute)}}, false, false},
		{"one repo missing", GateInput{Now: now, FullSyncOK: now, PolicyRepos: repos,
			RepoSynced: map[string]time.Time{"acme/catalog": now}}, false, false},
		{"stale review-tier leaves the gate open but tier unknown",
			GateInput{Now: now, FullSyncOK: now, PolicyRepos: repos, RepoSynced: fresh, TierRunAt: now.Add(-20 * time.Minute)}, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := CheckGate(tt.in)
			if g.Open != tt.open || g.TierKnown != tt.tier {
				t.Fatalf("gate = %+v, want open=%v tier=%v", g, tt.open, tt.tier)
			}
		})
	}
}

func TestRecheckStopsSends(t *testing.T) {
	store, slack := testStore(t), &fakeSlack{}
	tick := &Tick{Store: store, Sender: slack, Settings: settings(Live, "alice"), Mode: Live, Now: tuesday2pm,
		RunID: "r", People: people("alice"), Recheck: func() Mode { return Off }}
	if _, err := tick.Run(entriesFor("alice")); err != nil {
		t.Fatal(err)
	}
	if len(slack.sent) != 0 {
		t.Fatalf("sent after the off switch flipped mid-tick: %v", slack.sent)
	}
}

func TestBooleanSettingsFailClosed(t *testing.T) {
	for _, v := range []string{"false", "0", "False", "no", "nope"} {
		if st, _ := ParseSettings("live", v, "", "a", "admin-login"); !st.Disabled {
			t.Errorf("NAG_ENABLED=%q didn't disable sends", v)
		}
	}
	for _, v := range []string{"true", "1", "TRUE", "yes"} {
		if st, _ := ParseSettings("live", "", v, "a", "admin-login"); !st.DryRun {
			t.Errorf("NAG_DRY_RUN=%q didn't stop sends", v)
		}
	}
	if st, _ := ParseSettings("live", "true", "false", "a", "admin-login"); st.Disabled || st.DryRun {
		t.Error("NAG_ENABLED=true NAG_DRY_RUN=false stopped sends")
	}
	if loadLocation("Not/AZone") == nil {
		t.Error("nil location")
	}
}
