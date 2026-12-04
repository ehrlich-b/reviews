package nag

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/offday"
)

// Without a holiday list the bot would keep routing over Thanksgiving (Thu 11/26 and Fri 11/27 as company
// holidays): each missed digest would move a batch one person down. A company holiday (NAG_HOLIDAYS) is treated
// like a Saturday by each person's local date, and a listing followed by a holiday isn't a miss.

func withHolidays(t *testing.T, days ...string) {
	t.Helper()
	offday.Set(days)
	t.Cleanup(func() { offday.Set(nil) })
}

var thanksgiving = []string{"2026-11-26", "2026-11-27"}

// mon1130 is Monday 11/30, 2 PM New York: the first working day after Thanksgiving.
var mon1130 = time.Date(2026, 11, 30, 19, 0, 0, 0, time.UTC)

// holidayPlanner is backoffPlanner moved to now: bob owes more than carol, both qualified in acme/catalog.
func holidayPlanner(now time.Time, listings map[string][]string) *Planner {
	d := func(day int) time.Time { return time.Date(2026, 11, day, 14, 0, 0, 0, time.UTC) }
	h := []HistoryPR{
		hist("acme/catalog", 1, "alice", d(16), nil, "bob", "carol"),
		hist("acme/catalog", 2, "alice", d(17), nil, "bob", "carol"),
		hist("acme/catalog", 3, "alice", d(17), nil, "bob", "carol"),
		hist("acme/catalog", 4, "alice", d(17), nil, "carol"),
	}
	for i := 0; i < 4; i++ {
		h = append(h, HistoryPR{Repo: "acme/other", Number: 9000 + i, Author: "zoe", ReadyAt: d(18)})
	}
	return &Planner{Now: now, Router: NewRouter(now, h), People: people("bob", "carol", "admin-login"),
		Admin: "admin-login", Listings: listings}
}

func holidayPR() PlanPR {
	since := time.Date(2026, 11, 23, 14, 0, 0, 0, time.UTC)
	return planPR(50, "x", Facts{Author: "alice", AuthorKind: "human", CreatedAt: since, LastCommitAt: since}, "standard")
}

// bob was listed the routed batch by Wednesday 11/25's digest and touched nothing.
func bobListedWed() *Planner {
	p := holidayPlanner(mon1130, map[string][]string{"acme/catalog#50|bob": {"2026-11-25"}})
	p.RoleDays = map[string][]string{"acme/catalog#50|bob|routed": {"2026-11-25"}}
	return p
}

// The Thanksgiving replay: listed Wed 11/25, holidays 11/26-27, then the weekend. Monday it is still bob's, "still
// yours", no miss counted, nobody new.
func TestHolidayThanksgivingReplayStaysWithTheReviewer(t *testing.T) {
	withHolidays(t, thanksgiving...)
	p := bobListedWed()
	pr := holidayPR()
	if n := p.misses(pr, "bob", pr.Facts.CreatedAt); n != 0 {
		t.Fatalf("misses = %d, want 0: the holiday came after Wednesday's digest", n)
	}
	// A miss from before the holiday stays one: listed Tuesday 11/24, the next weekday (Wednesday) was a working day.
	tue := holidayPlanner(mon1130, map[string][]string{"acme/catalog#50|bob": {"2026-11-24"}})
	if n := tue.misses(pr, "bob", pr.Facts.CreatedAt); n != 1 {
		t.Fatalf("Tuesday's listing: misses = %d, want 1", n)
	}
	es := p.Plan([]PlanPR{pr})
	if got := recipients(es); got != "bob/routed" {
		t.Fatalf("got %s, want bob/routed only (no moved-on line, nobody new)", got)
	}
	if e := es[0]; strings.Contains(e.Why, "re-routed") || e.Held != "2026-11-25" {
		t.Fatalf("bob's entry: why %q held %q", e.Why, e.Held)
	}
	if l := p.Lists("bob", es); len(l.Previous) != 1 || l.Previous[0].Status != "still yours" || len(l.Today) != 0 {
		t.Fatalf("bob's lists: %+v", l)
	}
	// Monday's digest is the one that counts: listed Monday and still untouched, Tuesday it moves on.
	p = holidayPlanner(mon1130.AddDate(0, 0, 1), map[string][]string{"acme/catalog#50|bob": {"2026-11-25", "2026-11-30"}})
	p.RoleDays = map[string][]string{"acme/catalog#50|bob|routed": {"2026-11-25", "2026-11-30"}}
	if es := p.Plan([]PlanPR{pr}); recipients(es) != "carol/backup,bob/moved-on" || !strings.Contains(es[0].Why, "re-routed from bob after 1 digest") {
		t.Fatalf("Tuesday after Monday's miss: %s (%s)", recipients(es), es[0].Why)
	}
	// The miss stat agrees: Wednesday's line is open (not missed) at Monday's digest; Monday's is missed on Tuesday.
	rows := []DigestRow{
		{Login: "bob", PR: "acme/catalog#50", Day: "2026-11-25", At: time.Date(2026, 11, 25, 18, 14, 0, 0, time.UTC)},
		{Login: "bob", PR: "acme/catalog#50", Day: "2026-11-30", At: time.Date(2026, 11, 30, 18, 14, 0, 0, time.UTC)},
	}
	ny := func(string) *time.Location { return loadLocation(DefaultTZ) }
	got := map[string]string{}
	for _, r := range Routings(rows, map[string]PRFate{}, func(pr string) string { return pr }, mon1130.AddDate(0, 0, 1), ny) {
		got[r.Day] = r.Outcome
	}
	if got["2026-11-25"] != Pending || got["2026-11-30"] != Missed {
		t.Fatalf("routings %v: want 11/25 pending (held over the holiday), 11/30 missed", got)
	}
}

