package sync

import (
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/giteaapi"
	"github.com/ehrlich-b/reviews/internal/github"
	"github.com/ehrlich-b/reviews/internal/stats"
)

// MirrorStart is when the Gitea mirror began: nothing before it is on Gitea (the history seed covers it).
var MirrorStart = time.Date(2026, 10, 20, 13, 13, 0, 0, time.UTC)

// snapshotsRepo is the bridge's own repo of PR snapshots, not a mirror of a GitHub repo.
const snapshotsRepo = "pr-snapshots"

// repoState is one repo's sync: the open list (the gate), new comments, and PRs whose head moved or that closed.
type repoState struct {
	name, full string
	open       []giteaapi.Pull
	touched    map[int]bool // Gitea PRs whose record must be rebuilt
	complete   bool
	records    map[int]*giteaRecord // every stored PR by GitHub number, once storeRecords has run
	ruleOK     bool                 // the stored last-commit dates follow commitRule; else open PRs' are recomputed once
}

// syncGiteaRepo reads one repo. complete is false when the open list or a closed PR couldn't be read: the caller
// then neither prunes the repo nor marks it fresh.
func (s *Syncer) syncGiteaRepo(name string, now time.Time) *repoState {
	st := &repoState{name: name, full: s.ghOrg + "/" + name, touched: map[int]bool{}}
	st.ruleOK = s.commitRuleOK(st.full)
	open, err := s.gt.OpenPulls(s.giteaOrg, name)
	if err != nil {
		log.Printf("gitea %s: open PRs: %v; marked incomplete", name, err)
		return st
	}
	st.open = open
	known := map[int]db.GiteaPR{}
	prev, err := s.store.ListGiteaPRs(st.full)
	if err != nil {
		log.Printf("gitea %s: %v", name, err)
		return st
	}
	for _, p := range prev {
		known[p.Idx] = p
	}

	// New comments since the last run, repo-wide: one cheap list for every PR's activity.
	cursorKey := "gitea_comments_since:" + st.full
	since := MirrorStart
	if v, err := s.store.GetConfig(cursorKey); err == nil {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			since = t.Add(-10 * time.Minute)
		}
	}
	comments, err := s.gt.RepoComments(s.giteaOrg, name, since)
	if err != nil {
		log.Printf("gitea %s: comments: %v; marked incomplete", name, err)
		return st
	}
	var acts []db.GiteaActivity
	for _, c := range comments {
		if a, ok := parseComment(st.full, c); ok {
			acts = append(acts, a)
			st.touched[a.Idx] = true
		}
	}
	if err := s.store.UpsertGiteaActivity(acts); err != nil {
		log.Printf("gitea %s: %v", name, err)
		return st
	}

	openNow := map[int]bool{}
	for _, p := range open {
		openNow[p.Number] = true
		if err := s.refreshPR(st, p, known[p.Number], true); err != nil {
			log.Printf("gitea %s!%d: %v; marked incomplete", name, p.Number, err)
			return st
		}
	}
	// Closed since the last run with nothing said on them (a merge nobody reviewed): the closed list, newest first,
	// read back to the cursor.
	closed, err := s.gt.ClosedPullsSince(s.giteaOrg, name, since)
	if err != nil {
		log.Printf("gitea %s: closed PRs: %v; marked incomplete", name, err)
		return st
	}
	for _, p := range closed {
		if k, ok := known[p.Number]; !ok || k.Open {
			st.touched[p.Number] = true
		}
	}
	// Closed since the last run, and PRs that only appear through comments: one single GET each, once. A PR that
	// can't be read marks the repo incomplete (the cursor stays) but doesn't keep the others from being stored.
	failed := false
	for idx := range st.touched {
		if k, ok := known[idx]; openNow[idx] || ok && !k.Open {
			continue
		}
		p, err := s.gt.Pull(s.giteaOrg, name, idx)
		if err != nil {
			if strings.Contains(err.Error(), " 404 ") {
				delete(st.touched, idx) // an issue, not a PR
				continue
			}
			log.Printf("gitea %s!%d: %v; marked incomplete", name, idx, err)
			failed = true
			continue
		}
		if err := s.refreshPR(st, *p, known[idx], false); err != nil {
			log.Printf("gitea %s!%d: %v; marked incomplete", name, idx, err)
			failed = true
		}
	}
	for idx, k := range known {
		if k.Open && !openNow[idx] && !st.touched[idx] {
			p, err := s.gt.Pull(s.giteaOrg, name, idx)
			if err != nil {
				log.Printf("gitea %s!%d: %v; marked incomplete", name, idx, err)
				failed = true
				continue
			}
			if err := s.refreshPR(st, *p, k, false); err != nil {
				log.Printf("gitea %s!%d: %v; marked incomplete", name, idx, err)
				failed = true
			}
		}
	}
	if failed {
		return st
	}
	s.store.SetConfig(cursorKey, now.Format(time.RFC3339))
	if !st.ruleOK {
		s.store.SetConfig(commitRuleKey+st.full, commitRule)
	}
	st.complete = true
	return st
}

