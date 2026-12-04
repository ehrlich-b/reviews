package nag

import (
	"sort"
	"strings"
	"time"

	"github.com/ehrlich-b/reviews/internal/offday"
)

// DigestRow is one PR in one person's digest on one local day: the earliest tick that day that sent it (or, outside
// live, would have).
type DigestRow struct {
	Login, PR, Day, Role, Mode string
	At                         time.Time
}

// PRFate is what happened to a PR after it was listed: every human review, and when it merged or closed.
type PRFate struct {
	Author   string
	Reviews  []Review
	ClosedAt time.Time // merged or closed; zero while open
	// Declined is, per login, when they said "I can't review this" (or "not me") on it.
	Declined map[string]time.Time
	// Acked is, per login, an "I'll review this" in force now: their routing isn't a miss while it lasts.
	Acked map[string]time.Time
}

// Outcome of one routing: a PR or group in someone's digest.
const (
	Acted    = "acted"    // they approved or requested changes on one of its PRs before their next digest
	Missed   = "missed"   // they didn't, and the digest's day is over
	Resolved = "resolved" // it merged, closed, or someone else reviewed it first: neither
	Pending  = "pending"  // today's digest: not decided yet
	Declined = "declined" // they said "I can't review this" before their next digest: not a miss
	AckedOut = "acked"    // they said "I'll review this" and haven't acted yet: not a miss while it's acked
)

// Routing is one PR or group in one person's digest, and what came of it.
type Routing struct {
	Login, Group, Day, Outcome string
	Shadow                     bool     // planned in shadow or digest mode: what would have happened
	Hours                      float64  // working hours from the digest to their first review, when Acted
	PRs                        []string // the PRs ("owner/repo#123") the digest listed for it
}

// Routings applies the miss definitions. A routing is a PR, or a group as one, in someone's digest on
// a day. They acted if they approved it, requested changes or left a comment review (on a routed PR
// too: the same rule that keeps the rest of a batch with them) between that digest and
// their next one; a plain conversation comment isn't acting. It's resolved if, before they acted, it merged, closed,
// or someone else reviewed it; an ack in force keeps it from being a miss; otherwise, once the digest's day is over in their
// zone, they missed it, unless the weekday after it is a company holiday: the
// planner doesn't count that one as a miss either, so it stays pending (open), not missed.
func Routings(rows []DigestRow, fate map[string]PRFate, group func(pr string) string, now time.Time, loc func(string) *time.Location) []Routing {
	type item struct {
		login, group, day string
		at                time.Time
		prs               []string
		shadow            bool
	}
	items := map[string]*item{}
	first := map[string]map[string]time.Time{} // login -> day -> that day's digest time
	for _, r := range rows {
		g := group(r.PR)
		k := r.Login + "|" + g + "|" + r.Day
		it := items[k]
		if it == nil {
			it = &item{login: r.Login, group: g, day: r.Day, at: r.At, shadow: r.Mode != "live" && r.Mode != "redirect"}
			items[k] = it
		}
		if r.At.Before(it.at) {
			it.at = r.At
		}
		it.prs = append(it.prs, r.PR)
		if first[r.Login] == nil {
			first[r.Login] = map[string]time.Time{}
		}
		if t, ok := first[r.Login][r.Day]; !ok || r.At.Before(t) {
			first[r.Login][r.Day] = r.At
		}
	}
	// next is the time and day of login's first digest on a later day than day, or now and "".
	next := func(login, day string) (time.Time, string) {
		end, endDay := now, ""
		for d, t := range first[login] {
			if d > day && (endDay == "" || d < endDay) {
				end, endDay = t, d
			}
		}
		return end, endDay
	}
	var out []Routing
	for _, it := range items {
		end, endDay := next(it.login, it.day)
		var acted, other, declined time.Time
		acked := false
		for _, pr := range it.prs {
			f := fate[pr]
			if d, ok := f.Declined[it.login]; ok && !d.Before(it.at) && d.Before(end) && (declined.IsZero() || d.Before(declined)) {
				declined = d
			}
			if _, ok := f.Acked[it.login]; ok {
				acked = true
			}
			for _, rv := range f.Reviews {
				if rv.At.Before(it.at) || !rv.At.Before(end) || rv.Login == f.Author || !Decisive(rv.State) {
					continue
				}
				if rv.Login == it.login {
					if acted.IsZero() || rv.At.Before(acted) {
						acted = rv.At
					}
				} else if other.IsZero() || rv.At.Before(other) {
					other = rv.At
				}
			}
			if c := f.ClosedAt; !c.IsZero() && !c.Before(it.at) && c.Before(end) && (other.IsZero() || c.Before(other)) {
				other = c
			}
		}
		r := Routing{Login: it.login, Group: it.group, Day: it.day, Shadow: it.shadow, PRs: it.prs}
		today := now.In(loc(it.login)).Format("2006-01-02")
		if endDay == "" {
			endDay = today
		}
		switch {
		case !acted.IsZero() && (other.IsZero() || !other.Before(acted)) && (declined.IsZero() || !declined.Before(acted)):
			r.Outcome, r.Hours = Acted, WorkingHours(it.at, acted, loc(it.login))
		case !declined.IsZero() && (other.IsZero() || !other.Before(declined)):
			r.Outcome = Declined
		case !other.IsZero():
			r.Outcome = Resolved
		case acked:
			r.Outcome = AckedOut
		case it.day < today && !offday.HolidayNext(it.day):
			r.Outcome = Missed
		default:
			r.Outcome = Pending
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Login != b.Login {
			return a.Login < b.Login
		}
		if a.Day != b.Day {
			return a.Day < b.Day
		}
		return a.Group < b.Group
	})
	return out
}

