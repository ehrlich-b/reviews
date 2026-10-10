package db

import (
	"database/sql"
	"fmt"
	"strings"
)

type PullRequest struct {
	ID                   int64
	Repo                 string
	Number               int
	Title                string
	Author               string
	AuthorAvatar         *string
	URL                  string
	Draft                bool
	CommentCount         int
	CreatedAt            string
	UpdatedAt            string
	TicketKey            *string
	CIStatus             *string
	ReviewStatus         *string
	TriageBucket         string
	TriageReason         *string
	LastCommitAt         *string
	LastReviewActivityAt *string
	Approvers            *string
	EngagedUsers         *string
	Additions            int
	Deletions            int
	SyncedAt             string
	HeadSHA              *string
	SnapshotStale        bool
	ReviewFreshness      string
}

type ReviewState struct {
	Repo       string
	Number     int
	HeadSHA    string
	Verdict    string
	Notes      *string
	ReviewedAt string
}

func (s *Store) UpsertPR(pr *PullRequest) error {
	return upsertPR(s.db, pr)
}

type sqlExecutor interface {
	Exec(string, ...any) (sql.Result, error)
}

func upsertPR(exec sqlExecutor, pr *PullRequest) error {
	_, err := exec.Exec(`INSERT INTO pull_requests
		(repo, number, title, author, author_avatar, url, draft, comment_count, created_at, updated_at,
		 ticket_key, ci_status, review_status, triage_bucket, triage_reason,
		 last_commit_at, last_review_activity_at, approvers, engaged_users, additions, deletions, synced_at, head_sha)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(repo, number) DO UPDATE SET
			title=excluded.title, author=excluded.author, author_avatar=excluded.author_avatar,
			url=excluded.url, draft=excluded.draft, comment_count=excluded.comment_count,
			created_at=excluded.created_at, updated_at=excluded.updated_at, ticket_key=excluded.ticket_key,
			ci_status=excluded.ci_status, review_status=excluded.review_status,
			triage_bucket=excluded.triage_bucket, triage_reason=excluded.triage_reason,
			last_commit_at=excluded.last_commit_at, last_review_activity_at=excluded.last_review_activity_at,
			approvers=excluded.approvers, engaged_users=excluded.engaged_users,
			additions=excluded.additions, deletions=excluded.deletions,
			synced_at=excluded.synced_at, head_sha=excluded.head_sha`,
		pr.Repo, pr.Number, pr.Title, pr.Author, pr.AuthorAvatar, pr.URL,
		pr.Draft, pr.CommentCount, pr.CreatedAt, pr.UpdatedAt,
		pr.TicketKey, pr.CIStatus, pr.ReviewStatus, pr.TriageBucket, pr.TriageReason,
		pr.LastCommitAt, pr.LastReviewActivityAt, pr.Approvers, pr.EngagedUsers,
		pr.Additions, pr.Deletions, pr.SyncedAt, pr.HeadSHA)
	if err != nil {
		return fmt.Errorf("upsert PR: %w", err)
	}
	return nil
}

func (s *Store) PrunePRs(repo string, openNumbers []int) error {
	return prunePRs(s.db, repo, openNumbers)
}

func prunePRs(exec sqlExecutor, repo string, openNumbers []int) error {
	if len(openNumbers) == 0 {
		_, err := exec.Exec("DELETE FROM pull_requests WHERE repo = ?", repo)
		if err != nil {
			return fmt.Errorf("prune all PRs for %s: %w", repo, err)
		}
		return nil
	}

	placeholders := make([]string, len(openNumbers))
	args := []any{repo}
	for i, n := range openNumbers {
		placeholders[i] = "?"
		args = append(args, n)
	}
	query := fmt.Sprintf("DELETE FROM pull_requests WHERE repo = ? AND number NOT IN (%s)",
		strings.Join(placeholders, ","))
	_, err := exec.Exec(query, args...)
	if err != nil {
		return fmt.Errorf("prune PRs for %s: %w", repo, err)
	}
	return nil
}