// commitRuleOK is whether repo's stored last-commit dates were computed by commitRule.
func (s *Syncer) commitRuleOK(full string) bool {
	v, err := s.store.GetConfig(commitRuleKey + full)
	return err == nil && v == commitRule
}

// refreshPR stores a Gitea PR, reading its counts, files and head commit only when the head moved, and its Gitea
// reviews only when it changed.
func (s *Syncer) refreshPR(st *repoState, p giteaapi.Pull, prev db.GiteaPR, open bool) error {
	row := prev
	row.Repo, row.Idx, row.Open = st.full, p.Number, open && p.State == "open"
	if row.Files == "" {
		row.Files = "[]"
	}
	headMoved := p.Head.Sha != "" && p.Head.Sha != prev.DetailHead
	if headMoved {
		full := &p
		if open { // the list lacks the counts
			var err error
			if full, err = s.gt.Pull(s.giteaOrg, st.name, p.Number); err != nil {
				return err
			}
		}
		row.Additions, row.Deletions = full.Additions, full.Deletions
		// A failed files read never stops the repo, open or closed: Gitea can never diff a PR whose base branch was
		// deleted (a merged stack's child, possibly still open), and it hides the 500's message from non-admin
		// tokens, so that case can't be told apart from a transient one. A repo frozen on it goes unnoticed for
		// days, while files only weight the router's path bonus, never the court or the gate. The list is
		// emptied, not kept, because the counts above are the new head's; DetailHead stays at the old head, so
		// the next run reads this PR's details again.
		files, err := s.gt.PullFiles(s.giteaOrg, st.name, p.Number)
		if err != nil {
			log.Printf("gitea %s!%d: files: %v; stored without them", st.name, p.Number, err)
			row.Files = "[]"
		} else {
			raw, _ := json.Marshal(files)
			row.Files, row.DetailHead = string(raw), p.Head.Sha
		}
	}
	// The newest non-merge commit's date, read when the head moves, once for rows stored before the rule, and again
	// after a walk that fell back on a failed read.
	if open && p.Head.Sha != "" && (headMoved || !st.ruleOK || s.retrying(st.name, p.Head.Sha)) {
		var err error
		if row.LastCommitAt, err = s.lastCommitAt(st.name, p.Number, p.Head.Sha); err != nil {
			return err
		}
	}
	if p.UpdatedAt != prev.ReviewsAt {
		reviews, err := s.gt.PullReviews(s.giteaOrg, st.name, p.Number)
		if err != nil {
			return err
		}
		var acts []db.GiteaActivity
		for _, r := range reviews {
			if a, ok := giteaReviewActivity(st.full, p.Number, r); ok {
				acts = append(acts, a)
			}
		}
		if err := s.store.UpsertGiteaActivity(acts); err != nil {
			return err
		}
		row.ReviewsAt = p.UpdatedAt
	}
	raw, _ := json.Marshal(p)
	row.Pull = string(raw)
	st.touched[p.Number] = true
	return s.store.UpsertGiteaPR(row)
}