// The control, today's behavior: without the holidays, Wednesday's digest passed and Monday it has moved on.
func TestHolidayThanksgivingWithoutHolidaysMovesOn(t *testing.T) {
	p := bobListedWed()
	es := p.Plan([]PlanPR{holidayPR()})
	if got := recipients(es); got != "carol/backup,bob/moved-on" || !strings.Contains(es[0].Why, "re-routed from bob after 1 digest") {
		t.Fatalf("without holidays: %s (%s), want carol/backup and bob's moved-on line", got, es[0].Why)
	}
	// A weekend forgives nothing, holidays set or not: listed Friday 11/20, Monday 11/23 it has moved on.
	withHolidays(t, thanksgiving...)
	p = holidayPlanner(time.Date(2026, 11, 23, 19, 0, 0, 0, time.UTC), map[string][]string{"acme/catalog#50|bob": {"2026-11-20"}})
	p.RoleDays = map[string][]string{"acme/catalog#50|bob|routed": {"2026-11-20"}}
	pr := holidayPR()
	pr.Facts.CreatedAt = time.Date(2026, 11, 18, 14, 0, 0, 0, time.UTC)
	pr.Facts.LastCommitAt = pr.Facts.CreatedAt
	if es := p.Plan([]PlanPR{pr}); recipients(es) != "carol/backup,bob/moved-on" {
		t.Fatalf("a weekend: %s", recipients(es))
	}
}

// No DM of any kind on 2026-12-24, live or shadow, either cadence: a tick every 10 minutes of the New York day plans
// nothing to send (reviewer digests, queue DMs, author nags) and sends nothing (the admin's digest included).
func TestHolidayNoDMsOnChristmasEve(t *testing.T) {
	withHolidays(t, "2026-12-24", "2026-12-25")
	ny := loadLocation(DefaultTZ)
	for _, mode := range []Mode{Live, Shadow} {
		for _, cad := range []Cadence{Daily, Prompt} {
			t.Run(mode.String()+"/"+cad.String(), func(t *testing.T) {
				store, slack := testStore(t), &fakeSlack{}
				st := settings(mode, "bob", "carol", "alice", "admin-login")
				st.Cadence = cad
				for m := 0; m < 24*60; m += 10 {
					now := time.Date(2026, 12, 24, 0, m, 0, 0, ny)
					p := holidayPlanner(now, nil)
					p.Cadence, p.OpenDays = cad, 7
					pr := holidayPR()
					fresh := planPR(51, "y", Facts{Author: "carol", AuthorKind: "human", CreatedAt: now.Add(-time.Hour),
						LastCommitAt: now.Add(-time.Hour), Requested: []string{"bob"}}, "standard")
					es := p.Plan([]PlanPR{pr, fresh})
					tick := &Tick{Store: store, Sender: slack, Settings: st, Mode: mode, Now: now, RunID: fmt.Sprint(m),
						People: people("alice", "bob", "carol", "admin-login"), Reread: noChange}
					if _, err := tick.Run(es); err != nil {
						t.Fatal(err)
					}
				}
				rows, err := store.ListNagPlan("")
				if err != nil {
					t.Fatal(err)
				}
				var planned []string
				for _, r := range rows {
					if r.WouldSend {
						planned = append(planned, r.At+" "+r.Recipient+" "+r.Role)
					}
				}
				if len(planned) > 0 || len(slack.sent) > 0 || len(rows) == 0 {
					t.Fatalf("%d rows, planned to send %v, sent %v", len(rows), planned, slack.to())
				}
				// The same ticks on Wednesday 12/23 do send: the fixture would DM.
				store2, slack2 := testStore(t), &fakeSlack{}
				for m := 0; m < 24*60; m += 10 {
					now := time.Date(2026, 12, 23, 0, m, 0, 0, ny)
					p := holidayPlanner(now, nil)
					p.Cadence = cad
					tick := &Tick{Store: store2, Sender: slack2, Settings: st, Mode: mode, Now: now, RunID: fmt.Sprint(m),
						People: people("alice", "bob", "carol", "admin-login"), Reread: noChange}
					if _, err := tick.Run(p.Plan([]PlanPR{holidayPR()})); err != nil {
						t.Fatal(err)
					}
				}
				rows2, _ := store2.ListNagPlan("")
				would := 0
				for _, r := range rows2 {
					if r.WouldSend {
						would++
					}
				}
				if would == 0 || (mode == Live && len(slack2.sent) == 0) {
					t.Fatalf("12/23 control: %d would-send rows, sent %v", would, slack2.to())
				}
			})
		}
	}
}

