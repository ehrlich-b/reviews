package db

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// NagPlanRow is one nag decision: a recipient, a PR, and whether it would be (or was) sent.
type NagPlanRow struct {
	RunID        string
	At           string
	Day          string
	Mode         string
	Recipient    string
	Repo         string
	Number       int
	Court        string
	Role         string
	Reason       string
	WouldSend    bool
	SuppressedBy string
	Sent         bool
	Kind         string // '' daily DM, 'queue' or 'digest' (NAG_CADENCE=prompt)
}

// InsertNagPlan records a tick's decisions. A decision already recorded for the same day,
// recipient, PR and suppression is kept as first written.
func (s *Store) InsertNagPlan(rows []NagPlanRow) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("insert nag plan: %w", err)
	}
	for _, r := range rows {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO nag_plan
			(run_id, at, day, mode, recipient, repo, number, court, role, reason, would_send, suppressed_by, sent, kind)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			r.RunID, r.At, r.Day, r.Mode, r.Recipient, r.Repo, r.Number, r.Court, r.Role, r.Reason,
			r.WouldSend, r.SuppressedBy, r.Sent, r.Kind); err != nil {
			tx.Rollback()
			return fmt.Errorf("insert nag plan: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("insert nag plan: %w", err)
	}
	return nil
}