// giteaRecord is one Gitea PR as the stats tables and the court need it.
type giteaRecord struct {
	mirror mirrorPR
	pull   giteaapi.Pull
	row    db.GiteaPR
	acts   []db.GiteaActivity
	stats  db.StatsPR
}

// buildRecord reads a stored Gitea PR back into its GitHub identity and stats row. ok is false for a PR that isn't
// on GitHub (a native PR not shipped yet) or can't be identified.
func (s *Syncer) buildRecord(name string, row db.GiteaPR) (*giteaRecord, bool) {
	var p giteaapi.Pull
	if json.Unmarshal([]byte(row.Pull), &p) != nil {
		return nil, false
	}
	acts, err := s.store.ListGiteaActivity(row.Repo, row.Idx)
	if err != nil {
		log.Printf("gitea %s!%d: %v", name, row.Idx, err)
		return nil, false
	}
	m := readMirrorPR(s.ghOrg, name, p, acts)
	if m.Number == 0 {
		return nil, false
	}
	var files []giteaapi.File
	json.Unmarshal([]byte(row.Files), &files)
	lines := row.Additions + row.Deletions
	size := lines
	var paths []string
	for _, f := range files {
		paths = append(paths, f.Filename)
		if stats.Generated(f.Filename) {
			size -= f.Additions + f.Deletions
		}
	}
	sp := db.StatsPR{Repo: row.Repo, Number: m.Number, Author: m.Author, AuthorKind: m.AuthorKind, CreatedAt: m.CreatedAt,
		ReadyAt: m.CreatedAt, Lines: lines, SizeLines: max(0, size), Source: "gitea", Files: paths, MergeKnown: true}
	for _, l := range p.Labels {
		if t, ok := strings.CutPrefix(l.Name, "risk-tier-"); ok {
			sp.Tier = t
		}
	}
	f := m.Facts
	switch {
	case m.Native:
		draft := p.Draft
		sp.Draft = &draft
	case f != nil:
		draft := f.Draft
		sp.Draft = &draft
		if f.ReadyAt != nil {
			sp.ReadyAt = *f.ReadyAt
		}
	}
	if !row.Open {
		sp.ClosedAt = p.ClosedAt
		switch {
		case f != nil && f.State == "merged" && f.MergedAt != nil:
			sp.MergedAt, sp.ClosedAt = *f.MergedAt, *f.MergedAt
		case f != nil && f.State == "closed":
			if f.ClosedAt != nil {
				sp.ClosedAt = *f.ClosedAt
			}
		default:
			sp.MergeKnown = false // closed on Gitea; merged or not is unknown until the bridge's marker is live
		}
		if sp.ClosedAt == "" {
			sp.ClosedAt = p.UpdatedAt
		}
	}
	sp.Reviews = mirrorReviews(acts)
	return &giteaRecord{mirror: m, pull: p, row: row, acts: acts, stats: sp}, true
}