func (s *Store) ListSyncedRepos() ([]string, error) {
	rows, err := s.db.Query("SELECT repo FROM sync_state UNION SELECT repo FROM pull_requests ORDER BY repo")
	if err != nil {
		return nil, fmt.Errorf("list synced repos: %w", err)
	}
	defer rows.Close()
	var repos []string
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			return nil, fmt.Errorf("scan synced repo: %w", err)
		}
		repos = append(repos, r)
	}
	return repos, rows.Err()
}

func (s *Store) DeleteSyncState(repo string) error {
	_, err := s.db.Exec("DELETE FROM sync_state WHERE repo = ?", repo)
	if err != nil {
		return fmt.Errorf("delete sync state %s: %w", repo, err)
	}
	return nil
}

func (s *Store) SetSyncState(repo, syncedAt string) error {
	return setRepoSnapshot(s.db, repo, "complete", syncedAt, nil)
}

func setRepoSnapshot(exec sqlExecutor, repo, status, attemptedAt string, fetchError *string) error {
	_, err := exec.Exec(`INSERT INTO sync_state (repo, last_sync, snapshot_status, last_attempt, sync_error)
		VALUES (?, CASE WHEN ? = 'complete' THEN ? ELSE '' END, ?, ?, ?)
		ON CONFLICT(repo) DO UPDATE SET
			last_sync=CASE WHEN excluded.snapshot_status = 'complete' THEN excluded.last_attempt ELSE sync_state.last_sync END,
			snapshot_status=excluded.snapshot_status, last_attempt=excluded.last_attempt, sync_error=excluded.sync_error`,
		repo, status, attemptedAt, status, attemptedAt, fetchError)
	if err != nil {
		return fmt.Errorf("set sync state: %w", err)
	}
	return nil
}

type RepoSnapshot struct {
	Repo        string
	Status      string
	LastSync    string
	LastAttempt *string
	Error       *string
}

func (s *Store) ListRepoSnapshots() ([]RepoSnapshot, error) {
	rows, err := s.db.Query(`SELECT repo, snapshot_status, last_sync, last_attempt, sync_error FROM sync_state ORDER BY repo`)
	if err != nil {
		return nil, fmt.Errorf("list repo snapshots: %w", err)
	}
	defer rows.Close()
	var snapshots []RepoSnapshot
	for rows.Next() {
		var snapshot RepoSnapshot
		if err := rows.Scan(&snapshot.Repo, &snapshot.Status, &snapshot.LastSync, &snapshot.LastAttempt, &snapshot.Error); err != nil {
			return nil, fmt.Errorf("scan repo snapshot: %w", err)
		}
		snapshots = append(snapshots, snapshot)
	}
	return snapshots, rows.Err()
}

// ApplyRepoSnapshot atomically saves observed rows and the repo's fetch status.
// Only a complete snapshot is evidence that an absent PR has closed.
func (s *Store) ApplyRepoSnapshot(repo string, prs []*PullRequest, status, attemptedAt string, fetchError *string) error {
	if status != "complete" && status != "partial" && status != "unavailable" {
		return fmt.Errorf("invalid snapshot status: %q", status)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin repo snapshot: %w", err)
	}
	defer tx.Rollback()
	var openNumbers []int
	for _, pr := range prs {
		if pr.Repo != repo {
			return fmt.Errorf("snapshot %s contains PR from %s", repo, pr.Repo)
		}
		if err := upsertPR(tx, pr); err != nil {
			return err
		}
		openNumbers = append(openNumbers, pr.Number)
	}
	if status == "complete" {
		if err := prunePRs(tx, repo, openNumbers); err != nil {
			return err
		}
	}
	if err := setRepoSnapshot(tx, repo, status, attemptedAt, fetchError); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit repo snapshot: %w", err)
	}
	return nil
}

