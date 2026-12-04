package server

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/nag"
	"github.com/ehrlich-b/reviews/internal/stats"
)

// three /nag sections for the leads. "Older than 30 days" is an FYI: every open policy-repo PR opened
// more than 30 days ago, silenced or not, oldest first; it goes in the admin's daily digest as one line and nowhere
// else, and authors never get it. "Passed on" is each "I can't review this" with its reason, and "Acked" each
// "I'll review this" with how long it's been held.

// OlderDays is the "Older than 30 days" FYI's age, in days since opened.
const OlderDays = 30

// nagOlderRow is one PR in "Older than 30 days".
type nagOlderRow struct {
	PR, URL, Title, Author string
	Days                   int
	Over45                 bool // a tag only: nothing closes PRs ("not v0")
	Draft, Silenced        bool
	opened                 time.Time
}

// olderRows is every open PR in the policy repos opened more than OlderDays days ago, oldest first.
func olderRows(prs []*db.PullRequest, inPolicy func(string) bool, optouts []db.NagOptOut, now time.Time) []nagOlderRow {
	silenced := map[string]bool{}
	for _, o := range optouts {
		if o.Kind == "silence" {
			silenced[o.PR] = true
		}
	}
	var out []nagOlderRow
	for _, pr := range prs {
		if !inPolicy(pr.Repo) {
			continue
		}
		var f nag.Facts
		if pr.Facts != nil {
			_ = json.Unmarshal([]byte(*pr.Facts), &f)
		}
		opened := f.CreatedAt
		if opened.IsZero() {
			opened = parseTime(pr.CreatedAt)
		}
		if opened.IsZero() || now.Sub(opened) <= OlderDays*24*time.Hour {
			continue
		}
		author := pr.Author
		if f.Author != "" {
			author = f.Author
		}
		key := fmt.Sprintf("%s#%d", pr.Repo, pr.Number)
		days := int(now.Sub(opened).Hours() / 24)
		out = append(out, nagOlderRow{PR: fmt.Sprintf("%s#%d", stats.ShortRepo(pr.Repo), pr.Number), URL: pr.URL, Title: pr.Title,
			Author: stats.Canonical(author), Days: days, Over45: days >= 45, Draft: pr.Draft, Silenced: silenced[key], opened: opened})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].opened.Equal(out[j].opened) {
			return out[i].opened.Before(out[j].opened)
		}
		return out[i].PR < out[j].PR
	})
	return out
}

// OlderLine is the admin digest's one line about the 30-day FYI: a count and the link.
func OlderLine(n int, baseURL string) string {
	return fmt.Sprintf("Older than %d days: %d PRs · %s/nag#older-30", OlderDays, n, baseURL)
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// nagDecline is one "I can't review this": the PRs one press declined, when, and the reason (plain text; the
// template escapes it).
type nagDecline struct{ Login, PRs, When, Reason string }

// nagAck is one "I'll review this", and how long it has been held.
type nagAck struct{ Login, PRs, When, Held string }

// marks groups per-PR marks of one kind by person and press (same login, same time).
func marks(optouts []db.NagOptOut, kind string) (keys []string, by map[string][]db.NagOptOut) {
	by = map[string][]db.NagOptOut{}
	for _, o := range optouts {
		if o.Kind != kind {
			continue
		}
		k := stats.Canonical(o.Login) + "|" + o.At
		if by[k] == nil {
			keys = append(keys, k)
		}
		by[k] = append(by[k], o)
	}
	sort.Slice(keys, func(i, j int) bool { // newest first
		a, b := by[keys[i]][0], by[keys[j]][0]
		if a.At != b.At {
			return a.At > b.At
		}
		return keys[i] < keys[j]
	})
	return keys, by
}

func shortPRs(os []db.NagOptOut) string {
	var prs []string
	for _, o := range os {
		repo, n, _ := strings.Cut(o.PR, "#")
		prs = append(prs, stats.ShortRepo(repo)+"#"+n)
	}
	sort.Strings(prs)
	return strings.Join(prs, ", ")
}

func declineRows(optouts []db.NagOptOut) []nagDecline {
	keys, by := marks(optouts, "notme")
	var out []nagDecline
	for _, k := range keys {
		os := by[k]
		r := nagDecline{Login: stats.Canonical(os[0].Login), PRs: shortPRs(os)}
		if t := parseTime(os[0].At); !t.IsZero() {
			r.When = t.In(nyLoc()).Format("Mon Jan 2, 3:04 PM")
		}
		for _, o := range os {
			if o.Reason != "" {
				r.Reason = o.Reason
			}
		}
		out = append(out, r)
	}
	return out
}

func ackRows(optouts []db.NagOptOut, now time.Time) []nagAck {
	keys, by := marks(optouts, "ack")
	var out []nagAck
	for _, k := range keys {
		os := by[k]
		r := nagAck{Login: stats.Canonical(os[0].Login), PRs: shortPRs(os)}
		if t := parseTime(os[0].At); !t.IsZero() {
			r.When = t.In(nyLoc()).Format("Mon Jan 2")
			r.Held = fmt.Sprintf("%.1f d", now.Sub(t).Hours()/24)
		}
		out = append(out, r)
	}
	return out
}