// node is the record as the GitHub PR node the triage, court and router already read.
func (r *giteaRecord) node() github.PullRequestNode {
	m := r.mirror
	typ := "User"
	if m.AuthorKind == "bot" {
		typ = "Bot"
	}
	n := github.PullRequestNode{Number: m.Number, State: "OPEN", Title: m.Title, URL: m.URL, CreatedAt: m.CreatedAt,
		UpdatedAt: r.pull.UpdatedAt, Additions: r.row.Additions, Deletions: r.row.Deletions, HeadRefOid: r.pull.Head.Sha,
		BaseRefName: m.BaseRef, HeadRefName: m.HeadRef}
	if r.stats.Draft != nil {
		n.IsDraft = *r.stats.Draft
	}
	if m.Author != "" {
		n.Author = &github.Actor{Login: m.Author, Typename: typ}
	}
	if r.row.LastCommitAt != "" {
		var c github.CommitNode
		c.Commit.CommittedDate = r.row.LastCommitAt
		n.Commits.Nodes = []github.CommitNode{c}
	}
	latest := map[string]github.ReviewNode{}
	for _, rv := range r.stats.Reviews {
		node := github.ReviewNode{Author: &github.Actor{Login: rv.Reviewer, Typename: map[bool]string{true: "Bot", false: "User"}[rv.ReviewerKind == "bot"]},
			State: rv.State, SubmittedAt: rv.SubmittedAt}
		n.Reviews.Nodes = append(n.Reviews.Nodes, node)
		if rv.State != "COMMENTED" || latest[rv.Reviewer].State == "" {
			latest[rv.Reviewer] = node
		}
	}
	sort.SliceStable(n.Reviews.Nodes, func(i, j int) bool { return n.Reviews.Nodes[i].SubmittedAt < n.Reviews.Nodes[j].SubmittedAt })
	n.Reviews.TotalCount = len(n.Reviews.Nodes)
	// GitHub's reviewDecision isn't mirrored: a change request outstanding beats approvals; else approved if any.
	decision := ""
	for _, rv := range latest {
		n.LatestReviews.Nodes = append(n.LatestReviews.Nodes, rv)
		if rv.Author.Typename == "Bot" || rv.Author.Login == m.Author {
			continue
		}
		switch {
		case rv.State == "CHANGES_REQUESTED":
			decision = "CHANGES_REQUESTED"
		case rv.State == "APPROVED" && decision == "":
			decision = "APPROVED"
		}
	}
	if decision != "" {
		n.ReviewDecision = &decision
	}
	for _, a := range r.acts {
		if a.Kind == "comment" || a.Kind == "inline" {
			n.Comments.Nodes = append(n.Comments.Nodes, github.CommentNode{Author: &github.Actor{Login: normalLogin(a.Login),
				Typename: map[bool]string{true: "Bot", false: "User"}[loginKind(a.Login) == "bot"]}, CreatedAt: a.At})
		}
	}
	n.Comments.TotalCount = len(n.Comments.Nodes)
	// GitHub's last ready-for-review event, from the bridge's pr-facts marker: the nag counts "open" from it.
	// Compared as times, so a marker written with an offset rather than "Z" still carries it.
	if ready := parseTime(r.stats.ReadyAt); ready.After(parseTime(m.CreatedAt)) {
		n.TimelineItems.Nodes = []github.TimelineNode{{Typename: "ReadyForReviewEvent", CreatedAt: r.stats.ReadyAt}}
	}
	for _, f := range r.stats.Files {
		n.Files.Nodes = append(n.Files.Nodes, struct {
			Path string `json:"path"`
		}{f})
	}
	for _, l := range r.pull.Labels {
		n.Labels.Nodes = append(n.Labels.Nodes, struct {
			Name string `json:"name"`
		}{l.Name})
	}
	return n
}

// historyFor is the router's history for a merged PR: one row per human reviewer, with their first review.
func historyFor(p db.StatsPR) []db.ReviewHistory {
	if p.MergedAt == "" || p.Author == "" {
		return nil
	}
	files, _ := json.Marshal(p.Files)
	if p.Files == nil {
		files = []byte("[]")
	}
	first := map[string]string{}
	var order []string
	for _, r := range p.Reviews {
		if r.ReviewerKind != "human" || r.Reviewer == p.Author {
			continue
		}
		if at, ok := first[r.Reviewer]; !ok || r.SubmittedAt < at {
			if !ok {
				order = append(order, r.Reviewer)
			}
			first[r.Reviewer] = r.SubmittedAt
		}
	}
	var rows []db.ReviewHistory
	for _, login := range order {
		rows = append(rows, db.ReviewHistory{Repo: p.Repo, Number: p.Number, Author: p.Author, Reviewer: login,
			SubmittedAt: first[login], ReadyAt: p.ReadyAt, MergedAt: p.MergedAt, Tier: p.Tier, Files: string(files)})
	}
	return rows
}

