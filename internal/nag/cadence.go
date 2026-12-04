package nag

import (
	"fmt"
	"hash/fnv"
	"sort"
	"strings"
	"time"

	"github.com/ehrlich-b/reviews/internal/offday"
)

const (
	// MaxDMsPerDayPrompt is the day cap under the prompt cadence: about one queue DM per PR needing review (a
	// busy team: a few hundred a week, ~55 a day) plus one digest per person, with room. The tick cap is unchanged.
	MaxDMsPerDayPrompt = 150
	// QueueFreshHours is how long after a PR lands in someone's queue a queue DM may still go out: older PRs are
	// for the digest only, so switching the cadence on doesn't DM the whole backlog.
	QueueFreshHours = workingDay
)

func dmKey(recipient, kind string) string { return recipient + "\x00" + kind }

func splitDMKey(k string) (recipient, kind string) {
	r, kind, _ := strings.Cut(k, "\x00")
	return r, kind
}

// sendKey is the once-only key of a DM: the daily DM's is unchanged from before the cadence setting.
func (t *Tick) sendKey(r, kind string) string {
	switch kind {
	case "queue":
		return "queue:" + r + ":" + t.RunID
	case "digest":
		return "digest-dm:" + r + ":" + t.day(r)
	}
	return "dm:" + r + ":" + t.day(r)
}

func (t *Tick) renderKind(r, kind string, es []Entry, more int) string {
	text := t.render(r, es, more)
	if kind == "queue" {
		return "*New in your review queue*\n" + text
	}
	return text
}

// sendRedirect sends what would have gone to login to the redirect recipient instead, labeled with who it was for.
// Once per key, recorded before sending, like sendOnce.
func (t *Tick) sendRedirect(login, key, text string) int {
	if t.Mode != Redirect || t.Sender == nil || strings.TrimSpace(t.Settings.RedirectSlackID) == "" {
		return 0
	}
	key = "redirect:" + key
	if last, err := t.Store.GetLastNag(key); err != nil || last != "" {
		return 0
	}
	if err := t.Store.SetLastNag(key, t.Now.UTC().Format(time.RFC3339)); err != nil {
		return 0
	}
	to := "no Slack mapping"
	if p := t.People[login]; p.SlackID != "" {
		to = "Slack " + p.SlackID
	}
	label := fmt.Sprintf("[dry run] would have gone to %s (%s), %s:\n", login, to,
		t.Now.In(t.location(login)).Format("Mon 3:04 PM MST"))
	if err := t.Sender.SendDM(strings.TrimSpace(t.Settings.RedirectSlackID), label+text); err != nil {
		return 0
	}
	return 1
}

// InWorkingHours is 09:00-17:00 on a working day in local's zone: when a queue DM may go out. A company holiday is
// a Saturday here (offday.Is).
func InWorkingHours(local time.Time) bool {
	if offday.Is(local) {
		return false
	}
	return local.Hour() >= 9 && local.Hour() < 17
}

// DigestStart is when login's morning digest slot opens, minutes after local midnight: 10:00 plus a stable offset
// under 30 minutes by login, so one tick never carries everyone's digest.
func DigestStart(login string) int {
	h := fnv.New32a()
	h.Write([]byte(login))
	return 10*60 + int(h.Sum32()%30)
}

// NextDigest is the start of login's first working-day digest slot, in local's zone, that hasn't ended at local: a
// company holiday is never a digest day.
func NextDigest(local time.Time, login string) time.Time {
	s := DigestStart(login)
	for day := local; ; day = day.AddDate(0, 0, 1) {
		if offday.Is(day) {
			continue
		}
		start := time.Date(day.Year(), day.Month(), day.Day(), s/60, s%60, 0, 0, local.Location())
		if local.Before(start.Add(SlotLength)) {
			return start
		}
	}
}

// NextWorkingMoment is local itself during working hours, else the next 09:00 on a working day.
func NextWorkingMoment(local time.Time) time.Time {
	if InWorkingHours(local) {
		return local
	}
	for day := local; ; day = day.AddDate(0, 0, 1) {
		start := time.Date(day.Year(), day.Month(), day.Day(), 9, 0, 0, 0, local.Location())
		if InWorkingHours(start) && !start.Before(local) {
			return start
		}
	}
}

// fresh is a reviewer entry new enough in its court for a queue DM.
func (t *Tick) fresh(e Entry) bool {
	return e.Court == "reviewer" && WorkingHours(e.Since, t.Now, t.location(e.Recipient)) < QueueFreshHours
}

// applyPrompt is the prompt cadence's send window. A reviewer entry that just landed in the recipient's queue and
// was never queue-DMed goes out now if it's their working hours; everything else waits for their morning digest.
// Queue DMs to more people than this tick has room for wait for the next tick instead of tripping the cap.
func (t *Tick) applyPrompt(entries []Entry) error {
	digests := map[string][]int{}
	queue := map[string][]int{}
	for i := range entries {
		e := &entries[i]
		if e.Suppressed != "" {
			continue
		}
		local := t.Now.In(t.location(e.Recipient))
		if t.fresh(*e) {
			queued, err := t.Store.NagQueued(e.Recipient, e.Repo, e.Number, t.RunID, t.Mode.String())
			if err != nil {
				return err
			}
			if !queued {
				if InWorkingHours(local) {
					e.Kind = "queue"
					queue[e.Recipient] = append(queue[e.Recipient], i)
				} else {
					e.Suppressed = "window"
				}
				continue
			}
		}
		if !InDigestWindow(local, e.Recipient) {
			e.Suppressed = "window"
			continue
		}
		e.Kind = "digest"
		digests[e.Recipient] = append(digests[e.Recipient], i)
	}
	// One tick never plans more DMs than the tick cap: digests first (they have a window), then queue DMs; the rest
	// wait for the next tick instead of tripping the circuit. A digest is already-today once planned, so only the
	// ones still owed take room.
	room := MaxDMsPerTick
	for _, group := range []struct {
		by   map[string][]int
		kind string
	}{{digests, "digest"}, {queue, "queue"}} {
		var names []string
		for r := range group.by {
			names = append(names, r)
		}
		sort.Strings(names)
		for _, r := range names {
			owed := true
			if group.kind == "digest" {
				done, err := t.Store.NagPlannedDay(t.day(r), r, t.RunID, "digest", t.Mode.String())
				if err != nil {
					return err
				}
				owed = !done
			}
			if !owed {
				continue // the tick marks these already-today
			}
			if room > 0 {
				room--
				continue
			}
			for _, i := range group.by[r] {
				entries[i].Kind, entries[i].Suppressed = "", group.kind+"-next-tick"
			}
		}
	}
	return nil
}

// InDigestWindow is true on a working day (never a holiday) from login's digest slot until noon local: a digest held
// back by the tick cap, a restart or a closed gate still goes out that morning.
func InDigestWindow(local time.Time, login string) bool {
	if offday.Is(local) || local.Hour() >= 12 {
		return false
	}
	s := DigestStart(login)
	return local.Hour()*60+local.Minute() >= s
}
