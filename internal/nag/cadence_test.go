package nag

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// Redirect: every DM, to anyone, goes to the one redirect Slack ID only, labeled with who it was for; nobody else
// hears anything, and a second tick the same day repeats nothing.
func TestRedirectSendsEverythingToOnePerson(t *testing.T) {
	store, slack := testStore(t), &fakeSlack{}
	st := settings(Redirect)
	st.RedirectSlackID = "U-dryrun"
	es := func() []Entry { return entriesFor("alice", "bob") }
	runAt(t, store, slack, st, Redirect, es(), tuesday2pm)
	if got := strings.Join(slack.to(), ","); got != "U-dryrun,U-dryrun" {
		t.Fatalf("sent to %q, want two DMs to U-dryrun", got)
	}
	for i, who := range []string{"alice (Slack U-alice)", "bob (Slack U-bob)"} {
		if !strings.Contains(slack.sent[i], "[dry run] would have gone to "+who) {
			t.Fatalf("DM %d isn't labeled for %s: %q", i, who, slack.sent[i])
		}
	}
	runAt(t, store, slack, st, Redirect, es(), tuesday2pm.Add(5*time.Minute))
	if len(slack.sent) != 2 {
		t.Fatalf("second tick sent again: %v", slack.sent)
	}
	if n, _ := store.NagDMsSince("", "redirect"); n != 2 {
		t.Fatalf("day cap counts %d redirected DMs, want 2", n)
	}
	// Without the redirect ID the mode is refused down to shadow.
	st.RedirectSlackID = ""
	if m, why := st.Effective(false, false, true); m != Shadow || !strings.Contains(why, "NAG_REDIRECT_SLACK_ID") {
		t.Fatalf("redirect without an ID = %s (%s), want shadow", m, why)
	}
}

// Prompt: a PR new in alice's queue is DMed during her working hours, once; a stale one waits for the 10:00 digest,
// which lists both and goes once a day. Outside working hours the queue DM waits.
func TestPromptCadence(t *testing.T) {
	store, slack := testStore(t), &fakeSlack{}
	st := settings(Live, "alice")
	st.Cadence = Prompt
	tue9pm := time.Date(2026, 11, 4, 2, 0, 0, 0, time.UTC) // Tue 21:00 New York
	fresh := Entry{Recipient: "alice", Repo: "o/catalog", Number: 1, Court: "reviewer", Role: "routed",
		Reason: "needs first review", Since: tue9pm.Add(-time.Hour)}
	stale := Entry{Recipient: "alice", Repo: "o/catalog", Number: 2, Court: "reviewer", Role: "routed",
		Reason: "needs first review", Since: tue9pm.Add(-72 * time.Hour)}
	plan := func() []Entry { return []Entry{fresh, stale} }

	runAt(t, store, slack, st, Live, plan(), tue9pm)
	if len(slack.sent) != 0 {
		t.Fatalf("sent outside working hours: %v", slack.sent)
	}
	wed901 := time.Date(2026, 11, 4, 14, 1, 0, 0, time.UTC)
	runAt(t, store, slack, st, Live, plan(), wed901)
	if len(slack.sent) != 1 || !strings.Contains(slack.sent[0], "New in your review queue") ||
		!strings.Contains(slack.sent[0], "o/catalog#1") || strings.Contains(slack.sent[0], "o/catalog#2") {
		t.Fatalf("at 09:01 want one queue DM about #1 only, got %v", slack.sent)
	}
	runAt(t, store, slack, st, Live, plan(), wed901.Add(5*time.Minute))
	if len(slack.sent) != 1 {
		t.Fatalf("queue DM repeated: %v", slack.sent)
	}
	slot := NextDigest(wed901.In(Location("")), "alice")
	runAt(t, store, slack, st, Live, plan(), slot.Add(time.Minute))
	if len(slack.sent) != 2 || !strings.Contains(slack.sent[1], "o/catalog#1") || !strings.Contains(slack.sent[1], "o/catalog#2") ||
		strings.Contains(slack.sent[1], "New in your review queue") {
		t.Fatalf("digest at %s should list #1 and #2, got %v", slot.Format("15:04"), slack.sent)
	}
	runAt(t, store, slack, st, Live, plan(), slot.Add(6*time.Minute))
	if len(slack.sent) != 2 {
		t.Fatalf("digest repeated: %v", slack.sent)
	}
	if slot.Hour() != 10 {
		t.Fatalf("digest slot %s, want 10:xx", slot.Format("15:04"))
	}
}

