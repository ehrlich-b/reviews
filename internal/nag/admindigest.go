package nag

import (
	"fmt"
	"strings"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/offday"
)

// The admin's daily digest in live: in digest mode it is the only DM; in live the
// admin would otherwise hear nothing about stuck work. In live it goes once a working day (a holiday is a Saturday), 17:00-18:00 the admin's time, through the same sendAdminDigest and sendOnce (allowlist, Slack mapping, once
// per key), and counts against the day cap like any DM. The admin is still never routed reviews.

// adminDigestKey is the last_nag key of the admin's digest on their local day.
func adminDigestKey(local time.Time) string { return "digest:" + local.Format("2006-01-02") }

// liveAdminDigest is, in live, the admin digest for the day cap: due is 1 when this tick would send it (a weekday,
// 17:00-18:00 the admin's time, not sent yet that day), sent the admin digests sent in the last 24 hours.
func (t *Tick) liveAdminDigest() (due, sent int) {
	admin := t.Settings.AdminLogin
	if t.Mode != Live || admin == "" || t.Store == nil {
		return 0, 0
	}
	local := t.Now.In(t.location(admin))
	for _, day := range []time.Time{local, local.AddDate(0, 0, -1)} {
		last, err := t.Store.GetLastNag(adminDigestKey(day))
		if err != nil || last == "" {
			continue
		}
		if at, err := time.Parse(time.RFC3339, last); err == nil && t.Now.Sub(at) < 24*time.Hour {
			sent++
		}
	}
	if offday.Is(local) || local.Hour() != 17 || t.People[admin].SlackID == "" {
		return 0, sent
	}
	if last, err := t.Store.GetLastNag(adminDigestKey(local)); err == nil && last == "" {
		due = 1
	}
	return due, sent
}

// adminDigestText is the admin digest's text: in digest mode RenderAdminDigest's dry run of every would-send
// decision; in live the same text over only what live really sent ("what went out today": people, their PRs, and
// authors told), with a header that says so. The FYI lines (held back, older than 30 days) follow in both.
func (t *Tick) adminDigestText(rows []db.NagPlanRow) string {
	if t.Mode != Live {
		return RenderAdminDigest(rows)
	}
	var sent []db.NagPlanRow
	told := map[string]bool{}
	for _, r := range rows {
		if r.Sent && r.Mode == Live.String() {
			sent = append(sent, r)
			told[r.Recipient] = true
		}
	}
	_, body, _ := strings.Cut(RenderAdminDigest(sent), "\n") // the same lists, under a header that says what live did
	return fmt.Sprintf("reviews nag (live): %d people told in the last 24 hours.\n", len(told)) + body
}
