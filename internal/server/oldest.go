package server

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/nag"
	"github.com/ehrlich-b/reviews/internal/stats"
)

// Held back, held for older work, and away: what /nag and the admin's digest say about work that waits.

// heldStatus splits a held-back reason into /nag's status (its headline, "nobody has room today") and the rest
// ("at today's cap: 12; over target: alice, bob").
func heldStatus(why string) (status, detail string) {
	status = nag.HeldBackHeadline(why)
	detail = strings.TrimSpace(strings.TrimPrefix(why, status))
	detail = strings.TrimPrefix(detail, ":")
	detail = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(detail), "("), ")")
	return status, strings.TrimSpace(detail)
}

// nagHeldFor is one person held for older work today: an older batch waits for want of room, so they take no newer
// routed work today.
type nagHeldFor struct{ Login, Batch string }

func heldForRows(p *nag.Planner) []nagHeldFor {
	var out []nagHeldFor
	for _, l := range sortedKeys(p.HeldFor) {
		out = append(out, nagHeldFor{Login: l, Batch: p.HeldFor[l]})
	}
	return out
}

// nagAway is someone away: until a date they chose on /me, or struck by the admin with no end.
type nagAway struct{ Login, From, Until string }

// awayRows is /nag's #away: everyone away now (until when) and every upcoming range, by login, then
// first day.
func awayRows(optouts []db.NagOptOut, ranges []db.NagAwayRange, people map[string]nag.Person, now time.Time) []nagAway {
	by := map[string]string{}
	for _, o := range optouts {
		if o.Kind != "away" {
			continue
		}
		l := stats.Canonical(o.Login)
		until := "no end (struck by the admin)"
		if o.Until < forever {
			until = awayLabel(o.Until, people[l].TZ)
		}
		by[l] = until
	}
	nowS := now.UTC().Format(time.RFC3339)
	var out []nagAway
	for _, l := range sortedKeys(by) {
		out = append(out, nagAway{Login: l, From: "now", Until: by[l]})
	}
	for _, r := range ranges {
		l := stats.Canonical(r.Login)
		from := parseTime(r.Start).In(nag.Location(people[l].TZ)).Format("Mon Jan 2")
		if r.Start <= nowS {
			from = "now"
		}
		out = append(out, nagAway{Login: l, From: from, Until: awayLabel(r.Until, people[l].TZ)})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Login < out[j].Login })
	return out
}

// awayLabel is an away mark's expiry as /me and /nag show it: the last day away, in their zone.
func awayLabel(until, tz string) string {
	t := parseTime(until)
	if t.IsZero() {
		return until
	}
	return t.In(nag.Location(tz)).Add(-time.Second).Format("Mon Jan 2")
}

// heldBackBatch is one batch nobody can take, for the admin's digest.
type heldBackBatch struct {
	name, why string
	since     time.Time
}

// HeldBackLines are the admin digest's lines about held-back batches, each with its honest reason, oldest first;
// none when nothing is held back.
func HeldBackLines(entries []nag.Entry, now time.Time, baseURL string) []string {
	by := map[string]*heldBackBatch{}
	var order []string
	for _, e := range entries {
		if e.Recipient != "nobody" || e.Court != "reviewer" {
			continue
		}
		g := e.Group
		name := fmt.Sprintf("%s#%d", stats.ShortRepo(e.Repo), e.Number)
		if g == "" {
			g = e.PRKey()
		} else if len(e.GroupPRs) > 1 {
			name = e.GroupLabel + " (" + strings.Join(e.GroupPRs, ", ") + ")"
		}
		b := by[g]
		if b == nil {
			b = &heldBackBatch{name: name, why: e.Why, since: e.Since}
			by[g] = b
			order = append(order, g)
		}
		if !e.Since.IsZero() && e.Since.Before(b.since) {
			b.since = e.Since
		}
	}
	if len(order) == 0 {
		return nil
	}
	sort.SliceStable(order, func(i, j int) bool { return by[order[i]].since.Before(by[order[j]].since) })
	out := []string{fmt.Sprintf("Held back: %d %s · %s/nag#held-back", len(order), plural(len(order), "batch", "batches"), baseURL)}
	for _, g := range order {
		b := by[g]
		out = append(out, fmt.Sprintf("• %s, waiting %s: %s", b.name, waitLabel(nag.WorkingHours(b.since, now, nyLoc())), b.why))
	}
	return out
}