// storeRecords writes the touched PRs' stats rows, the router's history for merged policy-repo PRs, and the
// throughput counter for PRs seen merging. A native PR and its stale mirrored twin with the same GitHub number are
// one PR: the native one wins.
func (s *Syncer) storeRecords(st *repoState) (open []*giteaRecord, err error) {
	rows, err := s.store.ListGiteaPRs(st.full)
	if err != nil {
		return nil, err
	}
	byNumber := map[int]*giteaRecord{}
	for _, row := range rows {
		rec, ok := s.buildRecord(st.name, row)
		if !ok {
			continue
		}
		if prev, dup := byNumber[rec.mirror.Number]; dup && (prev.mirror.Native || !rec.mirror.Native && prev.row.Open) {
			continue
		}
		byNumber[rec.mirror.Number] = rec
	}
	rebuild, _ := s.store.GetConfig(rebuildKey)
	var stat []db.StatsPR
	for _, rec := range byNumber {
		if rec.row.Open {
			open = append(open, rec)
		}
		if !st.touched[rec.row.Idx] && rebuild == "" {
			continue
		}
		if have, err := s.store.GetStatsPR(rec.stats.Repo, rec.stats.Number); err != nil {
			return nil, err
		} else if have != nil && have.SeededUntil != "" {
			rec.stats = mergeSeed(*have, rec.stats, rec.mirror.Facts != nil || rec.mirror.Native)
		}
		stat = append(stat, rec.stats)
		if rec.stats.MergedAt != "" {
			if s.historyRepos[st.full] {
				if err := s.store.UpsertReviewHistory(historyFor(rec.stats)); err != nil {
					return nil, err
				}
			}
			if err := s.store.UpsertMergedPR(st.full, rec.stats.Number, rec.stats.Author, rec.stats.MergedAt); err != nil {
				return nil, err
			}
		}
	}
	sort.Slice(open, func(i, j int) bool { return open[i].mirror.Number < open[j].mirror.Number })
	if err := s.store.UpsertStatsPRs(stat); err != nil {
		return nil, err
	}
	st.records = byNumber
	for _, rec := range open {
		if err := s.addStoredReviews(rec); err != nil {
			return nil, err
		}
	}
	return open, nil
}

// addStoredReviews gives an open PR's record the human, non-author reviews its stats row has and Gitea doesn't.
// A review from before the mirror began is only in the seed; without it the court sends an
// approved PR back to first review. Only the court's view changes: the stats row already has them.
func (s *Syncer) addStoredReviews(rec *giteaRecord) error {
	stored, err := s.store.ListStatsReviews(rec.stats.Repo, rec.stats.Number)
	if err != nil {
		return err
	}
	rec.stats.Reviews = withStoredReviews(rec.stats.Reviews, stored, rec.mirror.Author)
	return nil
}

// withStoredReviews is have plus the stored reviews it lacks, oldest first. A stored review is already there when
// its key is, or when the same person left the same state within reviewGap (the mirror groups inline-only reviews
// under its own keys); a longer gap could swallow a real re-review. Bots, mirrors and the author stay out.
func withStoredReviews(have, stored []db.StatsReview, author string) []db.StatsReview {
	keys := map[string]bool{}
	for _, r := range have {
		keys[r.Key] = true
	}
	out := append([]db.StatsReview(nil), have...)
	for _, r := range stored {
		if keys[r.Key] || r.ReviewerKind != "human" || r.Reviewer == author || r.Reviewer == "" {
			continue
		}
		at, dup := parseTime(r.SubmittedAt), false
		for _, h := range have {
			if h.Reviewer == r.Reviewer && h.State == r.State && absDuration(parseTime(h.SubmittedAt).Sub(at)) <= reviewGap {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, r)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].SubmittedAt < out[j].SubmittedAt })
	return out
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// Reread fetches the given PRs ("owner/repo#123", GitHub numbers) from Gitea now, for the nag's pre-send check.
func (s *Syncer) Reread(keys []string) (map[string]Fresh, error) {
	out := map[string]Fresh{}
	for _, key := range keys {
		full, num, ok := strings.Cut(key, "#")
		_, name, ok2 := strings.Cut(full, "/")
		if !ok || !ok2 {
			return nil, fmt.Errorf("invalid PR key: %s", key)
		}
		rows, err := s.store.ListGiteaPRs(full)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			rec, ok := s.buildRecord(name, row)
			if !ok || fmt.Sprint(rec.mirror.Number) != num {
				continue
			}
			p, err := s.gt.Pull(s.giteaOrg, name, row.Idx)
			if err != nil {
				return nil, fmt.Errorf("reread %s: %w", key, err)
			}
			comments, err := s.gt.IssueComments(s.giteaOrg, name, row.Idx)
			if err != nil {
				return nil, fmt.Errorf("reread %s: %w", key, err)
			}
			var acts []db.GiteaActivity
			for _, c := range comments {
				if a, ok := parseComment(full, c); ok {
					acts = append(acts, a)
				}
			}
			if err := s.store.UpsertGiteaActivity(acts); err != nil {
				return nil, err
			}
			st := &repoState{name: name, full: full, touched: map[int]bool{}, ruleOK: s.commitRuleOK(full)}
			if err := s.refreshPR(st, *p, row, p.State == "open"); err != nil {
				return nil, fmt.Errorf("reread %s: %w", key, err)
			}
			fresh, _ := s.store.ListGiteaPRs(full)
			for _, r := range fresh {
				if r.Idx == row.Idx {
					if rec, ok = s.buildRecord(name, r); ok {
						if err := s.addStoredReviews(rec); err != nil {
							return nil, fmt.Errorf("reread %s: %w", key, err)
						}
						n := rec.node()
						out[key] = Fresh{Open: r.Open, Title: n.Title, Draft: n.IsDraft, Facts: FactsOf(n)}
					}
				}
			}
		}
	}
	return out, nil
}