func (s *Store) SetConfig(key, value string) error {
	_, err := s.db.Exec(`INSERT INTO config (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	if err != nil {
		return fmt.Errorf("set config %s: %w", key, err)
	}
	return nil
}

func (s *Store) GetConfig(key string) (string, error) {
	var value string
	err := s.db.QueryRow("SELECT value FROM config WHERE key = ?", key).Scan(&value)
	if err != nil {
		return "", err
	}
	return value, nil
}

func (s *Store) ListPRs() ([]*PullRequest, error) {
	rows, err := s.db.Query(`SELECT id, p.repo, number, title, author, author_avatar, url, draft,
		comment_count, created_at, updated_at, ticket_key, ci_status, review_status, triage_bucket,
		triage_reason, last_commit_at, last_review_activity_at, approvers, engaged_users,
		additions, deletions, synced_at, head_sha, COALESCE(s.snapshot_status, 'unavailable') != 'complete'
		FROM pull_requests p LEFT JOIN sync_state s ON s.repo = p.repo ORDER BY created_at ASC`)
	if err != nil {
		return nil, fmt.Errorf("list PRs: %w", err)
	}
	defer rows.Close()

	var prs []*PullRequest
	for rows.Next() {
		pr := &PullRequest{}
		err := rows.Scan(&pr.ID, &pr.Repo, &pr.Number, &pr.Title, &pr.Author,
			&pr.AuthorAvatar, &pr.URL, &pr.Draft, &pr.CommentCount, &pr.CreatedAt, &pr.UpdatedAt,
			&pr.TicketKey, &pr.CIStatus, &pr.ReviewStatus, &pr.TriageBucket,
			&pr.TriageReason, &pr.LastCommitAt, &pr.LastReviewActivityAt,
			&pr.Approvers, &pr.EngagedUsers, &pr.Additions, &pr.Deletions, &pr.SyncedAt, &pr.HeadSHA, &pr.SnapshotStale)
		if err != nil {
			return nil, fmt.Errorf("scan PR: %w", err)
		}
		prs = append(prs, pr)
	}
	return prs, nil
}

// Review state (last human review per PR, keyed by head SHA)

func (s *Store) RecordReview(repo string, number int, headSHA, verdict, notes, reviewedAt string) error {
	_, err := s.db.Exec(`INSERT INTO review_state (repo, number, head_sha, verdict, notes, reviewed_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(repo, number) DO UPDATE SET
			head_sha=excluded.head_sha, verdict=excluded.verdict, notes=excluded.notes,
			reviewed_at=excluded.reviewed_at`,
		repo, number, headSHA, verdict, notes, reviewedAt)
	if err != nil {
		return fmt.Errorf("record review: %w", err)
	}
	return nil
}

func (s *Store) GetReviewState(repo string, number int) (*ReviewState, error) {
	rs := &ReviewState{}
	err := s.db.QueryRow(`SELECT repo, number, head_sha, verdict, notes, reviewed_at
		FROM review_state WHERE repo = ? AND number = ?`, repo, number).
		Scan(&rs.Repo, &rs.Number, &rs.HeadSHA, &rs.Verdict, &rs.Notes, &rs.ReviewedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get review state: %w", err)
	}
	return rs, nil
}

func (s *Store) ListReviewStates() ([]*ReviewState, error) {
	rows, err := s.db.Query(`SELECT repo, number, head_sha, verdict, notes, reviewed_at
		FROM review_state ORDER BY repo, number`)
	if err != nil {
		return nil, fmt.Errorf("list review states: %w", err)
	}
	defer rows.Close()
	var states []*ReviewState
	for rows.Next() {
		rs := &ReviewState{}
		if err := rows.Scan(&rs.Repo, &rs.Number, &rs.HeadSHA, &rs.Verdict, &rs.Notes, &rs.ReviewedAt); err != nil {
			return nil, fmt.Errorf("scan review state: %w", err)
		}
		states = append(states, rs)
	}
	return states, rows.Err()
}

// ReviewStaleness maps "repo#number" to a staleness verdict for every PR:
// unreviewed, current, changed, or unknown. Computed in a single query.
func (s *Store) ReviewStaleness() (map[string]string, error) {
	rows, err := s.db.Query(`SELECT p.repo || '#' || p.number,
			CASE
				WHEN r.repo IS NULL THEN 'unreviewed'
				WHEN p.head_sha IS NULL OR p.head_sha = '' OR r.head_sha = '' THEN 'unknown'
				WHEN r.head_sha = p.head_sha THEN 'current'
				ELSE 'changed'
			END
		FROM pull_requests p
		LEFT JOIN review_state r ON r.repo = p.repo AND r.number = p.number`)
	if err != nil {
		return nil, fmt.Errorf("review staleness: %w", err)
	}
	defer rows.Close()
	result := map[string]string{}
	for rows.Next() {
		var key, state string
		if err := rows.Scan(&key, &state); err != nil {
			return nil, fmt.Errorf("scan review staleness: %w", err)
		}
		result[key] = state
	}
	return result, rows.Err()
}

// Merged PRs (cumulative throughput tracking)

func (s *Store) UpsertMergedPR(repo string, number int, author, mergedAt string) error {
	_, err := s.db.Exec(`INSERT OR IGNORE INTO merged_prs (repo, number, author, merged_at)
		VALUES (?, ?, ?, ?)`, repo, number, author, mergedAt)
	if err != nil {
		return fmt.Errorf("upsert merged PR: %w", err)
	}
	return nil
}

// MergedPRCountsByAuthor returns the cumulative merged-PR count per author.
// Team attribution happens at emit time, mirroring the open-PR WIP metrics.
func (s *Store) MergedPRCountsByAuthor() (map[string]int, error) {
	rows, err := s.db.Query(`SELECT author, COUNT(*) FROM merged_prs WHERE author != '' GROUP BY author`)
	if err != nil {
		return nil, fmt.Errorf("merged PR counts: %w", err)
	}
	defer rows.Close()
	counts := map[string]int{}
	for rows.Next() {
		var author string
		var n int
		if err := rows.Scan(&author, &n); err != nil {
			return nil, fmt.Errorf("scan merged count: %w", err)
		}
		counts[author] = n
	}
	return counts, rows.Err()
}

// Named teams

func (s *Store) CreateTeam(name string) error {
	_, err := s.db.Exec(`INSERT INTO teams (name) VALUES (?) ON CONFLICT(name) DO NOTHING`, name)
	if err != nil {
		return fmt.Errorf("create team: %w", err)
	}
	return nil
}

func (s *Store) DeleteTeam(name string) error {
	_, err := s.db.Exec("DELETE FROM teams WHERE name = ?", name)
	if err != nil {
		return fmt.Errorf("delete team: %w", err)
	}
	return nil
}

func (s *Store) ListTeams() ([]string, error) {
	rows, err := s.db.Query("SELECT name FROM teams ORDER BY name")
	if err != nil {
		return nil, fmt.Errorf("list teams: %w", err)
	}
	defer rows.Close()
	var teams []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, fmt.Errorf("scan team: %w", err)
		}
		teams = append(teams, t)
	}
	return teams, rows.Err()
}

func (s *Store) AddTeamMembership(team, username string) error {
	_, err := s.db.Exec(`INSERT INTO team_memberships (team_name, username) VALUES (?, ?)
		ON CONFLICT(team_name, username) DO NOTHING`, team, username)
	if err != nil {
		return fmt.Errorf("add team membership: %w", err)
	}
	return nil
}

func (s *Store) RemoveTeamMembership(team, username string) error {
	_, err := s.db.Exec("DELETE FROM team_memberships WHERE team_name = ? AND username = ?", team, username)
	if err != nil {
		return fmt.Errorf("remove team membership: %w", err)
	}
	return nil
}

func (s *Store) ListTeamMemberships() (map[string][]string, error) {
	rows, err := s.db.Query("SELECT team_name, username FROM team_memberships ORDER BY team_name, username")
	if err != nil {
		return nil, fmt.Errorf("list team memberships: %w", err)
	}
	defer rows.Close()
	result := map[string][]string{}
	for rows.Next() {
		var team, user string
		if err := rows.Scan(&team, &user); err != nil {
			return nil, fmt.Errorf("scan membership: %w", err)
		}
		result[team] = append(result[team], user)
	}
	return result, rows.Err()
}

// Slack mappings

type SlackMapping struct {
	GithubUsername string
	SlackUserID    string
	Timezone       string
}

func (s *Store) SetSlackMapping(githubUsername, slackUserID, timezone string) error {
	_, err := s.db.Exec(`INSERT INTO slack_mappings (github_username, slack_user_id, timezone) VALUES (?, ?, ?)
		ON CONFLICT(github_username) DO UPDATE SET slack_user_id=excluded.slack_user_id, timezone=excluded.timezone`,
		githubUsername, slackUserID, timezone)
	if err != nil {
		return fmt.Errorf("set slack mapping: %w", err)
	}
	return nil
}

func (s *Store) RemoveSlackMapping(githubUsername string) error {
	_, err := s.db.Exec("DELETE FROM slack_mappings WHERE github_username = ?", githubUsername)
	if err != nil {
		return fmt.Errorf("remove slack mapping: %w", err)
	}
	return nil
}

func (s *Store) ListSlackMappings() ([]SlackMapping, error) {
	rows, err := s.db.Query("SELECT github_username, slack_user_id, timezone FROM slack_mappings ORDER BY github_username")
	if err != nil {
		return nil, fmt.Errorf("list slack mappings: %w", err)
	}
	defer rows.Close()
	var mappings []SlackMapping
	for rows.Next() {
		var m SlackMapping
		if err := rows.Scan(&m.GithubUsername, &m.SlackUserID, &m.Timezone); err != nil {
			return nil, fmt.Errorf("scan slack mapping: %w", err)
		}
		mappings = append(mappings, m)
	}
	return mappings, rows.Err()
}

// Nag log

func (s *Store) GetLastNag(prKey string) (string, error) {
	var naggedAt string
	err := s.db.QueryRow("SELECT nagged_at FROM nag_log WHERE pr_key = ?", prKey).Scan(&naggedAt)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("get last nag: %w", err)
	}
	return naggedAt, nil
}

func (s *Store) SetLastNag(prKey, naggedAt string) error {
	_, err := s.db.Exec(`INSERT INTO nag_log (pr_key, nagged_at) VALUES (?, ?)
		ON CONFLICT(pr_key) DO UPDATE SET nagged_at=excluded.nagged_at`, prKey, naggedAt)
	if err != nil {
		return fmt.Errorf("set last nag: %w", err)
	}
	return nil
}

func (s *Store) PruneNagLog() error {
	_, err := s.db.Exec(`DELETE FROM nag_log WHERE pr_key NOT LIKE 'author:%' AND pr_key NOT IN
		(SELECT repo || '#' || number FROM pull_requests)`)
	if err != nil {
		return fmt.Errorf("prune nag log: %w", err)
	}
	return nil
}

// Jira issues

type JiraIssue struct {
	Key         string
	Summary     string
	Status      string
	EpicKey     *string
	EpicSummary *string
}

func (s *Store) UpsertJiraIssue(key, summary, status string, epicKey, epicSummary *string, syncedAt string) error {
	_, err := s.db.Exec(`INSERT INTO jira_issues (key, summary, status, epic_key, epic_summary, synced_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET summary=excluded.summary, status=excluded.status,
		epic_key=excluded.epic_key, epic_summary=excluded.epic_summary, synced_at=excluded.synced_at`,
		key, summary, status, epicKey, epicSummary, syncedAt)
	if err != nil {
		return fmt.Errorf("upsert jira issue: %w", err)
	}
	return nil
}

func (s *Store) GetJiraIssues(keys []string) (map[string]*JiraIssue, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	placeholders := make([]string, len(keys))
	args := make([]any, len(keys))
	for i, k := range keys {
		placeholders[i] = "?"
		args[i] = k
	}
	query := fmt.Sprintf("SELECT key, summary, status, epic_key, epic_summary FROM jira_issues WHERE key IN (%s)",
		strings.Join(placeholders, ","))
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("get jira issues: %w", err)
	}
	defer rows.Close()
	result := map[string]*JiraIssue{}
	for rows.Next() {
		var j JiraIssue
		if err := rows.Scan(&j.Key, &j.Summary, &j.Status, &j.EpicKey, &j.EpicSummary); err != nil {
			return nil, fmt.Errorf("scan jira issue: %w", err)
		}
		result[j.Key] = &j
	}
	return result, rows.Err()
}

func (s *Store) AddKnownAuthor(username string) error {
	if username == "" {
		return nil
	}
	_, err := s.db.Exec(`INSERT OR IGNORE INTO known_authors (username) VALUES (?)`, username)
	if err != nil {
		return fmt.Errorf("add known author: %w", err)
	}
	return nil
}

func (s *Store) ListKnownAuthors() ([]string, error) {
	rows, err := s.db.Query("SELECT username FROM known_authors ORDER BY username")
	if err != nil {
		return nil, fmt.Errorf("list known authors: %w", err)
	}
	defer rows.Close()
	var authors []string
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			return nil, fmt.Errorf("scan known author: %w", err)
		}
		authors = append(authors, a)
	}
	return authors, rows.Err()
}

func (s *Store) ListPRAuthors() ([]string, error) {
	rows, err := s.db.Query("SELECT DISTINCT author FROM pull_requests WHERE author != '' ORDER BY author")
	if err != nil {
		return nil, fmt.Errorf("list pr authors: %w", err)
	}
	defer rows.Close()
	var authors []string
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			return nil, fmt.Errorf("scan author: %w", err)
		}
		authors = append(authors, a)
	}
	return authors, nil
}

type UncategorizedAuthor struct {
	Username string
	PRCount  int
}

func (s *Store) ListUncategorizedAuthors() ([]UncategorizedAuthor, error) {
	rows, err := s.db.Query(`
		SELECT author, COUNT(*)
		FROM pull_requests
		WHERE author != ''
		  AND author NOT IN (SELECT username FROM team_memberships)
		GROUP BY author
		ORDER BY COUNT(*) DESC, author ASC`)
	if err != nil {
		return nil, fmt.Errorf("list uncategorized authors: %w", err)
	}
	defer rows.Close()
	var out []UncategorizedAuthor
	for rows.Next() {
		var a UncategorizedAuthor
		if err := rows.Scan(&a.Username, &a.PRCount); err != nil {
			return nil, fmt.Errorf("scan uncategorized author: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) GetSyncInfo() (repoCount int, prCount int, lastSync string, err error) {
	err = s.db.QueryRow("SELECT COUNT(*) FROM sync_state").Scan(&repoCount)
	if err != nil {
		return 0, 0, "", fmt.Errorf("count repos: %w", err)
	}
	err = s.db.QueryRow("SELECT COUNT(*) FROM pull_requests").Scan(&prCount)
	if err != nil {
		return 0, 0, "", fmt.Errorf("count PRs: %w", err)
	}
	var ls sql.NullString
	err = s.db.QueryRow("SELECT MAX(last_sync) FROM sync_state").Scan(&ls)
	if err != nil {
		return 0, 0, "", fmt.Errorf("get last sync: %w", err)
	}
	if ls.Valid {
		lastSync = ls.String
	}
	return repoCount, prCount, lastSync, nil
}
