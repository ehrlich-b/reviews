package server

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/nag"
	reviewsync "github.com/ehrlich-b/reviews/internal/sync"
)

// setFacts replaces a PR's stored court facts in a test store.
func setFacts(t *testing.T, s *Server, repo string, number int, f nag.Facts) {
	t.Helper()
	b, _ := json.Marshal(f)
	if _, err := s.store.DB().Exec(`UPDATE pull_requests SET facts = ? WHERE repo = ? AND number = ?`, string(b), repo, number); err != nil {
		t.Fatal(err)
	}
}

// Only a human non-author's COMMENTED review is a review. The sync keeps the bridge app's own reviews
// in the facts as COMMENTED (they are Gitea reviews forwarded under its one login, counted as activity on the
// dashboard), and the person's own Gitea review is already there under their login. Under the comment rule the app's
// copy must not park the PR with its author.
func TestBridgeAppReviewIsNoCommentReview(t *testing.T) {
	reviewsync.SetBridgeApp("acme-bridge")
	s := scoutServerReviewed(t, false)
	before, _ := mePRs(t, s, "scout-dev")
	if !strings.Contains(before, "catalog#2328") {
		t.Fatalf("fixture: %q", before)
	}
	last := time.Date(2026, 11, 11, 16, 11, 7, 0, time.UTC)
	setFacts(t, s, "acme/catalog", 2328, nag.Facts{Author: "stan-hale", AuthorKind: "human", CreatedAt: parseTime("2026-10-28T15:00:00Z"),
		LastCommitAt: last, Reviews: []nag.Review{{Login: "acme-bridge", State: "COMMENTED", At: last.Add(time.Hour)}}})
	got, body := mePRs(t, s, "scout-dev")
	if got != before {
		t.Fatalf("a bridge app review changed scout-dev's /me:\nbefore %q\nafter  %q\n%s", before, got, body)
	}
}

// The batch's Undo takes back every decline of the batch, so it must hold each PR to its own decline's time: scout-dev
// passes on catalog#2328, a digest gives it to nico, then scout-dev passes on catalog#2327 too. The batch's Undo must not pull
// catalog#2328 back from nico, who has been told about it (and the button isn't offered).
func TestBatchUndoKeepsAnEarlierDeclineSomeoneWasToldAbout(t *testing.T) {
	s := scoutServerReviewed(t, false)
	now := time.Date(2026, 11, 16, 19, 16, 0, 0, time.UTC)
	s.clock = func() time.Time { return now }
	_, sig := signedMe(s, "scout-dev")
	pressAs(t, s, now, sig, "decline", "acme/catalog#2328", nil)
	told := now.Add(time.Hour)
	s.store.InsertNagPlan([]db.NagPlanRow{{RunID: "r2", At: told.UTC().Format(time.RFC3339), Day: "2026-11-16", Mode: "live", Recipient: "nico",
		Repo: "acme/catalog", Number: 2328, Court: "reviewer", Role: "routed", Reason: "x", WouldSend: true, Sent: true}})
	now = told.Add(time.Hour)
	pressAs(t, s, now, sig, "decline", "acme/catalog#2327", nil)
	_, body := mePRs(t, s, "scout-dev")
	if strings.Contains(body, `action="/me/undo"><input type="hidden" name="user" value="scout-dev"><input type="hidden" name="sig" value="`+sig+`"><input type="hidden" name="batch" value="group:ABC-6202"`) {
		t.Fatalf("the batch's Undo is offered after catalog#2328 went to nico:\n%s", body)
	}
	if body := pressAs(t, s, now, sig, "undo", "group:ABC-6202", nil); !strings.Contains(body, "Can&#39;t undo · re-routed to nico") {
		t.Fatalf("the batch's Undo:\n%s", body)
	}
	declined := map[string]bool{}
	o, _ := s.store.ListNagOptOuts(now.UTC().Format(time.RFC3339))
	for _, r := range o {
		if r.Kind == "notme" {
			declined[r.PR] = true
		}
	}
	if !declined["acme/catalog#2328"] || !declined["acme/catalog#2327"] {
		t.Fatalf("declines after the batch's Undo: %+v", o)
	}
	// Each PR's own Undo still answers for that PR alone.
	pressAs(t, s, now, sig, "undo", "acme/catalog#2327", nil)
	if body := pressAs(t, s, now, sig, "undo", "acme/catalog#2328", nil); !strings.Contains(body, "Can&#39;t undo · re-routed to nico") {
		t.Fatalf("catalog#2328's Undo:\n%s", body)
	}
}

// passedAskForm is the batch-wide ask form in the "Passed on" section of a /me page: its target and signature.
func passedAskForm(t *testing.T, body string) (string, string) {
	t.Helper()
	i := strings.Index(body, `<div class="section-header">Passed on`)
	if i < 0 {
		t.Fatalf("no Passed on section:\n%s", body)
	}
	for _, m := range askFormRE.FindAllStringSubmatch(body[i:], -1) {
		if !strings.Contains(m[1], "#") { // the batch's own form, not a PR row's
			return m[1], m[2]
		}
	}
	t.Fatalf("no batch ask form under Passed on:\n%s", body[i:])
	return "", ""
}