// isDefaultBranch is whether ref is the repo's default branch: Gitea's default_branch when discovery gave it, else
// main or master.
func isDefaultBranch(ref, def string) bool {
	if def != "" {
		return ref == def
	}
	return ref == "main" || ref == "master"
}

// refsOf is a record's branches for pr_refs (stacks): its head, its base, and the base as a stack base
// when it isn't the default branch.
func (r *giteaRecord) refsOf(def, now string) db.PRRefs {
	out := db.PRRefs{Repo: r.stats.Repo, Number: r.mirror.Number, Head: r.mirror.HeadRef, Base: r.mirror.BaseRef, UpdatedAt: now, HeadSHA: r.pull.Head.Sha}
	// GitHub's base now (the header), else the Gitea PR's base from when the bridge created it: a PR GitHub already
	// retargeted to main before this binary first saw it keeps its stack base when Gitea still has the old one.
	for _, b := range []string{out.Base, r.mirror.GiteaBase} {
		if b != "" && !isDefaultBranch(b, def) {
			out.StackBase = b
			break
		}
	}
	return out
}

// storeRefs writes every record's refs, open or closed, each run: the first run after migration 021 fills the table
// from what's already stored, and a stacked PR's first non-default base is kept when GitHub later retargets it.
func (s *Syncer) storeRefs(name string, recs map[int]*giteaRecord) error {
	now := time.Now().UTC().Format(time.RFC3339)
	var refs []db.PRRefs
	for _, rec := range recs {
		if rec.mirror.HeadRef != "" || rec.mirror.BaseRef != "" || rec.mirror.GiteaBase != "" {
			refs = append(refs, rec.refsOf(s.defaults[name], now))
		}
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].Number < refs[j].Number })
	return s.store.UpsertPRRefs(refs)
}

// StoreAllRefs fills pr_refs from every stored Gitea PR without reading Gitea (a snapshot preview; the sync does the
// same each run). Default branches are main or master.
func (s *Syncer) StoreAllRefs() error {
	rows, err := s.store.ListGiteaPRs("")
	if err != nil {
		return err
	}
	byRepo := map[string]map[int]*giteaRecord{}
	for _, row := range rows {
		_, name, _ := strings.Cut(row.Repo, "/")
		rec, ok := s.buildRecord(name, row)
		if !ok {
			continue
		}
		if byRepo[name] == nil {
			byRepo[name] = map[int]*giteaRecord{}
		}
		if prev, dup := byRepo[name][rec.mirror.Number]; dup && (prev.mirror.Native || !rec.mirror.Native && prev.row.Open) {
			continue
		}
		byRepo[name][rec.mirror.Number] = rec
	}
	for name, recs := range byRepo {
		if err := s.storeRefs(name, recs); err != nil {
			return err
		}
	}
	return nil
}