// Queue DMs to more people than the tick cap allows wait a tick rather than trip the circuit.
func TestPromptQueueDefersInsteadOfTripping(t *testing.T) {
	store := testStore(t)
	st := settings(Shadow)
	st.Cadence = Prompt
	var es []Entry
	for i := 0; i < MaxDMsPerTick+3; i++ {
		es = append(es, Entry{Recipient: string(rune('a'+i)) + "-rev", Repo: "o/catalog", Number: i, Court: "reviewer",
			Role: "routed", Since: tuesday2pm.Add(-time.Hour)})
	}
	tick := &Tick{Store: store, Settings: st, Mode: Shadow, Now: tuesday2pm, RunID: "1"}
	res, err := tick.Run(append([]Entry(nil), es...))
	if err != nil || res.Tripped != "" || res.WouldDM != MaxDMsPerTick {
		t.Fatalf("res %+v err %v; want %d DMs and no trip", res, err, MaxDMsPerTick)
	}
	tick = &Tick{Store: store, Settings: st, Mode: Shadow, Now: tuesday2pm.Add(5 * time.Minute), RunID: "2"}
	if res, _ = tick.Run(append([]Entry(nil), es...)); res.WouldDM != 3 {
		t.Fatalf("next tick would DM %d, want the 3 deferred", res.WouldDM)
	}
}

