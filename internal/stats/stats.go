// Package stats computes the review-load numbers (review load and visibility) from
// stats_prs and stats_reviews: the same code serves /metrics, the admin pages and calibration against a baseline.
package stats

import (
	"math"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/offday"
)

// Aliases are logins that are one person (LOGIN_ALIASES, "old=new,..."): the first counts as the second.
var Aliases = map[string]string{}

// SetAliases adds LOGIN_ALIASES pairs to Aliases. It runs once at startup, before any report.
func SetAliases(pairs string) {
	for _, pair := range strings.Split(pairs, ",") {
		if k, v, ok := strings.Cut(strings.TrimSpace(pair), "="); ok && strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
			Aliases[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
}

// Canonical is the login that counts for login: its LOGIN_ALIASES target, or itself. After several renames it is the last one.
func Canonical(login string) string { return person(login) }

func person(login string) string {
	for range Aliases { // at most once each: pairs that go in a circle end too
		next := alias(login)
		if next == login {
			break
		}
		login = next
	}
	return login
}

func alias(login string) string {
	if a, ok := Aliases[login]; ok {
		return a
	}
	for old, cur := range Aliases { // GitHub ignores case in a login
		if strings.EqualFold(old, login) {
			return cur
		}
	}
	return login
}

// Options say which PRs and which reviews count.
type Options struct {
	From, To  time.Time // PRs opened in [From, To): every number except the waiting queue and repo depth
	AsOf      time.Time // anything later (reviews, merges, closes, ready events) hasn't happened yet
	DepthFrom time.Time // repo depth counts reviews submitted in [DepthFrom, AsOf]; zero: the window's PRs
	// Readings the calibration tries; the live series use the zero values, which are the baseline method: a
	// bot's review (coderabbitai, Copilot) makes a PR reviewed but is never anyone's load.
	HumanOnly   bool // only a person's review makes a PR reviewed
	EachReview  bool // count every submitted review as load, instead of each reviewer once per PR
	BridgeAsBot bool // leave bridge-shipped PRs out, as if their author were the mirror bot
	DayStart    int  // business day in UTC hours [DayStart, DayEnd); both zero: the whole weekday
	DayEnd      int
}

// Waiting is a ready PR nobody has reviewed yet.
type Waiting struct {
	Repo         string
	Number       int
	Ready        time.Time
	BusinessDays float64
	InWindow     bool // opened inside [From, To)
}

// Person is one login's numbers over the window.
type Person struct {
	Reviews            int // others' PRs reviewed (each once, unless Options.EachReview)
	Authored           int // PRs that needed review
	Approvals          int
	ApprovalsNoComment int
	LinesApproved      int // changed lines of the PRs they approved, each PR once
	PeakWeek           int // most reviews in one week of the window
	weeks              map[int]int
}

// Report is everything the table needs, before it's turned into series or rows.
type Report struct {
	Opt               Options
	Weeks             float64
	NeedsReview       int
	Waiting           []Waiting // oldest first
	FirstReview       []float64 // business hours, ready to first review
	FirstReviewByRepo map[string][]float64
	People            map[string]*Person
	RepoReviews       map[string]map[string]int // repo -> reviewer -> submitted reviews, for repo depth
	Pairs             map[[2]string]int         // author, reviewer -> reviews
	Merged            map[string]int
	Unreviewed        map[string]int // merged with no review
	Cycle             []float64      // business hours, ready to merge
	CycleByRepo       map[string][]float64
	Size              []float64 // changed lines without generated files and lockfiles
	SizeByRepo        map[string][]float64
	UnknownDraft      int // open PRs whose draft state the source doesn't carry: left out
	UnknownMerge      int // closed PRs the source can't say merged or not: left out
}

func parse(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

// ShortRepo is the repo without its owner, as the existing series label it.
func ShortRepo(r string) string {
	if i := strings.LastIndex(r, "/"); i >= 0 {
		return r[i+1:]
	}
	return r
}

// BusinessHours is the time from a to b that falls on a working day (UTC: a weekday that isn't a company holiday)
// inside the business day, in hours.
func BusinessHours(a, b time.Time, dayStart, dayEnd int) float64 {
	if dayStart == 0 && dayEnd == 0 {
		dayEnd = 24
	}
	a, b = a.UTC(), b.UTC()
	if !b.After(a) {
		return 0
	}
	var total time.Duration
	for d := time.Date(a.Year(), a.Month(), a.Day(), 0, 0, 0, 0, time.UTC); d.Before(b); d = d.AddDate(0, 0, 1) {
		if offday.Is(d) {
			continue
		}
		s, e := d.Add(time.Duration(dayStart)*time.Hour), d.Add(time.Duration(dayEnd)*time.Hour)
		if a.After(s) {
			s = a
		}
		if b.Before(e) {
			e = b
		}
		if e.After(s) {
			total += e.Sub(s)
		}
	}
	return total.Hours()
}

// Compute builds the report from PRs and their reviews.
func Compute(prs []db.StatsPR, opt Options) *Report {
	r := &Report{Opt: opt, Weeks: opt.To.Sub(opt.From).Hours() / (24 * 7), FirstReviewByRepo: map[string][]float64{},
		People: map[string]*Person{}, RepoReviews: map[string]map[string]int{}, Pairs: map[[2]string]int{},
		Merged: map[string]int{}, Unreviewed: map[string]int{}, CycleByRepo: map[string][]float64{},
		SizeByRepo: map[string][]float64{}}
	dayLen := float64(opt.DayEnd - opt.DayStart)
	if dayLen == 0 {
		dayLen = 24
	}
	get := func(login string) *Person {
		p, ok := r.People[login]
		if !ok {
			p = &Person{}
			r.People[login] = p
		}
		return p
	}
	for _, pr := range prs {
		created, ready := parse(pr.CreatedAt), parse(pr.ReadyAt)
		if created.After(opt.AsOf) {
			continue
		}
		if pr.AuthorKind == "bot" || pr.AuthorKind == "unknown-author" || pr.Author == "" ||
			(opt.BridgeAsBot && pr.AuthorKind == "bridge") {
			continue
		}
		author := person(pr.Author)
		merged := pr.MergedAt != "" && !parse(pr.MergedAt).After(opt.AsOf)
		closed := pr.ClosedAt != "" && !parse(pr.ClosedAt).After(opt.AsOf)
		// What a mirrored PR without the bridge's facts marker can't say is counted, never guessed.
		if closed && !pr.MergeKnown {
			r.UnknownMerge++
			continue
		}
		if !closed && !merged && pr.Draft == nil {
			r.UnknownDraft++
			continue
		}
		draft := (pr.Draft != nil && *pr.Draft && !closed) || ready.After(opt.AsOf)
		if ready.After(opt.AsOf) {
			ready = created
		}
		if !merged && (closed || draft) {
			continue // needs review: merged, or open and not a draft
		}
		repo := ShortRepo(pr.Repo)
		inWindow := !created.Before(opt.From) && created.Before(opt.To)

		// Which reviews count: someone other than the author, submitted by AsOf. A mirror review on a bridge PR
		// may be the author's own forwarded comment, so it doesn't count.
		var first time.Time
		approvedBy := map[string]bool{}
		counted := map[string]bool{}
		for _, rv := range pr.Reviews {
			at := parse(rv.SubmittedAt)
			who := person(rv.Reviewer)
			if at.After(opt.AsOf) || who == author || (rv.ReviewerKind == "mirror" && pr.AuthorKind == "bridge") {
				continue
			}
			if rv.ReviewerKind != "bot" || !opt.HumanOnly {
				if first.IsZero() || at.Before(first) {
					first = at
				}
			}
			if rv.ReviewerKind != "human" {
				continue // bots and the bridge's one login are nobody's load
			}
			// Repo depth counts every submitted review ("3 or more reviews in that repo"); that reading matches the
			// baseline's top reviewer shares.
			if opt.DepthFrom.IsZero() && inWindow || !opt.DepthFrom.IsZero() && !at.Before(opt.DepthFrom) {
				if r.RepoReviews[repo] == nil {
					r.RepoReviews[repo] = map[string]int{}
				}
				r.RepoReviews[repo][who]++
			}
			if rv.State == "APPROVED" && inWindow {
				p := get(who)
				p.Approvals++
				if !rv.Commented {
					p.ApprovalsNoComment++
				}
				if !approvedBy[who] {
					approvedBy[who] = true
					p.LinesApproved += pr.Lines
				}
			}
			// Load is how many PRs someone reviewed: a second review of the same PR is the same piece of work.
			if counted[who] && !opt.EachReview {
				continue
			}
			counted[who] = true
			if !inWindow {
				continue
			}
			p := get(who)
			p.Reviews++
			if p.weeks == nil {
				p.weeks = map[int]int{}
			}
			w := int(at.Sub(opt.From).Hours() / (24 * 7))
			p.weeks[w]++
			p.PeakWeek = max(p.PeakWeek, p.weeks[w])
			r.Pairs[[2]string{author, who}]++
		}
		if !merged && first.IsZero() {
			r.Waiting = append(r.Waiting, Waiting{Repo: pr.Repo, Number: pr.Number, Ready: ready,
				BusinessDays: BusinessHours(ready, opt.AsOf, opt.DayStart, opt.DayEnd) / dayLen, InWindow: inWindow})
		}
		if !inWindow {
			continue
		}
		r.NeedsReview++
		get(author).Authored++
		if !first.IsZero() {
			h := BusinessHours(ready, first, opt.DayStart, opt.DayEnd)
			r.FirstReview = append(r.FirstReview, h)
			r.FirstReviewByRepo[repo] = append(r.FirstReviewByRepo[repo], h)
		}
		if merged {
			r.Merged[repo]++
			if first.IsZero() {
				r.Unreviewed[repo]++
			}
			h := BusinessHours(ready, parse(pr.MergedAt), opt.DayStart, opt.DayEnd)
			r.Cycle = append(r.Cycle, h)
			r.CycleByRepo[repo] = append(r.CycleByRepo[repo], h)
		}
		r.Size = append(r.Size, float64(pr.SizeLines))
		r.SizeByRepo[repo] = append(r.SizeByRepo[repo], float64(pr.SizeLines))
	}
	sort.Slice(r.Waiting, func(i, j int) bool { return r.Waiting[i].Ready.Before(r.Waiting[j].Ready) })
	return r
}

// Quantile is the nearest-rank quantile of vals (sorted in place).
func Quantile(vals []float64, q float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	sort.Float64s(vals)
	i := int(math.Ceil(q*float64(len(vals)))) - 1
	return vals[max(0, min(i, len(vals)-1))]
}

// Reviewers are the people with at least one review in the window, busiest first.
func (r *Report) Reviewers() []string {
	var out []string
	for login, p := range r.People {
		if p.Reviews > 0 {
			out = append(out, login)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := r.People[out[i]].Reviews, r.People[out[j]].Reviews
		return a > b || a == b && out[i] < out[j]
	})
	return out
}

// TotalReviews is every counted review in the window.
func (r *Report) TotalReviews() int {
	n := 0
	for _, p := range r.People {
		n += p.Reviews
	}
	return n
}

// Gini is the inequality of reviews across reviewers: 0 when everyone does the same, toward 1 when one does all.
func (r *Report) Gini() float64 {
	var xs []float64
	for _, l := range r.Reviewers() {
		xs = append(xs, float64(r.People[l].Reviews))
	}
	n := float64(len(xs))
	if n == 0 {
		return 0
	}
	sort.Float64s(xs)
	var sum, weighted float64
	for i, x := range xs {
		sum += x
		weighted += float64(i+1) * x
	}
	return 2*weighted/(n*sum) - (n+1)/n
}

// Over2x are the reviewers doing more than twice an even share of the window's reviews.
func (r *Report) Over2x() []string {
	reviewers := r.Reviewers()
	var out []string
	for _, l := range reviewers {
		if float64(r.People[l].Reviews) > 2*float64(r.TotalReviews())/float64(len(reviewers)) {
			out = append(out, l)
		}
	}
	return out
}

// TopShare is the share of reviews done by the n busiest reviewers.
func (r *Report) TopShare(n int) float64 {
	reviewers, top := r.Reviewers(), 0
	for i := 0; i < n && i < len(reviewers); i++ {
		top += r.People[reviewers[i]].Reviews
	}
	if total := r.TotalReviews(); total > 0 {
		return float64(top) / float64(total)
	}
	return 0
}

// GiveTake is PRs reviewed over PRs authored, for everyone who both reviewed and authored in the window (the
// baseline's 0.05 floor leaves out authors who never review; they show on /admin/review-load).
func (r *Report) GiveTake() map[string]float64 {
	out := map[string]float64{}
	for l, p := range r.People {
		if p.Authored > 0 && p.Reviews > 0 {
			out[l] = float64(p.Reviews) / float64(p.Authored)
		}
	}
	return out
}

// InBand is the share of give/take ratios inside [lo, hi].
func InBand(ratios map[string]float64, lo, hi float64) float64 {
	if len(ratios) == 0 {
		return 0
	}
	n := 0
	for _, v := range ratios {
		if v >= lo && v <= hi {
			n++
		}
	}
	return float64(n) / float64(len(ratios))
}

// Depth is one repo's qualified reviewers (3+ reviews) and its top reviewer's share of reviews.
func (r *Report) Depth(repo string) (qualified int, topShare float64) {
	total, top := 0, 0
	for _, n := range r.RepoReviews[repo] {
		total += n
		top = max(top, n)
		if n >= 3 {
			qualified++
		}
	}
	if total > 0 {
		topShare = float64(top) / float64(total)
	}
	return qualified, topShare
}

// TopPairsShare is the share of reviews from the n most frequent author-reviewer pairs.
func (r *Report) TopPairsShare(n int) float64 {
	var counts []int
	total := 0
	for _, c := range r.Pairs {
		counts = append(counts, c)
		total += c
	}
	sort.Sort(sort.Reverse(sort.IntSlice(counts)))
	top := 0
	for i := 0; i < n && i < len(counts); i++ {
		top += counts[i]
	}
	if total == 0 {
		return 0
	}
	return float64(top) / float64(total)
}

// NoCommentShare is the share of approvals that said nothing: no body and no inline comment.
func (r *Report) NoCommentShare() float64 {
	a, n := 0, 0
	for _, p := range r.People {
		a += p.Approvals
		n += p.ApprovalsNoComment
	}
	if a == 0 {
		return 0
	}
	return float64(n) / float64(a)
}

// LinesPerWeek is each approver's changed lines approved per week of the window.
func (r *Report) LinesPerWeek() map[string]float64 {
	out := map[string]float64{}
	for l, p := range r.People {
		if p.Approvals > 0 && r.Weeks > 0 {
			out[l] = float64(p.LinesApproved) / r.Weeks
		}
	}
	return out
}

// Values are a map's values, for quantiles.
func Values(m map[string]float64) []float64 {
	var out []float64
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

// Share is the fraction of vals above limit.
func Share(vals []float64, limit float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	n := 0
	for _, v := range vals {
		if v > limit {
			n++
		}
	}
	return float64(n) / float64(len(vals))
}

// Generated is a lockfile or generated source: changed lines nobody reviews line by line, left out of PR size and
// of the router's path familiarity. Hand-written code, shared .proto files included, is not generated.
func Generated(p string) bool {
	base := path.Base(p)
	switch base {
	case "go.sum", "package-lock.json", "yarn.lock", "pnpm-lock.yaml", "Cargo.lock", "poetry.lock", "uv.lock",
		"Gemfile.lock", "composer.lock", "flake.lock", "generated.go": // generated.go: gqlgen's output
		return true
	}
	for _, suf := range []string{".pb.go", ".pb.gw.go", ".pb.validate.go", "_pb2.py", "_pb2_grpc.py", ".gen.go", "_gen.go",
		"_generated.go", ".min.js", ".snap"} {
		if strings.HasSuffix(base, suf) {
			return true
		}
	}
	for _, dir := range []string{"vendor", "mocks"} {
		if strings.HasPrefix(p, dir+"/") || strings.Contains(p, "/"+dir+"/") {
			return true
		}
	}
	return strings.HasPrefix(base, "mock_") || strings.HasPrefix(base, "zz_generated")
}

// MaxPerWeek is the busiest reviewer's PRs reviewed per week of the window (the baseline's "max"), and the most anyone
// reviewed in a single week.
func (r *Report) MaxPerWeek() (avg float64, peak int) {
	for _, l := range r.Reviewers() {
		if r.Weeks > 0 {
			avg = max(avg, float64(r.People[l].Reviews)/r.Weeks)
		}
		peak = max(peak, r.People[l].PeakWeek)
	}
	return avg, peak
}

// NoCommentByReviewer is the share of approvals without a comment for each of the n busiest reviewers who
// approved anything, lowest first: the baseline's "by reviewer" range is its first and last values.
func (r *Report) NoCommentByReviewer(n int) []float64 {
	var out []float64
	reviewers := r.Reviewers()
	for _, l := range reviewers[:min(n, len(reviewers))] {
		if p := r.People[l]; p.Approvals > 0 {
			out = append(out, float64(p.ApprovalsNoComment)/float64(p.Approvals))
		}
	}
	sort.Float64s(out)
	return out
}

// NeedsReviewPerWeek is PRs needing review per week of the window, with and without the repos in leaveOut (such
// as a repo of product docs).
func (r *Report) NeedsReviewPerWeek(leaveOut ...string) (without, all float64) {
	if r.Weeks <= 0 {
		return 0, 0
	}
	n := r.NeedsReview
	for _, repo := range leaveOut {
		n -= len(r.SizeByRepo[repo])
	}
	return float64(n) / r.Weeks, float64(r.NeedsReview) / r.Weeks
}

// WaitingOver counts waiting PRs older than days business days.
func (r *Report) WaitingOver(days float64) int {
	n := 0
	for _, w := range r.Waiting {
		if w.BusinessDays > days {
			n++
		}
	}
	return n
}

// WaitingOverCalendar counts waiting PRs ready for longer than d of wall-clock time ("older than 30 days").
func (r *Report) WaitingOverCalendar(d time.Duration) int {
	n := 0
	for _, w := range r.Waiting {
		if r.Opt.AsOf.Sub(w.Ready) > d {
			n++
		}
	}
	return n
}

// SLA is how the window's PRs did against a first-review target of hours business hours: PRs whose first review
// came later than that, PRs reviewed in time, and ready PRs in the window still waiting past it. A PR still
// waiting past the target is a miss too: it can only be reviewed late.
type SLA struct {
	Hours                 float64
	Late, OnTime, Waiting int
}

// Missed is late plus still waiting past the target.
func (s SLA) Missed() int { return s.Late + s.Waiting }

// MissShare is missed over every PR the target applies to: reviewed ones, and waiting ones past the target.
func (s SLA) MissShare() float64 {
	if n := s.Late + s.OnTime + s.Waiting; n > 0 {
		return float64(s.Missed()) / float64(n)
	}
	return 0
}

// FirstReviewSLA scores the window against a first-review target in business hours.
func (r *Report) FirstReviewSLA(hours float64) SLA {
	s := SLA{Hours: hours}
	for _, h := range r.FirstReview {
		if h > hours {
			s.Late++
		} else {
			s.OnTime++
		}
	}
	s.Waiting = len(r.SLAWaiting(hours))
	return s
}

// SLAWaiting is the PRs FirstReviewSLA counts as still waiting past the target: opened in the window, ready, no
// review yet, waiting more than hours business hours. reviews_sla_waiting_nag_prs splits exactly these.
func (r *Report) SLAWaiting(hours float64) []Waiting {
	dayLen := float64(r.Opt.DayEnd - r.Opt.DayStart)
	if dayLen == 0 {
		dayLen = 24
	}
	var out []Waiting
	for _, w := range r.Waiting {
		if w.InWindow && w.BusinessDays*dayLen > hours {
			out = append(out, w)
		}
	}
	return out
}