// MissStat is one person's routings in a window. There's no separate re-review count: a batch back
// with them after changes they requested counts like any other.
type MissStat struct {
	Login                           string
	Routed, Acted, Missed, Resolved int
	Declined                        int     // said "I can't review this" in time: never a miss
	Acked                           int     // said "I'll review this" and not acted yet: never a miss while acked
	MissRate                        float64 // missed / (acted + missed); -1 when neither
	MedianHours                     float64 // first review after the digest, working hours; -1 when none acted
	Shadow                          bool    // any of it counted from would-have digests
}

// MissStats sums routings on or after from (a local day, "2006-01-02") per person.
func MissStats(rs []Routing, from string) map[string]*MissStat {
	out := map[string]*MissStat{}
	hours := map[string][]float64{}
	for _, r := range rs {
		if r.Day < from {
			continue
		}
		s := out[r.Login]
		if s == nil {
			s = &MissStat{Login: r.Login}
			out[r.Login] = s
		}
		s.Shadow = s.Shadow || r.Shadow
		s.Routed++
		switch r.Outcome {
		case Acted:
			s.Acted++
			hours[r.Login] = append(hours[r.Login], r.Hours)
		case Missed:
			s.Missed++
		case Resolved:
			s.Resolved++
		case Declined:
			s.Declined++
		case AckedOut:
			s.Acked++
		}
	}
	for l, s := range out {
		s.MissRate, s.MedianHours = -1, -1
		if d := s.Acted + s.Missed; d > 0 {
			s.MissRate = float64(s.Missed) / float64(d)
		}
		if h := hours[l]; len(h) > 0 {
			sort.Float64s(h)
			s.MedianHours = h[len(h)/2]
			if len(h)%2 == 0 {
				s.MedianHours = (h[len(h)/2-1] + h[len(h)/2]) / 2
			}
		}
	}
	return out
}

// AreaStat is one person's routings in one repo area (a repo's top-level directory, "cloud/billing"): the numbers a
// learned boost would need once live digests make them real. Nothing reads them back into routing.
type AreaStat struct {
	Login, Area           string
	Routed, Acted, Missed int
	MedianHours           float64 // -1 when none acted
}

// AreaStats sums routings on or after from (a local day) per person and area. A routing counts once in every area
// its PRs' files touch; areas(pr) gives a PR's.
func AreaStats(rs []Routing, areas func(pr string) []string, from string) []AreaStat {
	type acc struct {
		AreaStat
		hours []float64
	}
	by := map[string]*acc{}
	for _, r := range rs {
		if r.Day < from {
			continue
		}
		seen := map[string]bool{}
		for _, pr := range r.PRs {
			for _, a := range areas(pr) {
				if seen[a] {
					continue
				}
				seen[a] = true
				k := r.Login + "|" + a
				x := by[k]
				if x == nil {
					x = &acc{AreaStat: AreaStat{Login: r.Login, Area: a}}
					by[k] = x
				}
				x.Routed++
				switch r.Outcome {
				case Acted:
					x.Acted++
					x.hours = append(x.hours, r.Hours)
				case Missed:
					x.Missed++
				}
			}
		}
	}
	out := make([]AreaStat, 0, len(by))
	for _, k := range sortedLogins(by) {
		x := by[k]
		x.MedianHours = -1
		if len(x.hours) > 0 {
			sort.Float64s(x.hours)
			n := len(x.hours)
			x.MedianHours = x.hours[n/2]
			if n%2 == 0 {
				x.MedianHours = (x.hours[n/2-1] + x.hours[n/2]) / 2
			}
		}
		out = append(out, x.AreaStat)
	}
	return out
}

// Area is a file's repo area: the repo's short name and the file's top-level directory ("cloud/billing"), or the
// repo alone for a file at its root.
func Area(repo, file string) string {
	if i := strings.IndexByte(file, '/'); i > 0 {
		return shortName(repo) + "/" + file[:i]
	}
	return shortName(repo)
}