// A due time that spans a holiday lands one working day later.
func TestHolidayDueTimeSkipsTheHoliday(t *testing.T) {
	ny := loadLocation(DefaultTZ)
	from := time.Date(2026, 11, 25, 15, 0, 0, 0, ny) // Wednesday 3 PM
	if got, want := AddWorkingHours(from, 4, ny), time.Date(2026, 11, 26, 11, 0, 0, 0, ny); !got.Equal(want) {
		t.Fatalf("no holiday: %s, want %s", got, want)
	}
	withHolidays(t, "2026-11-26")
	if got, want := AddWorkingHours(from, 4, ny), time.Date(2026, 11, 27, 11, 0, 0, 0, ny); !got.Equal(want) {
		t.Fatalf("over Thursday's holiday: %s, want Friday 11:00 %s", got, want)
	}
	if got := WorkingHours(from, time.Date(2026, 11, 27, 11, 0, 0, 0, ny), ny); got != 4 {
		t.Fatalf("waiting over the holiday = %v working hours, want 4", got)
	}
	// The planner's Due agrees: a request Wednesday 3 PM, standard threshold (8h), is due Monday 3 PM over
	// Thanksgiving and the weekend, not Thursday 3 PM.
	withHolidays(t, thanksgiving...)
	p := &Planner{Now: time.Date(2026, 11, 25, 16, 0, 0, 0, ny), People: people("a", "r"), Shadow: true}
	es := p.Plan([]PlanPR{{Repo: "o/a", Number: 1, Facts: Facts{Author: "a", AuthorKind: "human", CreatedAt: from, Requested: []string{"r"}}}})
	if len(es) != 1 || !es[0].Due.Equal(time.Date(2026, 11, 30, 15, 0, 0, 0, ny)) {
		t.Fatalf("due %+v, want Monday 11/30 15:00", es)
	}
	if got := p.SendAt(es[0]); !got.Equal(NextSlot(time.Date(2026, 11, 30, 15, 0, 0, 0, ny), "r")) || got.Day() == 26 || got.Day() == 27 {
		t.Fatalf("send at %s", got)
	}
}