// "Ask someone to review" on a batch's "Passed on" card asks about the PRs passed on, not the ones kept: scout-dev
// passes on agora#821 and asks nico to look at it.
func TestAskFromPassedOnAsksAboutThePassedPRs(t *testing.T) {
	s := scoutServerReviewed(t, false)
	now := time.Date(2026, 11, 16, 19, 16, 0, 0, time.UTC)
	s.clock = func() time.Time { return now }
	_, sig := signedMe(s, "scout-dev")
	body := pressAs(t, s, now, sig, "decline", "acme/agora#821", nil)
	if n := strings.Count(body, `<datalist id="ask-group-ABC-6202">`); n != 1 {
		t.Fatalf("the batch's datalist id appears %d times", n)
	}
	target, bsig := passedAskForm(t, body)
	rr := post(s, "/me/ask", url.Values{"user": {"scout-dev"}, "sig": {sig}, "batch": {target}, "bsig": {bsig}, "who": {"nico"}})
	asks, _ := s.store.ListNagAsks()
	if len(asks) != 1 || asks[0].PR != "acme/agora#821" || asks[0].Askee != "nico" {
		t.Fatalf("stored %+v\n%s", asks, rr.Body.String())
	}
}

// Someone with a "not me" in force on a PR isn't offered for it, and can't be asked about it: the ask would never be
// in force (a decline ends it), so the asker would believe a request went out that never does.
func TestAskIsNotOfferedToSomeoneWhoPassedOnIt(t *testing.T) {
	s := scoutServerReviewed(t, false)
	s.store.SetNagOptOut(db.NagOptOut{Login: "nico", PR: "acme/catalog#2328", Kind: "notme", Until: "2026-12-10T00:00:00Z", At: "2026-11-10T15:00:00Z"})
	page, sig := signedMe(s, "scout-dev")
	body := get(s, page, nil).Body.String()
	var target, bsig string
	for _, m := range askFormRE.FindAllStringSubmatch(body, -1) {
		if m[1] == "acme/catalog#2328" {
			target, bsig = m[1], m[2]
		}
	}
	if target == "" {
		t.Fatalf("no ask form for catalog#2328:\n%s", body)
	}
	rr := post(s, "/me/ask", url.Values{"user": {"scout-dev"}, "sig": {sig}, "batch": {target}, "bsig": {bsig}, "who": {"nico"}})
	if asks, _ := s.store.ListNagAsks(); len(asks) != 0 || !strings.Contains(rr.Body.String(), "nico can&#39;t be asked here") {
		t.Fatalf("stored %+v\n%s", asks, rr.Body.String())
	}
}

// Declining an ask ends it for good: "I can't review this" writes a 30-day "not me", and the ask must not come back
// once that expires.
func TestDeclinedAskStaysEnded(t *testing.T) {
	s := scoutServerReviewed(t, false)
	s.store.AddNagAsk(db.NagAsk{Asker: "nico", Askee: "scout-dev", PR: "acme/catalog#2328", At: "2026-11-16T18:00:00Z"})
	now := time.Date(2026, 11, 16, 19, 16, 0, 0, time.UTC)
	s.clock = func() time.Time { return now }
	_, sig := signedMe(s, "scout-dev")
	if body := pressAs(t, s, now, sig, "decline", "acme/catalog#2328", nil); !strings.Contains(body, "Passed on") {
		t.Fatalf("decline:\n%s", body)
	}
	if o, _ := s.store.ListNagOptOuts(now.UTC().Format(time.RFC3339)); len(o) != 1 || o[0].Kind != "notme" {
		t.Fatalf("not-me marks %+v", o)
	}
	if asks, _ := s.store.ListNagAsks(); len(asks) != 0 {
		t.Fatalf("the declined ask is still stored, and comes back when the not-me expires: %+v", asks)
	}
}

// A range that has started moves into nag_optouts at the next tick even while the nag is off, so a rollback to
// an older build (which never reads nag_away_ranges) still reads it as away.
func TestStartedAwayRangeIsPromotedWhileOff(t *testing.T) {
	s := scoutServerReviewed(t, false)
	s.nagSettings.Mode = nag.Off
	if err := s.store.AddNagAwayRange(db.NagAwayRange{Login: "nico", Start: "2026-11-16T05:00:00Z", Until: "2026-11-19T05:00:00Z", At: "2026-11-10T15:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	if r := s.nagTick(scoutAt); r.Mode != nag.Off {
		t.Fatalf("mode %v", r.Mode)
	}
	o, _ := s.store.ListNagOptOuts(scoutAt.UTC().Format(time.RFC3339))
	if len(o) != 1 || o[0].Login != "nico" || o[0].Kind != "away" || o[0].Until != "2026-11-19T05:00:00Z" {
		t.Fatalf("after an off tick: %+v", o)
	}
}
