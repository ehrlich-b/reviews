// Package sets groups open pull requests into the sets that are reviewed together. It is pure: the open PRs, what was
// posted in the review channel and the clock in, sets out. The same input gives the same ids and revisions in any
// order.
package sets

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// IDRe is what a set id looks like. An id becomes a directory name, so nothing else is ever used as one.
var IDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,99}$`)

// RevisionRe is what a revision looks like: the first 12 hex characters of a sha256.
var RevisionRe = regexp.MustCompile(`^[0-9a-f]{12}$`)

// PR is one open pull request as stored.
type PR struct {
	Repo    string // owner/name
	Number  int
	Title   string
	Author  string
	URL     string
	Ticket  string // the first ticket key in the title, "" for none
	HeadRef string
	BaseRef string
	// DefaultBase is whether BaseRef is the repo's default branch. Such a PR isn't stacked on anything: without this,
	// a PR whose own head is the default branch (a fork's, or a back-merge) would join every PR in the repo.
	DefaultBase bool
	HeadSHA     string
	Tier        string // low, standard or high; "" when unknown
	Draft       bool
	PushedAt    time.Time // when the head last moved; zero when unknown
}

// Key is the PR's name in lower case, as GitHub compares names: "owner/name#12".
func (p PR) Key() string { return Key(p.Repo, p.Number) }

// Key is a PR's name in lower case: "owner/name#12".
func Key(repo string, number int) string {
	return strings.ToLower(repo) + "#" + strconv.Itoa(number)
}

// Input is everything Build reads.
type Input struct {
	PRs          []PR
	Posted       map[string]time.Time // Key -> when it was first posted in the review channel
	TicketTitles map[string]string    // ticket key -> its title, where known
	Now          time.Time
}

// Member is one PR of a set.
type Member struct {
	Repo    string  `json:"repo"`
	Number  int     `json:"number"`
	Title   string  `json:"title"`
	Author  string  `json:"author"`
	URL     string  `json:"url"`
	BaseRef string  `json:"base_ref"`
	HeadSHA string  `json:"head_sha"`
	Tier    *string `json:"tier"`
}

// Key is the member's name in lower case: "owner/name#12".
func (m Member) Key() string { return Key(m.Repo, m.Number) }

// Set is a connected group of open, non-draft PRs with at least one posted in the review channel.
type Set struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	Tickets   []string  `json:"tickets"`
	PostedAt  time.Time `json:"posted_at"` // the first post of any target
	Revision  string    `json:"revision"`
	SettledAt time.Time `json:"settled_at"` // the latest push or post among the targets
	Targets   []Member  `json:"targets"`    // the members that were posted
	Context   []Member  `json:"context"`    // the members nobody posted
}

// Build returns the sets, the newest post first. PRs join by a shared ticket key, or when one's base branch is the
// other's head branch in the same repo. Being posted in the same message joins nothing.
func Build(in Input) []Set {
	var prs []PR
	seen := map[string]bool{}
	for _, p := range in.PRs {
		if !p.Draft && !seen[p.Key()] {
			seen[p.Key()] = true
			prs = append(prs, p)
		}
	}
	sort.Slice(prs, func(i, j int) bool { return before(prs[i].Repo, prs[i].Number, prs[j].Repo, prs[j].Number) })

	parent := make([]int, len(prs))
	for i := range parent {
		parent[i] = i
	}
	var find func(int) int
	find = func(i int) int {
		if parent[i] != i {
			parent[i] = find(parent[i])
		}
		return parent[i]
	}
	byTicket, heads := map[string]int{}, map[string][]int{}
	branch := func(p PR, ref string) string { return strings.ToLower(p.Repo) + "\x00" + ref }
	for i, p := range prs {
		if p.Ticket != "" {
			if first, ok := byTicket[p.Ticket]; ok {
				parent[find(i)] = find(first)
			} else {
				byTicket[p.Ticket] = i
			}
		}
		if p.HeadRef != "" {
			heads[branch(p, p.HeadRef)] = append(heads[branch(p, p.HeadRef)], i)
		}
	}
	for i, p := range prs {
		if p.BaseRef == "" || p.DefaultBase {
			continue
		}
		for _, below := range heads[branch(p, p.BaseRef)] {
			parent[find(i)] = find(below)
		}
	}

	groups := map[int][]PR{}
	for i, p := range prs {
		groups[find(i)] = append(groups[find(i)], p)
	}
	var out []Set
	for _, g := range groups {
		if s, ok := build(g, in); ok {
			out = append(out, s)
		}
	}
	uniqueIDs(out)
	sort.Slice(out, func(i, j int) bool {
		if !out[i].PostedAt.Equal(out[j].PostedAt) {
			return out[i].PostedAt.After(out[j].PostedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func build(g []PR, in Input) (Set, bool) {
	s := Set{Tickets: []string{}, Targets: []Member{}, Context: []Member{}}
	for _, p := range g {
		if p.Ticket != "" && !slices.Contains(s.Tickets, p.Ticket) {
			s.Tickets = append(s.Tickets, p.Ticket)
		}
		m := Member{Repo: p.Repo, Number: p.Number, Title: p.Title, Author: p.Author, URL: p.URL, BaseRef: p.BaseRef, HeadSHA: p.HeadSHA}
		if p.Tier != "" {
			m.Tier = &p.Tier
		}
		posted, ok := in.Posted[p.Key()]
		if !ok {
			s.Context = append(s.Context, m)
			continue
		}
		s.Targets = append(s.Targets, m)
		if s.PostedAt.IsZero() || posted.Before(s.PostedAt) {
			s.PostedAt = posted
		}
		for _, t := range []time.Time{posted, p.PushedAt} {
			// A commit can carry a date in the future. It says nothing about when the push was, and a set that settles in
			// the future, or at every "now", would never be reviewed.
			if t.After(s.SettledAt) && !t.After(in.Now) {
				s.SettledAt = t
			}
		}
	}
	if len(s.Targets) == 0 {
		return s, false
	}
	if s.SettledAt.IsZero() {
		s.SettledAt = s.PostedAt
	}
	s.PostedAt = s.PostedAt.UTC().Truncate(time.Second)
	s.SettledAt = s.SettledAt.UTC().Truncate(time.Second)
	sort.Slice(s.Tickets, func(i, j int) bool { return ticketBefore(s.Tickets[i], s.Tickets[j]) })
	s.Revision = Revision(s.Targets)
	lead := lowest(s.Targets)
	s.ID, s.Title = fmt.Sprintf("%s-%d", short(lead.Repo), lead.Number), lead.Title
	if len(s.Tickets) > 0 {
		s.ID = s.Tickets[0]
		if t := in.TicketTitles[s.ID]; t != "" {
			s.Title = t
		}
	}
	return s, true
}

// Revision names an exact combination of target heads.
func Revision(targets []Member) string {
	lines := make([]string, 0, len(targets))
	for _, t := range targets {
		lines = append(lines, fmt.Sprintf("%s#%d@%s\n", t.Repo, t.Number, t.HeadSHA))
	}
	sort.Strings(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "")))
	return hex.EncodeToString(sum[:])[:12]
}

// uniqueIDs replaces an id that can't be a directory name (a repo called ".github"), or that a ticketless set shares
// with another set (two owners' repos of one name, or repo "API" number 12 beside ticket API-12), with one made from
// the set's lowest target. Ids compare without case, for file systems that do.
func uniqueIDs(ss []Set) {
	uses := map[string]int{}
	for _, s := range ss {
		uses[strings.ToLower(s.ID)]++
	}
	for i, s := range ss {
		ticket := len(s.Tickets) > 0
		if IDRe.MatchString(s.ID) && (ticket || uses[strings.ToLower(s.ID)] == 1) {
			continue
		}
		sum := sha256.Sum256([]byte(lowest(s.Targets).Key()))
		ss[i].ID = "set-" + hex.EncodeToString(sum[:])[:12]
	}
}

// lowest is the lowest-numbered member, the first repo by name on a tie.
func lowest(ms []Member) Member {
	low := ms[0]
	for _, m := range ms[1:] {
		if m.Number < low.Number || (m.Number == low.Number && before(m.Repo, m.Number, low.Repo, low.Number)) {
			low = m
		}
	}
	return low
}

func before(repoA string, a int, repoB string, b int) bool {
	if ra, rb := strings.ToLower(repoA), strings.ToLower(repoB); ra != rb {
		return ra < rb
	}
	return a < b
}

// ticketBefore orders ticket keys by project, then by number: ABC-9 comes before ABC-10.
func ticketBefore(a, b string) bool {
	pa, na, _ := strings.Cut(a, "-")
	pb, nb, _ := strings.Cut(b, "-")
	if pa != pb {
		return pa < pb
	}
	na, nb = strings.TrimLeft(na, "0"), strings.TrimLeft(nb, "0")
	if len(na) != len(nb) {
		return len(na) < len(nb)
	}
	if na != nb {
		return na < nb
	}
	return a < b
}

func short(repo string) string { return repo[strings.IndexByte(repo, '/')+1:] }