// NagQueued reports whether an earlier run in this mode already planned a queue DM to recipient about this PR, on
// any day, or counted it in a queue DM's "and N more". Rows from another mode (shadow before live) don't count.
func (s *Store) NagQueued(recipient, repo string, number int, runID, mode string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM nag_plan WHERE recipient = ? AND repo = ? AND number = ? AND kind = 'queue'
		AND (would_send = 1 OR (suppressed_by = 'over-5' AND (sent = 1 OR mode IN ('shadow', 'digest'))))
		AND run_id != ? AND mode = ?`, recipient, repo, number, runID, mode).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("nag queued: %w", err)
	}
	return n > 0, nil
}

// MarkNagSentRun flags one run's would-send rows of one kind for a recipient as sent, and the rows its "and N
// more" stood for: a queue PR held back that way was told, so it isn't queued again, but one whose DM never went
// out is. held are this DM's "and N more" PRs ("owner/repo#123"). Their rows are matched by day and mode, not run,
// since an earlier failed tick may already hold the row this tick's dedup key maps to; they take this tick's time,
// so the day cap counts one DM.
func (s *Store) MarkNagSentRun(runID, at, recipient, kind, day, mode string, held []string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("mark nag sent: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE nag_plan SET sent = 1 WHERE run_id = ? AND recipient = ? AND kind = ? AND would_send = 1`,
		runID, recipient, kind); err != nil {
		return fmt.Errorf("mark nag sent: %w", err)
	}
	for _, key := range held {
		repo, num, ok := strings.Cut(key, "#")
		if !ok {
			continue
		}
		if _, err := tx.Exec(`UPDATE nag_plan SET sent = 1, at = ? WHERE recipient = ? AND kind = ? AND day = ? AND mode = ?
			AND suppressed_by = 'over-5' AND repo = ? AND number = ?`, at, recipient, kind, day, mode, repo, num); err != nil {
			return fmt.Errorf("mark nag sent: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("mark nag sent: %w", err)
	}
	return nil
}

// MarkNagSent flags a recipient's would-send rows for a day as sent.
func (s *Store) MarkNagSent(day, recipient string) error {
	_, err := s.db.Exec(`UPDATE nag_plan SET sent = 1 WHERE day = ? AND recipient = ? AND would_send = 1`, day, recipient)
	if err != nil {
		return fmt.Errorf("mark nag sent: %w", err)
	}
	return nil
}

// ListNagPlan returns decisions recorded at or after since (RFC 3339), newest first.
func (s *Store) ListNagPlan(since string) ([]NagPlanRow, error) {
	rows, err := s.db.Query(`SELECT run_id, at, day, mode, recipient, repo, number, court, role, reason,
		would_send, suppressed_by, sent, kind FROM nag_plan WHERE at >= ? ORDER BY at DESC, recipient, repo, number`, since)
	if err != nil {
		return nil, fmt.Errorf("list nag plan: %w", err)
	}
	defer rows.Close()
	var out []NagPlanRow
	for rows.Next() {
		var r NagPlanRow
		if err := rows.Scan(&r.RunID, &r.At, &r.Day, &r.Mode, &r.Recipient, &r.Repo, &r.Number, &r.Court,
			&r.Role, &r.Reason, &r.WouldSend, &r.SuppressedBy, &r.Sent, &r.Kind); err != nil {
			return nil, fmt.Errorf("scan nag plan: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// NagDMsSince counts DMs sent, for decisions recorded at or after since: one per recipient and day for the daily DM
// and the digest, and one per recipient and tick for queue DMs. Redirect sends count only toward redirect's own cap
// (mode "redirect"): they went to one person, so a live day after a redirect dry run starts from zero.
func (s *Store) NagDMsSince(since string, mode ...string) (int, error) {
	redirect := len(mode) > 0 && mode[0] == "redirect"
	var n int
	err := s.db.QueryRow(`SELECT COUNT(DISTINCT recipient || '|' || day || '|' || kind || '|' ||
		CASE kind WHEN 'queue' THEN at ELSE '' END) FROM nag_plan WHERE sent = 1 AND at >= ?
		AND ((mode = 'redirect') = ?)`, since, redirect).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count nag DMs: %w", err)
	}
	return n, nil
}

// ListSyncStates maps each synced repo to its last_sync.
func (s *Store) ListSyncStates() (map[string]string, error) {
	rows, err := s.db.Query("SELECT repo, last_sync FROM sync_state")
	if err != nil {
		return nil, fmt.Errorf("list sync states: %w", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var repo, at string
		if err := rows.Scan(&repo, &at); err != nil {
			return nil, fmt.Errorf("scan sync state: %w", err)
		}
		out[repo] = at
	}
	return out, rows.Err()
}

// NagPlannedDay reports whether an earlier run already planned a DM to recipient on day: the daily DM, or with
// kind "digest" the morning digest.
//
// The daily DM's check ignores the mode, as it always has. The digest's counts only this mode's rows: a digest
// planned in shadow that morning doesn't stop the live one.
func (s *Store) NagPlannedDay(day, recipient, runID string, kind ...string) (bool, error) {
	k, mode := "", ""
	if len(kind) > 0 {
		k = kind[0]
	}
	if len(kind) > 1 {
		mode = kind[1]
	}
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM nag_plan WHERE day = ? AND recipient = ? AND would_send = 1 AND run_id != ?
		AND kind = ? AND (? = '' OR mode = ?)`, day, recipient, runID, k, mode, mode).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("nag planned day: %w", err)
	}
	return n > 0, nil
}

// ReviewHistory is one human reviewer of one merged PR.
type ReviewHistory struct {
	Repo        string
	Number      int
	Author      string
	Reviewer    string
	SubmittedAt string
	ReadyAt     string
	MergedAt    string
	Tier        string
	Files       string // JSON array of paths
}

func (s *Store) UpsertReviewHistory(rows []ReviewHistory) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("upsert review history: %w", err)
	}
	for _, r := range rows {
		if _, err := tx.Exec(`INSERT INTO review_history
			(repo, number, author, reviewer, submitted_at, ready_at, merged_at, tier, files)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(repo, number, reviewer) DO UPDATE SET author=excluded.author,
				submitted_at=excluded.submitted_at, ready_at=excluded.ready_at, merged_at=excluded.merged_at,
				tier=excluded.tier, files=excluded.files`,
			r.Repo, r.Number, r.Author, r.Reviewer, r.SubmittedAt, r.ReadyAt, r.MergedAt, r.Tier, r.Files); err != nil {
			tx.Rollback()
			return fmt.Errorf("upsert review history: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("upsert review history: %w", err)
	}
	return nil
}

// ListReviewHistory returns reviews submitted at or after since (RFC 3339), oldest first.
func (s *Store) ListReviewHistory(since string) ([]ReviewHistory, error) {
	rows, err := s.db.Query(`SELECT repo, number, author, reviewer, submitted_at, ready_at, merged_at, tier, files
		FROM review_history WHERE submitted_at >= ? ORDER BY submitted_at`, since)
	if err != nil {
		return nil, fmt.Errorf("list review history: %w", err)
	}
	defer rows.Close()
	var out []ReviewHistory
	for rows.Next() {
		var r ReviewHistory
		if err := rows.Scan(&r.Repo, &r.Number, &r.Author, &r.Reviewer, &r.SubmittedAt, &r.ReadyAt, &r.MergedAt,
			&r.Tier, &r.Files); err != nil {
			return nil, fmt.Errorf("scan review history: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// NagOptOut is a "not me", a mute, an admin away mark, or an author's silence on one of their own PRs (kind
// "silence", PR set: no "open too long" line for it).
type NagOptOut struct {
	Login  string
	PR     string
	Kind   string
	Until  string
	At     string
	Reason string // a decline's "Why? (optional)": plain text, never sent to Slack
}

func (s *Store) SetNagOptOut(o NagOptOut) error {
	_, err := s.db.Exec(`INSERT INTO nag_optouts (login, pr, kind, until, at, reason) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(login, pr, kind) DO UPDATE SET until=excluded.until, reason=excluded.reason,
			at=CASE WHEN nag_optouts.kind = 'notme' AND nag_optouts.until > excluded.at THEN nag_optouts.at ELSE excluded.at END`,
		o.Login, o.PR, o.Kind, o.Until, o.At, o.Reason)
	if err != nil {
		return fmt.Errorf("set nag opt-out: %w", err)
	}
	return nil
}

// ListNagOptOuts returns opt-outs still in force at now (RFC 3339).
func (s *Store) ListNagOptOuts(now string) ([]NagOptOut, error) {
	rows, err := s.db.Query(`SELECT login, pr, kind, until, at, reason FROM nag_optouts WHERE until > ?`, now)
	if err != nil {
		return nil, fmt.Errorf("list nag opt-outs: %w", err)
	}
	defer rows.Close()
	var out []NagOptOut
	for rows.Next() {
		var o NagOptOut
		if err := rows.Scan(&o.Login, &o.PR, &o.Kind, &o.Until, &o.At, &o.Reason); err != nil {
			return nil, fmt.Errorf("scan nag opt-out: %w", err)
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// NagListings maps "repo#number|login" to the days the PR was in that person's digest, oldest first. In live
// that is a digest actually sent; in shadow and digest mode, a digest planned in that same mode, so a dry run
// never counts as a DM someone ignored. An escalation isn't a review someone was handed, so it isn't a listing.
func (s *Store) NagListings(since, mode string) (map[string][]string, error) {
	rows, err := s.db.Query(`SELECT DISTINCT repo || '#' || number || '|' || recipient, day FROM nag_plan
		WHERE would_send = 1 AND court NOT IN ('escalation', 'moved', 'asked') AND at >= ? AND ((sent = 1 AND mode != 'redirect') OR (? != 'live' AND mode = ?)) ORDER BY day`, since, mode, mode)
	if err != nil {
		return nil, fmt.Errorf("nag listings: %w", err)
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var key, day string
		if err := rows.Scan(&key, &day); err != nil {
			return nil, fmt.Errorf("scan nag listing: %w", err)
		}
		out[key] = append(out[key], day)
	}
	return out, rows.Err()
}

// NagAssignments is NagListings for reviewer lines only, over all of nag_plan: "owner/repo#123|login" -> the days a
// digest assigned that review (sent in live; would-send in shadow), oldest first, and "owner/repo#123|login|day" ->
// the latest time that day. The DM's "from previous days" list and /me read it.
func (s *Store) NagAssignments(mode string) (map[string][]string, map[string]time.Time, error) {
	rows, err := s.db.Query(`SELECT repo || '#' || number || '|' || recipient, day, MAX(at) FROM nag_plan
		WHERE would_send = 1 AND court = 'reviewer' AND ((sent = 1 AND mode != 'redirect') OR (? != 'live' AND mode = ?))
		GROUP BY repo, number, recipient, day ORDER BY day`, mode, mode)
	if err != nil {
		return nil, nil, fmt.Errorf("nag assignments: %w", err)
	}
	defer rows.Close()
	days, last := map[string][]string{}, map[string]time.Time{}
	for rows.Next() {
		var key, day, at string
		if err := rows.Scan(&key, &day, &at); err != nil {
			return nil, nil, fmt.Errorf("scan nag assignment: %w", err)
		}
		days[key] = append(days[key], day)
		last[key+"|"+day], _ = time.Parse(time.RFC3339, at)
	}
	return days, last, rows.Err()
}

// NagRoleDays is NagListings by role: "owner/repo#123|login|role" -> the days a row with that role listed it, oldest
// first, under the same rule for which rows count. The nag's cap reads routed and backup, its moved-on line moved-on.
func (s *Store) NagRoleDays(since, mode string) (map[string][]string, error) {
	rows, err := s.db.Query(`SELECT DISTINCT repo || '#' || number || '|' || recipient || '|' || role, day FROM nag_plan
		WHERE would_send = 1 AND court != 'escalation' AND at >= ? AND ((sent = 1 AND mode != 'redirect') OR (? != 'live' AND mode = ?)) ORDER BY day`, since, mode, mode)
	if err != nil {
		return nil, fmt.Errorf("nag role days: %w", err)
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var key, day string
		if err := rows.Scan(&key, &day); err != nil {
			return nil, fmt.Errorf("scan nag role day: %w", err)
		}
		out[key] = append(out[key], day)
	}
	return out, rows.Err()
}

// NagSendTimes maps "recipient|repo#number|day" to the earliest time a tick since then decided to send it.
func (s *Store) NagSendTimes(since string) (map[string]string, error) {
	rows, err := s.db.Query(`SELECT recipient || '|' || repo || '#' || number || '|' || day, MIN(at) FROM nag_plan
		WHERE would_send = 1 AND at >= ? GROUP BY recipient, repo, number, day`, since)
	if err != nil {
		return nil, fmt.Errorf("nag send times: %w", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, at string
		if err := rows.Scan(&k, &at); err != nil {
			return nil, fmt.Errorf("scan nag send time: %w", err)
		}
		out[k] = at
	}
	return out, rows.Err()
}

// NagDigestRow is one PR in one person's digest on one day, as NagDigestRows reads it.
type NagDigestRow struct {
	Recipient, Repo, Day, Role, Mode, At string
	Number                               int
}

// NagDigestRows is every reviewer line a digest carried (sent, or outside live would have) since since, one row per
// recipient, PR and day with that day's earliest time, under NagListings' rule for which rows count.
func (s *Store) NagDigestRows(since, mode string) ([]NagDigestRow, error) {
	rows, err := s.db.Query(`SELECT recipient, repo, number, day, MIN(role), MIN(mode), MIN(at) FROM nag_plan
		WHERE would_send = 1 AND court = 'reviewer' AND at >= ? AND ((sent = 1 AND mode != 'redirect') OR (? != 'live' AND mode = ?))
		GROUP BY recipient, repo, number, day ORDER BY day`, since, mode, mode)
	if err != nil {
		return nil, fmt.Errorf("nag digest rows: %w", err)
	}
	defer rows.Close()
	var out []NagDigestRow
	for rows.Next() {
		var r NagDigestRow
		if err := rows.Scan(&r.Recipient, &r.Repo, &r.Number, &r.Day, &r.Role, &r.Mode, &r.At); err != nil {
			return nil, fmt.Errorf("scan nag digest row: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// DeleteNagNotMe removes login's "not me" on these PRs: the undo of "I can't review this".
func (s *Store) DeleteNagNotMe(login string, prs []string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("delete nag not-me: %w", err)
	}
	defer tx.Rollback()
	for _, pr := range prs {
		if _, err := tx.Exec(`DELETE FROM nag_optouts WHERE login = ? AND pr = ? AND kind = 'notme'`, login, pr); err != nil {
			return fmt.Errorf("delete nag not-me: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("delete nag not-me: %w", err)
	}
	return nil
}

// DeleteNagMarks removes login's per-PR marks of one kind on these PRs ("ack": the Undo of "I'll review this", and
// what a decline clears).
func (s *Store) DeleteNagMarks(login, kind string, prs []string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("delete nag %s: %w", kind, err)
	}
	defer tx.Rollback()
	for _, pr := range prs {
		if _, err := tx.Exec(`DELETE FROM nag_optouts WHERE login = ? AND pr = ? AND kind = ?`, login, pr, kind); err != nil {
			return fmt.Errorf("delete nag %s: %w", kind, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("delete nag %s: %w", kind, err)
	}
	return nil
}

// DeleteNagSilence removes login's silence on pr: the Undo of /me's "Silence".
func (s *Store) DeleteNagSilence(login, pr string) error {
	if _, err := s.db.Exec(`DELETE FROM nag_optouts WHERE login = ? AND pr = ? AND kind = 'silence'`, login, pr); err != nil {
		return fmt.Errorf("delete nag silence: %w", err)
	}
	return nil
}

// ListNagNotMe is every "not me" ever recorded, expired or not: when someone declined a PR, for the miss stats.
func (s *Store) ListNagNotMe() ([]NagOptOut, error) {
	rows, err := s.db.Query(`SELECT login, pr, kind, until, at, reason FROM nag_optouts WHERE kind = 'notme'`)
	if err != nil {
		return nil, fmt.Errorf("list nag not-me: %w", err)
	}
	defer rows.Close()
	var out []NagOptOut
	for rows.Next() {
		var o NagOptOut
		if err := rows.Scan(&o.Login, &o.PR, &o.Kind, &o.Until, &o.At, &o.Reason); err != nil {
			return nil, fmt.Errorf("scan nag not-me: %w", err)
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// NagReroutedAfter is the first reviewer row, at or after at, that listed one of these PRs ("owner/repo#123") to
// someone other than login who hadn't been listed it before at (a co-reviewer who already had it isn't a re-route),
// under NagListings' rule for mode, as "recipient|at"; "" when none has.
func (s *Store) NagReroutedAfter(prs []string, login, at, mode string) (string, error) {
	first := ""
	for _, pr := range prs {
		repo, num, ok := strings.Cut(pr, "#")
		if !ok {
			continue
		}
		var who, when string
		err := s.db.QueryRow(`SELECT recipient, at FROM nag_plan p WHERE repo = ? AND number = ? AND recipient != ? AND recipient != 'nobody'
			AND would_send = 1 AND court = 'reviewer' AND at >= ? AND ((sent = 1 AND mode != 'redirect') OR (? != 'live' AND mode = ?))
			AND NOT EXISTS (SELECT 1 FROM nag_plan q WHERE q.repo = p.repo AND q.number = p.number AND q.recipient = p.recipient
				AND q.would_send = 1 AND q.court = 'reviewer' AND q.at < ?)
			ORDER BY at LIMIT 1`, repo, num, login, at, mode, mode, at).Scan(&who, &when)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return "", fmt.Errorf("nag rerouted: %w", err)
		}
		if first == "" || when < strings.SplitN(first, "|", 2)[1] {
			first = who + "|" + when
		}
	}
	return first, nil
}

// NagAsk is a stored "ask someone to review" (migration 020): asker asked askee to review pr as well.
type NagAsk struct {
	Asker, Askee, PR, At string
}

// AddNagAsk records an ask; asking the same person again about the same PR keeps the first time.
func (s *Store) AddNagAsk(a NagAsk) error {
	if _, err := s.db.Exec(`INSERT OR IGNORE INTO nag_asks (asker, askee, pr, at) VALUES (?, ?, ?, ?)`, a.Asker, a.Askee, a.PR, a.At); err != nil {
		return fmt.Errorf("add nag ask: %w", err)
	}
	return nil
}

// DeleteNagAsk removes asker's ask of askee on pr: the asker's cancel.
func (s *Store) DeleteNagAsk(asker, askee, pr string) error {
	if _, err := s.db.Exec(`DELETE FROM nag_asks WHERE asker = ? AND askee = ? AND pr = ?`, asker, askee, pr); err != nil {
		return fmt.Errorf("delete nag ask: %w", err)
	}
	return nil
}

// ListNagAsks is every stored ask, oldest first. Whether one is still in force is the planner's call.
func (s *Store) ListNagAsks() ([]NagAsk, error) {
	rows, err := s.db.Query(`SELECT asker, askee, pr, at FROM nag_asks ORDER BY at, asker, askee, pr`)
	if err != nil {
		return nil, fmt.Errorf("list nag asks: %w", err)
	}
	defer rows.Close()
	var out []NagAsk
	for rows.Next() {
		var a NagAsk
		if err := rows.Scan(&a.Asker, &a.Askee, &a.PR, &a.At); err != nil {
			return nil, fmt.Errorf("scan nag ask: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// NagAskDays is "owner/repo#123|login" -> the days a DM carried an ask for that PR to that person (nag_plan court
// "asked"), oldest first, under NagListings' rule for which rows count.
func (s *Store) NagAskDays(mode string) (map[string][]string, error) {
	rows, err := s.db.Query(`SELECT DISTINCT repo || '#' || number || '|' || recipient, day FROM nag_plan
		WHERE would_send = 1 AND court = 'asked' AND ((sent = 1 AND mode != 'redirect') OR (? != 'live' AND mode = ?)) ORDER BY day`, mode, mode)
	if err != nil {
		return nil, fmt.Errorf("nag ask days: %w", err)
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var key, day string
		if err := rows.Scan(&key, &day); err != nil {
			return nil, fmt.Errorf("scan nag ask day: %w", err)
		}
		out[key] = append(out[key], day)
	}
	return out, rows.Err()
}

// NagAwayRange is an "I'm away" range that hadn't started when it was set (migration 020).
type NagAwayRange struct {
	Login, Start, Until, At string
}

// AddNagAwayRange records a range; the same login and first day again replaces its end.
func (s *Store) AddNagAwayRange(r NagAwayRange) error {
	if _, err := s.db.Exec(`INSERT INTO nag_away_ranges (login, start, until, at) VALUES (?, ?, ?, ?)
		ON CONFLICT(login, start) DO UPDATE SET until=excluded.until, at=excluded.at`, r.Login, r.Start, r.Until, r.At); err != nil {
		return fmt.Errorf("add away range: %w", err)
	}
	return nil
}

// DeleteNagAwayRange removes login's range starting at start: its Cancel.
func (s *Store) DeleteNagAwayRange(login, start string) (bool, error) {
	res, err := s.db.Exec(`DELETE FROM nag_away_ranges WHERE login = ? AND start = ?`, login, start)
	if err != nil {
		return false, fmt.Errorf("delete away range: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ListNagAwayRanges is every range not over at now (RFC 3339), started or not, by start.
func (s *Store) ListNagAwayRanges(now string) ([]NagAwayRange, error) {
	rows, err := s.db.Query(`SELECT login, start, until, at FROM nag_away_ranges WHERE until > ? ORDER BY start, login`, now)
	if err != nil {
		return nil, fmt.Errorf("list away ranges: %w", err)
	}
	defer rows.Close()
	var out []NagAwayRange
	for rows.Next() {
		var r NagAwayRange
		if err := rows.Scan(&r.Login, &r.Start, &r.Until, &r.At); err != nil {
			return nil, fmt.Errorf("scan away range: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// PromoteNagAwayRanges moves every range that has started by now (RFC 3339) into nag_optouts as kind away, until
// the later of its end and any away already there, and deletes it from nag_away_ranges; one that is already over is
// just deleted. Under an admin's strike (no end) a range waits until the strike is lifted. It returns how many it moved. Once moved, a range reads
// as away to every binary, including older ones without nag_away_ranges.
func (s *Store) PromoteNagAwayRanges(now string) (int, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, fmt.Errorf("promote away ranges: %w", err)
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT login, start, until, at FROM nag_away_ranges WHERE start <= ?`, now)
	if err != nil {
		return 0, fmt.Errorf("promote away ranges: %w", err)
	}
	var due []NagAwayRange
	for rows.Next() {
		var r NagAwayRange
		if err := rows.Scan(&r.Login, &r.Start, &r.Until, &r.At); err != nil {
			rows.Close()
			return 0, fmt.Errorf("promote away ranges: %w", err)
		}
		due = append(due, r)
	}
	rows.Close()
	n := 0
	for _, r := range due {
		// Under the admin's strike (no end) it stays a range: merged into the strike's row, lifting the strike would
		// end the days they set themselves. The planner reads a started range as away on its own.
		var struck int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM nag_optouts WHERE login = ? AND pr = '' AND kind = 'away' AND until >= '9999'`,
			r.Login).Scan(&struck); err != nil {
			return 0, fmt.Errorf("promote away ranges: %w", err)
		}
		if struck > 0 && r.Until > now {
			continue
		}
		if r.Until > now {
			if _, err := tx.Exec(`INSERT INTO nag_optouts (login, pr, kind, until, at, reason) VALUES (?, '', 'away', ?, ?, '')
				ON CONFLICT(login, pr, kind) DO UPDATE SET until = MAX(nag_optouts.until, excluded.until)`, r.Login, r.Until, r.At); err != nil {
				return 0, fmt.Errorf("promote away ranges: %w", err)
			}
			n++
		}
		if _, err := tx.Exec(`DELETE FROM nag_away_ranges WHERE login = ? AND start = ?`, r.Login, r.Start); err != nil {
			return 0, fmt.Errorf("promote away ranges: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("promote away ranges: %w", err)
	}
	return n, nil
}
