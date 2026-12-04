package nag

import (
	"regexp"
	"sort"
	"strings"
	"time"
)

// Court is whose move it is on a PR, since when, and who is told.
type Court struct {
	Whose   string // nobody, reviewer or author
	State   string
	Since   time.Time
	People  []string // reviewers to tell, in order; the first is told, the rest are backups
	Teams   []string // requested teams, expanded by routing
	TellAll bool     // every person in People was explicitly asked
}

var wipRe = regexp.MustCompile(`(?i)^WIP\b`)

// CourtOf applies design §1 to one PR. The heuristic underneath is the triage one: commits since the last
// non-author human review or comment.
func CourtOf(title string, draft bool, f Facts) Court {
	switch {
	case draft:
		return Court{Whose: "nobody", State: "draft"}
	case wipRe.MatchString(title):
		return Court{Whose: "nobody", State: "wip"}
	case strings.HasPrefix(title, "BLOCKED"):
		return Court{Whose: "nobody", State: "blocked"}
	case f.AuthorKind == "bot":
		return Court{Whose: "nobody", State: "bot-authored"}
	case f.Incomplete != "":
		return Court{Whose: "nobody", State: "incomplete"}
	}

	ready := later(f.CreatedAt, f.ReadyAt)
	var lastActivity time.Time
	lastReview := map[string]time.Time{}
	decisive := map[string]string{} // latest APPROVED / CHANGES_REQUESTED / DISMISSED per reviewer
	decisiveAt := map[string]time.Time{}
	for _, r := range f.Reviews {
		lastActivity = later(lastActivity, r.At)
		lastReview[r.Login] = later(lastReview[r.Login], r.At)
		if r.State == "APPROVED" || r.State == "CHANGES_REQUESTED" || r.State == "DISMISSED" {
			decisive[r.Login], decisiveAt[r.Login] = r.State, r.At
		}
	}
	lastActed := map[string]time.Time{} // anyone's last review or comment
	for l, at := range lastReview {
		lastActed[l] = at
	}
	for _, c := range f.Comments {
		lastActivity = later(lastActivity, c.At)
		lastActed[c.Login] = later(lastActed[c.Login], c.At)
	}
	// A dismissal after someone's last decisive review voids it (GitHub also rewrites the review's state). Only
	// approvals are recorded as dismissals (the sync keeps previousReviewState APPROVED), and only until that
	// reviewer acts again.
	dismissedAt := map[string]time.Time{}
	for _, d := range f.Dismissed {
		if !d.At.Before(decisiveAt[d.Login]) && !lastActed[d.Login].After(d.At) {
			decisive[d.Login] = "DISMISSED"
			dismissedAt[d.Login] = later(dismissedAt[d.Login], d.At)
		}
	}
	newCommits := !lastActivity.IsZero() && f.LastCommitAt.After(lastActivity)

	// Re-requested after reviewing: that person's move, whatever the commits say.
	pending := map[string]bool{}
	for _, l := range f.Requested {
		pending[l] = true
	}
	var rerequested []string
	var rerequestedAt time.Time
	for _, ev := range f.RequestEvents {
		if pending[ev.Login] && !lastReview[ev.Login].IsZero() && ev.At.After(lastReview[ev.Login]) && !contains(rerequested, ev.Login) {
			rerequested = append(rerequested, ev.Login)
			rerequestedAt = later(rerequestedAt, ev.At)
		}
	}
	if len(rerequested) > 0 {
		return Court{Whose: "reviewer", State: "re-requested", Since: later(rerequestedAt, ready), People: rerequested, TellAll: true}
	}

	// A pending request to someone who hasn't reviewed is theirs, whether or not others have reviewed.
	var asked []string
	for _, l := range f.Requested {
		if lastReview[l].IsZero() {
			asked = append(asked, l)
		}
	}
	// A team request only routes a PR nobody has reviewed: after a review it would hand the PR to a stranger.
	if len(asked) > 0 || (len(f.RequestedTeams) > 0 && len(f.Reviews) == 0) {
		since := ready
		if len(f.Reviews) > 0 {
			for _, ev := range f.RequestEvents {
				if contains(asked, ev.Login) {
					since = later(since, ev.At)
				}
			}
		}
		return Court{Whose: "reviewer", State: "requested", Since: since, People: asked, Teams: f.RequestedTeams, TellAll: true}
	}
	if len(f.Reviews) == 0 {
		return Court{Whose: "reviewer", State: "first-review", Since: ready}
	}

	var approvers, requesters, dismissed []string
	for login, st := range decisive {
		switch st {
		case "APPROVED":
			approvers = append(approvers, login)
		case "CHANGES_REQUESTED":
			requesters = append(requesters, login)
		case "DISMISSED":
			if !dismissedAt[login].IsZero() {
				dismissed = append(dismissed, login)
			}
		}
	}
	newestFirst := func(ls []string, at map[string]time.Time) []string {
		sort.Slice(ls, func(i, j int) bool {
			if !at[ls[i]].Equal(at[ls[j]]) {
				return at[ls[i]].After(at[ls[j]])
			}
			return ls[i] < ls[j]
		})
		return ls
	}

	switch {
	case len(requesters) > 0 && newCommits:
		// The change-requester decides; an approver from someone else isn't told.
		return Court{Whose: "reviewer", State: "changes-addressed", Since: later(f.LastCommitAt, ready),
			People: newestFirst(requesters, decisiveAt)}
	case len(requesters) > 0:
		return Court{Whose: "author", State: "changes-requested", Since: later(lastActivity, ready)}
	case len(approvers) > 0:
		var at time.Time
		for _, a := range approvers {
			at = later(at, decisiveAt[a])
		}
		return Court{Whose: "author", State: "approved", Since: later(at, ready)}
	case len(dismissed) > 0:
		// A push dismissed the approval: back to that reviewer, not a new candidate.
		var at time.Time
		for _, d := range dismissed {
			at = later(at, dismissedAt[d])
		}
		return Court{Whose: "reviewer", State: "dismissed", Since: later(at, ready), People: newestFirst(dismissed, dismissedAt)}
	case newCommits:
		var people []string
		for l := range lastReview {
			people = append(people, l)
		}
		return Court{Whose: "reviewer", State: "re-review", Since: later(f.LastCommitAt, ready),
			People: newestFirst(people, lastReview)}
	}
	return Court{Whose: "author", State: "author-respond", Since: later(lastActivity, ready)}
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func contains(ls []string, s string) bool {
	for _, l := range ls {
		if l == s {
			return true
		}
	}
	return false
}

// NagCourtOf is the court as the reviewer nag sees it . CourtOf still drives the
// dashboard; the nag differs in these ways:
//   - Any approval, at any commit (a dismissed one too: approvals stand after rewrites), takes the PR out: the
//     author's court, state "approved". Never routed, listed or missed.
//   - "Changes requested" is the author's court until the author pushes; then it goes back to whoever requested the
//     changes (state "changes-addressed"), unless it has an approval.
//   - A comment is a review, until a follow-up commit: a human non-author's COMMENTED review (GitHub
//     only records one with a body or inline comments) puts the PR in the author's court for that person (state
//     "commented") until the author pushes after it; then it goes back to whoever commented (state
//     "comment-addressed", "(updated after your review)"), as changes requested does. Plain conversation comments
//     (issue comments, not part of a review) don't count.
//   - "Pushes" is f.LastCommitAt, the newest non-merge commit: merging main into the branch answers
//     neither a comment nor changes requested.
//   - A pending review request (someone asked who hasn't reviewed since) is still theirs first.
func NagCourtOf(title string, draft bool, f Facts) Court {
	if c := CourtOf(title, draft, f); c.Whose == "nobody" {
		return c
	}
	ready := later(f.CreatedAt, f.ReadyAt)
	var lastActivity, approvedAt time.Time
	decisive := map[string]string{} // latest APPROVED / CHANGES_REQUESTED per reviewer
	decisiveAt := map[string]time.Time{}
	commentAt := map[string]time.Time{} // latest COMMENTED review per reviewer
	for _, r := range f.Reviews {
		lastActivity = later(lastActivity, r.At)
		switch r.State {
		case "APPROVED", "DISMISSED": // GitHub rewrites a dismissed approval's state; it was still an approval
			approvedAt = later(approvedAt, r.At)
		case "COMMENTED":
			if r.Login != "" && r.Login != f.Author {
				commentAt[r.Login] = later(commentAt[r.Login], r.At)
			}
		}
		if r.State == "APPROVED" || r.State == "CHANGES_REQUESTED" {
			decisive[r.Login], decisiveAt[r.Login] = r.State, r.At
		}
	}
	for _, c := range f.Comments {
		lastActivity = later(lastActivity, c.At)
	}
	for _, d := range f.Dismissed {
		approvedAt = later(approvedAt, d.At)
	}
	if !approvedAt.IsZero() {
		return Court{Whose: "author", State: "approved", Since: later(approvedAt, ready)}
	}
	newestFirst := func(ls []string, at map[string]time.Time) []string {
		sort.Slice(ls, func(i, j int) bool {
			if !at[ls[i]].Equal(at[ls[j]]) {
				return at[ls[i]].After(at[ls[j]])
			}
			return ls[i] < ls[j]
		})
		return ls
	}
	// Commenters are the people whose only standing review is a comment; someone who requested changes is a requester.
	var commenters, addressed []string
	for l, at := range commentAt {
		if decisive[l] != "" {
			continue
		}
		commenters = append(commenters, l)
		if f.LastCommitAt.After(at) {
			addressed = append(addressed, l)
		}
	}
	addressed = newestFirst(addressed, commentAt)
	var requesters []string
	var requestedAt time.Time
	for l, st := range decisive {
		if st == "CHANGES_REQUESTED" {
			requesters = append(requesters, l)
			requestedAt = later(requestedAt, decisiveAt[l])
		}
	}
	if len(requesters) > 0 {
		if f.LastCommitAt.After(requestedAt) {
			// Commenters the push answered come back too, after the requesters.
			people := append(newestFirst(requesters, decisiveAt), addressed...)
			return Court{Whose: "reviewer", State: "changes-addressed", Since: later(f.LastCommitAt, ready), People: people}
		}
		return Court{Whose: "author", State: "changes-requested", Since: later(lastActivity, ready)}
	}
	// A pending request: theirs, whatever comments it has. GitHub drops a request once that person reviews, so this
	// is someone who hasn't reviewed since being asked.
	if len(f.Requested) > 0 || len(f.RequestedTeams) > 0 {
		since := ready
		if len(f.Reviews) > 0 {
			for _, ev := range f.RequestEvents {
				if contains(f.Requested, ev.Login) {
					since = later(since, ev.At)
				}
			}
		}
		return Court{Whose: "reviewer", State: "requested", Since: since, People: append([]string(nil), f.Requested...),
			Teams: f.RequestedTeams, TellAll: true}
	}
	if len(addressed) > 0 {
		return Court{Whose: "reviewer", State: "comment-addressed", Since: later(f.LastCommitAt, ready), People: addressed}
	}
	if len(commenters) > 0 {
		var at time.Time
		for _, l := range commenters {
			at = later(at, commentAt[l])
		}
		return Court{Whose: "author", State: "commented", Since: later(at, ready)}
	}
	return Court{Whose: "reviewer", State: "first-review", Since: ready}
}

// Decisive is a review that counts as acting on a PR for the nag: an approval, "changes requested", or
// a comment review. A plain conversation comment isn't a review and doesn't count.
func Decisive(state string) bool {
	return state == "APPROVED" || state == "CHANGES_REQUESTED" || state == "COMMENTED"
}