// A London reviewer: the holiday applies by their local date. 8 PM Wednesday 12/23 in New York is 1 AM Thursday 12/24
// in London: already a holiday for chuck, not yet for bob.
func TestHolidayLondonReviewerByLocalDate(t *testing.T) {
	withHolidays(t, "2026-12-24", "2026-12-25")
	ny, london := loadLocation(DefaultTZ), loadLocation("Europe/London")
	instant := time.Date(2026, 12, 23, 20, 0, 0, 0, ny)
	if !offday.Is(instant.In(london)) || offday.Is(instant.In(ny)) {
		t.Fatalf("12/23 20:00 New York: off in London %v, in New York %v", offday.Is(instant.In(london)), offday.Is(instant.In(ny)))
	}
	// chuck's slot: none on 12/24 or 12/25 London time; the next after Wednesday's is Monday 12/28.
	wed := NextSlot(time.Date(2026, 12, 23, 0, 0, 0, 0, london), "chuck")
	if next := NextSlot(wed.Add(SlotLength), "chuck"); next.In(london).Format("Mon 01-02") != "Mon 12-28" {
		t.Fatalf("chuck's next slot after Wednesday's: %s", next.In(london))
	}
	// Working hours by London's calendar: Wednesday 16:00 to Monday 10:00 London is 1 + 1 hours.
	if got := WorkingHours(time.Date(2026, 12, 23, 16, 0, 0, 0, london), time.Date(2026, 12, 28, 10, 0, 0, 0, london), london); got != 2 {
		t.Fatalf("London working hours over Christmas = %v, want 2", got)
	}
	// A live tick in chuck's slot sends to him on Wednesday 12/23, and nothing on Thursday 12/24 at the same time.
	ppl := people("chuck", "admin-login")
	ppl["chuck"] = Person{SlackID: "U-chuck", TZ: "Europe/London"}
	send := func(day int) []string {
		store, slack := testStore(t), &fakeSlack{}
		now := NextSlot(time.Date(2026, 12, 23, 0, 0, 0, 0, london), "chuck").AddDate(0, 0, day-23)
		es := []Entry{{Recipient: "chuck", Repo: "acme/catalog", Number: 7, Court: "reviewer", Role: "routed",
			Reason: "needs first review", Since: now.Add(-72 * time.Hour)}}
		p := &Planner{Now: now, People: ppl}
		p.applyWindows(es)
		tick := &Tick{Store: store, Sender: slack, Settings: settings(Live, "chuck"), Mode: Live, Now: now, RunID: "r",
			People: ppl, Reread: noChange}
		if _, err := tick.Run(es); err != nil {
			t.Fatal(err)
		}
		return slack.to()
	}
	if got := send(23); strings.Join(got, ",") != "U-chuck" {
		t.Fatalf("Wednesday 12/23 in chuck's slot: sent %v", got)
	}
	if got := send(24); len(got) != 0 {
		t.Fatalf("Thursday 12/24 London: sent %v", got)
	}
	// His listing on Wednesday 12/23 isn't a miss on Monday 12/28.
	p := &Planner{Now: time.Date(2026, 12, 28, 14, 0, 0, 0, london), People: ppl,
		Listings: map[string][]string{"acme/catalog#50|chuck": {"2026-12-23"}}}
	if n := p.misses(holidayPR(), "chuck", time.Date(2026, 12, 21, 9, 0, 0, 0, london)); n != 0 {
		t.Fatalf("chuck's misses Monday 12/28 = %d, want 0", n)
	}
}

// The admin's digest skips a holiday like a Saturday.
func TestHolidayNoAdminDigest(t *testing.T) {
	withHolidays(t, "2026-12-24")
	ny := loadLocation(DefaultTZ)
	tick := &Tick{Store: testStore(t), Settings: settings(Live), Mode: Live, Now: time.Date(2026, 12, 24, 17, 5, 0, 0, ny), People: people("admin-login")}
	if due, _ := tick.liveAdminDigest(); due != 0 || tick.sendAdminDigest() != 0 {
		t.Fatalf("admin digest due on a holiday")
	}
	tick.Now = time.Date(2026, 12, 23, 17, 5, 0, 0, ny)
	if due, _ := tick.liveAdminDigest(); due != 1 {
		t.Fatalf("admin digest not due on Wednesday")
	}
}

// A Friday listing before a Monday holiday is no miss on the weekend in between either: /nag and
// the miss stat don't show it moved on Saturday and back on Monday.
func TestHolidayMondayAfterAFridayListing(t *testing.T) {
	withHolidays(t, "2026-12-21")
	for _, now := range []time.Time{time.Date(2026, 12, 19, 19, 0, 0, 0, time.UTC), time.Date(2026, 12, 20, 19, 0, 0, 0, time.UTC),
		time.Date(2026, 12, 21, 19, 0, 0, 0, time.UTC), time.Date(2026, 12, 22, 19, 0, 0, 0, time.UTC)} {
		p := holidayPlanner(now, map[string][]string{"acme/catalog#50|bob": {"2026-12-18"}})
		pr := holidayPR()
		if n := p.misses(pr, "bob", pr.Facts.CreatedAt); n != 0 {
			t.Fatalf("%s: misses = %d, want 0", now.Format("Mon 01/02"), n)
		}
		rows := []DigestRow{{Login: "bob", PR: "acme/catalog#50", Day: "2026-12-18", At: time.Date(2026, 12, 18, 18, 14, 0, 0, time.UTC)}}
		ny := func(string) *time.Location { return loadLocation(DefaultTZ) }
		if rs := Routings(rows, map[string]PRFate{}, func(pr string) string { return pr }, now, ny); rs[0].Outcome != Pending {
			t.Fatalf("%s: routing %s, want pending", now.Format("Mon 01/02"), rs[0].Outcome)
		}
	}
}