func TestParseMappings(t *testing.T) {
	m, err := ParseMappings(" alice=U0123ABC , bob=W0456DEF:America/Chicago,")
	if err != nil || m["alice"] != (Person{SlackID: "U0123ABC"}) || m["bob"] != (Person{SlackID: "W0456DEF", TZ: "America/Chicago"}) {
		t.Fatalf("got %v, %v", m, err)
	}
	for _, bad := range []string{"alice", "alice=", "=U0123ABC", "alice=x123", "a=U0123ABC,a=U0999ZZZ"} {
		if _, err := ParseMappings(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
	if c, err := ParseCadence("hourly"); err == nil || c != Daily {
		t.Errorf("unknown cadence = %v, %v; want daily and an error", c, err)
	}
}

// Under the prompt cadence the /nag page's time is the queue DM's for a PR new in its court (now, in working hours;
// else the next 09:00) and the digest's for everything else.
func TestSendAtPrompt(t *testing.T) {
	ny := Location("")
	wed1pm := time.Date(2026, 11, 4, 13, 0, 0, 0, ny)
	p := &Planner{Now: wed1pm, Cadence: Prompt}
	fresh := Entry{Recipient: "alice", Court: "reviewer", Since: wed1pm.Add(-time.Hour), Due: wed1pm.Add(-time.Hour)}
	if got := p.SendAt(fresh); !got.Equal(wed1pm.Add(-time.Hour)) {
		t.Errorf("fresh reviewer line at %s, want its landing time 12:00", got.Format("Mon 15:04"))
	}
	stale := Entry{Recipient: "alice", Court: "reviewer", Since: wed1pm.Add(-72 * time.Hour), Due: wed1pm.Add(-72 * time.Hour)}
	want := NextDigest(time.Date(2026, 11, 4, 0, 0, 0, 0, ny), "alice")
	if got := p.SendAt(stale); !got.Equal(want) {
		t.Errorf("stale reviewer line at %s, want today's digest %s", got.Format("Mon 15:04"), want.Format("Mon 15:04"))
	}
	night := Entry{Recipient: "alice", Court: "reviewer", Since: time.Date(2026, 11, 4, 21, 0, 0, 0, ny)}
	p.Now = time.Date(2026, 11, 4, 22, 0, 0, 0, ny)
	if got := p.SendAt(night); got.Format("Mon 15:04") != "Thu 09:00" {
		t.Errorf("PR landing at 21:00 at %s, want Thu 09:00", got.Format("Mon 15:04"))
	}
}

// Twelve digests owed at 10:29 (after a restart) don't trip the cap; ten go now, two next tick,
// and the late ones still go out before noon.
func TestPromptDigestBurstDefers(t *testing.T) {
	store := testStore(t)
	st := settings(Shadow)
	st.Cadence = Prompt
	at := time.Date(2026, 11, 4, 15, 29, 0, 0, time.UTC) // Wed 10:29 New York
	var es []Entry
	for i := 0; i < 12; i++ {
		es = append(es, Entry{Recipient: string(rune('a'+i)) + "-rev", Repo: "o/catalog", Number: i, Court: "reviewer",
			Role: "routed", Since: at.Add(-72 * time.Hour)})
	}
	run := func(now time.Time, id string) Result {
		tick := &Tick{Store: store, Settings: st, Mode: Shadow, Now: now, RunID: id}
		res, err := tick.Run(append([]Entry(nil), es...))
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := run(at, "1"); res.Tripped != "" || res.WouldDM != MaxDMsPerTick {
		t.Fatalf("first tick %+v; want %d digests and no trip", res, MaxDMsPerTick)
	}
	if res := run(at.Add(5*time.Minute), "2"); res.Tripped != "" || res.WouldDM != 2 {
		t.Fatalf("second tick %+v; want the 2 deferred digests", res)
	}
	if res := run(at.Add(10*time.Minute), "3"); res.WouldDM != 0 {
		t.Fatalf("third tick %+v; want nothing (every digest is out)", res)
	}
}

// Redirect DMs are not deliveries to the real reviewer, so they never count as a missed listing
// once live.
func TestRedirectIsNotAListing(t *testing.T) {
	store, slack := testStore(t), &fakeSlack{}
	st := settings(Redirect)
	st.RedirectSlackID = "U-dryrun"
	runAt(t, store, slack, st, Redirect, entriesFor("alice"), tuesday2pm)
	if len(slack.sent) != 1 {
		t.Fatalf("redirect sent %v", slack.sent)
	}
	got, err := store.NagListings("", "live")
	if err != nil || len(got) != 0 {
		t.Fatalf("live listings after a redirect tick = %v, %v; want none", got, err)
	}
}

// In redirect mode the trip notice goes to the redirect ID too, never the admin's own.
func TestRedirectTripNoticeGoesToRedirectID(t *testing.T) {
	store, slack := testStore(t), &fakeSlack{}
	st := settings(Redirect)
	st.RedirectSlackID = "U-dryrun"
	var es []Entry
	for i := 0; i < MaxDMsPerTick+1; i++ {
		es = append(es, Entry{Recipient: string(rune('a'+i)) + "-rev", Repo: "o/catalog", Number: i, Court: "reviewer",
			Role: "routed", Since: tuesday2pm.Add(-48 * time.Hour)})
	}
	res := runAt(t, store, slack, st, Redirect, es, tuesday2pm)
	if res.Tripped == "" || len(slack.sent) != 1 || slack.to()[0] != "U-dryrun" || !strings.Contains(slack.sent[0], "tripped") {
		t.Fatalf("trip %q, sent %v; want one trip notice to U-dryrun", res.Tripped, slack.sent)
	}
}

// Seven fresh PRs give one queue DM (five listed, "and 2 more"), not a second one a tick later.
func TestPromptQueueOverFiveIsOneDM(t *testing.T) {
	store, slack := testStore(t), &fakeSlack{}
	st := settings(Live, "alice")
	st.Cadence = Prompt
	var es []Entry
	for i := 0; i < 7; i++ {
		es = append(es, Entry{Recipient: "alice", Repo: "o/catalog", Number: i, Court: "reviewer", Role: "routed",
			Since: tuesday2pm.Add(-time.Hour)})
	}
	runAt(t, store, slack, st, Live, append([]Entry(nil), es...), tuesday2pm)
	runAt(t, store, slack, st, Live, append([]Entry(nil), es...), tuesday2pm.Add(5*time.Minute))
	if len(slack.sent) != 1 || !strings.Contains(slack.sent[0], "and 2 more") {
		t.Fatalf("sent %v; want one queue DM with \"and 2 more\"", slack.sent)
	}
}

// A queue row planned in shadow earlier the same day doesn't stop live from recording its own send, so
// the queue DM goes once and counts toward the day cap, instead of repeating every tick.
func TestPromptQueueOnceAfterSameDayModeChange(t *testing.T) {
	store, slack := testStore(t), &fakeSlack{}
	st := settings(Live, "alice")
	st.Cadence = Prompt
	at := time.Date(2026, 11, 4, 14, 1, 0, 0, time.UTC) // Wed 09:01 New York
	fresh := func() []Entry {
		return []Entry{{Recipient: "alice", Repo: "o/catalog", Number: 1, Court: "reviewer", Role: "routed", Since: at.Add(-time.Hour)}}
	}
	runAt(t, store, slack, st, Shadow, fresh(), at)
	for i := 1; i <= 6; i++ {
		runAt(t, store, slack, st, Live, fresh(), at.Add(time.Duration(i)*5*time.Minute))
	}
	if len(slack.sent) != 1 {
		t.Fatalf("sent %d queue DMs, want 1: %v", len(slack.sent), slack.sent)
	}
	if n, _ := store.NagDMsSince(""); n != 1 {
		t.Fatalf("day cap counts %d, want 1", n)
	}
}

// A redirect dry run's sends don't count toward the next day's live cap.
func TestRedirectSendsDontFillTheLiveCap(t *testing.T) {
	store, slack := testStore(t), &fakeSlack{}
	st := settings(Redirect)
	st.RedirectSlackID = "U-dryrun"
	for i := 0; i < 4; i++ { // 40 redirect DMs over four ticks, under the tick cap each time
		var es []Entry
		for j := 0; j < 10; j++ {
			es = append(es, Entry{Recipient: fmt.Sprintf("r%d-%d", i, j), Repo: "o/catalog", Number: i*10 + j,
				Court: "reviewer", Role: "routed", Since: tuesday2pm.Add(-48 * time.Hour)})
		}
		runAt(t, store, slack, st, Redirect, es, tuesday2pm.Add(time.Duration(i)*5*time.Minute))
	}
	if len(slack.sent) != 40 {
		t.Fatalf("redirect sent %d, want 40", len(slack.sent))
	}
	live := settings(Live, "alice", "bob")
	res := runAt(t, store, slack, live, Live, entriesFor("alice", "bob"), tuesday2pm.Add(22*time.Hour))
	if res.Tripped != "" || res.Sent != 2 {
		t.Fatalf("live after redirect: %+v; want 2 sent, no trip", res)
	}
}

// A digest planned in shadow the same morning doesn't stop the live digest.
func TestPromptLiveDigestAfterShadowDigest(t *testing.T) {
	store, slack := testStore(t), &fakeSlack{}
	st := settings(Live, "alice")
	st.Cadence = Prompt
	at := time.Date(2026, 11, 4, 15, 29, 0, 0, time.UTC) // Wed 10:29 New York
	stale := func() []Entry {
		return []Entry{{Recipient: "alice", Repo: "o/catalog", Number: 1, Court: "reviewer", Role: "routed", Since: at.Add(-72 * time.Hour)}}
	}
	runAt(t, store, slack, st, Shadow, stale(), at)
	runAt(t, store, slack, st, Live, stale(), at.Add(5*time.Minute))
	runAt(t, store, slack, st, Live, stale(), at.Add(10*time.Minute))
	if len(slack.sent) != 1 {
		t.Fatalf("live digests after a shadow one: %v, want 1", slack.sent)
	}
}

// When a tick's queue DM never goes out (the re-read failed), the PRs it held for "and N more" aren't
// marked queued: the next tick's DM carries all seven, and nothing repeats after.
func TestPromptHeldBackQueuePRsSurviveAFailedTick(t *testing.T) {
	store, slack := testStore(t), &fakeSlack{}
	st := settings(Live, "alice")
	st.Cadence = Prompt
	var es []Entry
	for i := 0; i < 7; i++ {
		es = append(es, Entry{Recipient: "alice", Repo: "o/catalog", Number: i, Court: "reviewer", Role: "routed",
			Since: tuesday2pm.Add(-time.Hour)})
	}
	tick := func(at time.Time, reread func([]Entry) (map[string]bool, error)) {
		tk := &Tick{Store: store, Sender: slack, Settings: st, Mode: Live, Now: at, RunID: fmt.Sprint(at.UnixNano()),
			People: people("alice"), Reread: reread}
		if _, err := tk.Run(append([]Entry(nil), es...)); err != nil {
			t.Fatal(err)
		}
	}
	tick(tuesday2pm, func([]Entry) (map[string]bool, error) { return nil, fmt.Errorf("gitea 502") })
	tick(tuesday2pm.Add(5*time.Minute), noChange)
	tick(tuesday2pm.Add(10*time.Minute), noChange)
	if len(slack.sent) != 1 || !strings.Contains(slack.sent[0], "and 2 more") {
		t.Fatalf("sent %v; want one queue DM with five PRs and \"and 2 more\"", slack.sent)
	}
	if n, _ := store.NagDMsSince(""); n != 1 {
		t.Fatalf("day cap counts %d DMs, want 1", n)
	}
	// A PR held back in the failed tick that wasn't in the sent DM's "and N more" stays unqueued.
	if q, _ := store.NagQueued("alice", "o/catalog", 6, "x", "live"); !q {
		t.Fatalf("#6 was in the sent DM's \"and 2 more\" and should count as queued")
	}
}

// A PR held back in a tick whose DM never went out, and gone before the next DM, isn't counted as told.
func TestPromptHeldBackPRNotInTheSentDMStaysUnqueued(t *testing.T) {
	store, slack := testStore(t), &fakeSlack{}
	st := settings(Live, "alice")
	st.Cadence = Prompt
	mk := func(n int) []Entry {
		var es []Entry
		for i := 0; i < n; i++ {
			es = append(es, Entry{Recipient: "alice", Repo: "o/catalog", Number: i, Court: "reviewer", Role: "routed",
				Since: tuesday2pm.Add(-time.Hour)})
		}
		return es
	}
	failed := &Tick{Store: store, Sender: slack, Settings: st, Mode: Live, Now: tuesday2pm, RunID: "a", People: people("alice"),
		Reread: func([]Entry) (map[string]bool, error) { return nil, fmt.Errorf("gitea 502") }}
	if _, err := failed.Run(mk(7)); err != nil {
		t.Fatal(err)
	}
	ok := &Tick{Store: store, Sender: slack, Settings: st, Mode: Live, Now: tuesday2pm.Add(5 * time.Minute), RunID: "b",
		People: people("alice"), Reread: noChange}
	if _, err := ok.Run(mk(6)); err != nil { // #6 left her queue
		t.Fatal(err)
	}
	if q, _ := store.NagQueued("alice", "o/catalog", 6, "c", "live"); q {
		t.Fatal("#6 was never told but counts as queued")
	}
	if q, _ := store.NagQueued("alice", "o/catalog", 5, "c", "live"); !q {
		t.Fatal("#5 was in the sent DM's \"and 1 more\" and should count as queued")
	}
}
