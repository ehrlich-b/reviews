package server

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/nag"
	"github.com/ehrlich-b/reviews/internal/stats"
	reviewsync "github.com/ehrlich-b/reviews/internal/sync"
)

// "Ask someone to review". On /me, each batch and each PR has a form with a
// searchable dropdown (an <input list> over a server-rendered <datalist>) of the people we know about: everyone the
// nag can DM (on the live allowlist, with a Slack mapping, not a bot), less the person asking, the PRs' authors and
// anyone already asked. Someone away is listed "(away until <date>)"; an ask to them waits until they're back. An
// ask is stored in nag_asks (migration 020) and listed in the person's next DM; nothing is requested on GitHub.

// askable is everyone the nag can DM, each with "(away until <date>)" when they're away now.
func (s *Server) askable(v *meView, now time.Time, login string, people map[string]nag.Person) []askOpt {
	allow := s.nagSettings.Allowlist
	useAllow := len(allow) > 0 // NAG_LIVE_ALLOWLIST, whatever the mode right now
	away := s.awayUntilLabels(now, people)
	var out []askOpt
	for l, p := range people {
		if p.SlackID == "" || (useAllow && !allow[l]) || reviewsync.ReviewerKind(l, "") != "human" || stats.Canonical(l) != l {
			continue
		}
		o := askOpt{Login: l}
		if a := away[l]; a != "" {
			o.Note = "away until " + a
		}
		out = append(out, o)
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Login) < strings.ToLower(out[j].Login) })
	return out
}

// awayUntilLabels is, per login away now, the last day away as /me shows it.
func (s *Server) awayUntilLabels(now time.Time, people map[string]nag.Person) map[string]string {
	out := map[string]string{}
	nowS := now.UTC().Format(time.RFC3339)
	until := map[string]string{}
	if optouts, err := s.store.ListNagOptOuts(nowS); err == nil {
		for _, o := range optouts {
			if o.Kind == "away" {
				l := stats.Canonical(o.Login)
				until[l] = max(until[l], o.Until)
			}
		}
	}
	if ranges, err := s.store.ListNagAwayRanges(nowS); err == nil {
		for _, r := range ranges {
			if r.Start <= nowS {
				l := stats.Canonical(r.Login)
				until[l] = max(until[l], r.Until)
			}
		}
	}
	for l, u := range until {
		if u >= forever {
			out[l] = "further notice"
		} else {
			out[l] = awayLabel(u, people[l].TZ)
		}
	}
	return out
}

// passedPrefix marks an ask form's target as a batch's "Passed on" card, which can share its key with the same
// batch's card in today's or previous days' list.
const passedPrefix = "passed:"

// askOptions is the dropdown for one batch: askable people other than the asker, its PRs' authors, anyone already
// asked to review one of its PRs, and anyone who passed on one of them ("not me" in force: an ask of them would never
// be in force, so the asker would believe a request went out that never does).
func askOptions(all []askOpt, login string, p *nag.Planner, b nag.Batch, live []nag.Ask) []askOpt {
	skip := map[string]bool{login: true}
	in := map[string]bool{}
	for _, pr := range b.PRs {
		in[pr.Key] = true
		if a := p.Author(pr.Key); a != "" {
			skip[a] = true
		}
		for _, o := range all {
			if p.NotMe[pr.Key+"|"+o.Login] {
				skip[o.Login] = true
			}
		}
	}
	for _, a := range live {
		if in[a.PR] {
			skip[a.Askee] = true
		}
	}
	var out []askOpt
	for _, o := range all {
		if !skip[o.Login] {
			out = append(out, o)
		}
	}
	return out
}

// myAsks is the asks login made that are still in force, one row per person and batch, each with its Cancel.
func (s *Server) myAsks(v *meView, login string, live []nag.Ask, people map[string]nag.Person, user, sig, until string, signed bool) []meAsked {
	type key struct{ askee, batch string }
	rows := map[key]*meAsked{}
	var order []key
	links := s.nagLinksAt(v.p.Now)
	for _, a := range live {
		if a.Asker != login {
			continue
		}
		b, _ := v.p.BatchOf(a.PR)
		if b == "" {
			b = a.PR
		}
		k := key{a.Askee, b}
		r := rows[k]
		if r == nil {
			label := v.p.PRName(a.PR)
			if g, ok := strings.CutPrefix(b, "group:"); ok && !strings.HasPrefix(g, "posted:") {
				label = g
			} else if ok {
				label = "No ticket"
			}
			r = &meAsked{Askee: a.Askee, Batch: label, Since: a.At.In(nag.Location(people[login].TZ)).Format("Mon Jan 2"),
				User: user, Sig: sig, Target: a.Askee + "|" + b}
			if signed {
				r.CancelSig = links.BatchSig("unask", user, r.Target, until)
			}
			rows[k] = r
			order = append(order, k)
		}
		if r.PRs != "" {
			r.PRs += ", "
		}
		r.PRs += v.p.PRName(a.PR)
	}
	var out []meAsked
	for _, k := range order {
		out = append(out, *rows[k])
	}
	return out
}

// whoField is the people an ask form names: every "who" value, commas allowed, trimmed and de-duplicated.
func whoField(vals []string) []string {
	var out []string
	for _, v := range vals {
		for _, w := range strings.Split(v, ",") {
			if w = strings.TrimSpace(w); w != "" && !containsLogin(out, w) {
				out = append(out, w)
			}
		}
	}
	return out
}

func containsLogin(ls []string, l string) bool {
	for _, x := range ls {
		if strings.EqualFold(x, l) {
			return true
		}
	}
	return false
}

// handleMeAsk is "Ask someone to review": for a batch on their page (its PRs as listed there) or one PR of it, one
// ask per person named and PR. Everyone named must be in the dropdown; nothing is stored otherwise.
func (s *Server) handleMeAsk(w http.ResponseWriter, r *http.Request) {
	user, sig, target, now, ok := s.meAction(w, r, "ask")
	if !ok {
		return
	}
	login := stats.Canonical(user)
	v, err := s.meView(now, login)
	if err != nil {
		log.Printf("me ask: %v", err)
		http.Error(w, "internal error", 500)
		return
	}
	lists := [][]nag.Batch{v.lists.Today, v.lists.Previous, v.lists.Passed}
	if k, ok := strings.CutPrefix(target, passedPrefix); ok { // a "Passed on" card: the PRs passed on
		lists, target = [][]nag.Batch{v.lists.Passed}, k
	}
	found, prs, whole := meTarget(lists, target)
	if found == nil {
		s.renderMe(w, now, user, sig, "Not in your lists", true)
		return
	}
	if whole {
		for _, pr := range found.PRs {
			prs = append(prs, pr.Key)
		}
	}
	people, _ := s.nagPeople()
	opts := askOptions(s.askable(v, now, login, people), login, v.p, *found, v.p.LiveAsks())
	byLower := map[string]string{}
	for _, o := range opts {
		byLower[strings.ToLower(o.Login)] = o.Login
	}
	who := whoField(r.PostForm["who"])
	if len(who) == 0 {
		s.renderMe(w, now, user, sig, "Pick someone to ask", true)
		return
	}
	var names []string
	for _, w0 := range who {
		l, ok := byLower[strings.ToLower(stats.Canonical(w0))]
		if !ok {
			s.renderMe(w, now, user, sig, fmt.Sprintf("%s can't be asked here · nothing recorded", w0), true)
			return
		}
		names = append(names, l)
	}
	at := now.UTC().Format(time.RFC3339)
	n := 0
	for _, l := range names {
		for _, pr := range prs {
			if v.p.Author(pr) == l {
				continue
			}
			if err := s.store.AddNagAsk(db.NagAsk{Asker: login, Askee: l, PR: pr, At: at}); err != nil {
				log.Printf("me ask: %v", err)
				http.Error(w, "internal error", 500)
				return
			}
			n++
		}
	}
	s.invalidateNagPage()
	log.Printf("nag: %s asked %s to review %s (%d asks)", login, strings.Join(names, ", "), target, n)
	s.renderMe(w, now, user, sig, "Asked "+strings.Join(names, ", ")+" to review "+targetName(found, prs, whole), false)
}

// handleMeUnask is the asker's Cancel: their asks of one person on one batch's PRs.
func (s *Server) handleMeUnask(w http.ResponseWriter, r *http.Request) {
	user, sig, target, now, ok := s.meAction(w, r, "unask")
	if !ok {
		return
	}
	login := stats.Canonical(user)
	askee, batch, okT := strings.Cut(target, "|")
	if !okT {
		s.renderMe(w, now, user, sig, "Nothing to cancel", true)
		return
	}
	asks, err := s.store.ListNagAsks()
	if err != nil {
		log.Printf("me unask: %v", err)
		http.Error(w, "internal error", 500)
		return
	}
	v, err := s.meView(now, login)
	if err != nil {
		log.Printf("me unask: %v", err)
		http.Error(w, "internal error", 500)
		return
	}
	in := map[string]bool{batch: true}
	for _, k := range v.p.BatchPRs(batch) {
		in[k] = true
	}
	n := 0
	for _, a := range asks {
		if stats.Canonical(a.Asker) == login && stats.Canonical(a.Askee) == askee && in[a.PR] {
			if err := s.store.DeleteNagAsk(a.Asker, a.Askee, a.PR); err != nil {
				log.Printf("me unask: %v", err)
				http.Error(w, "internal error", 500)
				return
			}
			n++
		}
	}
	if n == 0 {
		s.renderMe(w, now, user, sig, "Nothing to cancel", true)
		return
	}
	s.invalidateNagPage()
	log.Printf("nag: %s cancelled %d asks of %s", login, n, askee)
	s.renderMe(w, now, user, sig, "Cancelled", false)
}

// nagAskRow is one open ask on /nag: who asked whom, which PRs, since when.
type nagAskRow struct{ Asker, Askee, PRs, Since string }

// askRows is every ask in force, one row per asker, person asked and batch, oldest first.
func (s *Server) askRows(now time.Time, mode nag.Mode, people map[string]nag.Person) ([]nagAskRow, error) {
	p, prs, err := s.planner(now, mode, true, people)
	if err != nil {
		var closed *gateClosed
		if !errorsAs(err, &closed) {
			return nil, err
		}
	}
	if p == nil {
		return nil, nil
	}
	p.Plan(prs)
	type key struct{ asker, askee, batch string }
	rows := map[key]*nagAskRow{}
	var order []key
	for _, a := range p.LiveAsks() {
		b, _ := p.BatchOf(a.PR)
		k := key{a.Asker, a.Askee, b}
		r := rows[k]
		if r == nil {
			r = &nagAskRow{Asker: a.Asker, Askee: a.Askee, Since: a.At.In(nyLoc()).Format("Mon Jan 2, 3:04 PM")}
			rows[k] = r
			order = append(order, k)
		} else {
			r.PRs += " "
		}
		r.PRs += p.PRName(a.PR)
	}
	var out []nagAskRow
	for _, k := range order {
		out = append(out, *rows[k])
	}
	return out, nil
}

func errorsAs(err error, target any) bool { return errors.As(err, target) }

// endAsksOf deletes the asks of login to review prs: they declined them, which ends an ask for good, not only while
// the 30-day "not me" lasts.
func (s *Server) endAsksOf(login string, prs []string) error {
	asks, err := s.store.ListNagAsks()
	if err != nil {
		return err
	}
	in := map[string]bool{}
	for _, pr := range prs {
		in[pr] = true
	}
	for _, a := range asks {
		if in[a.PR] && stats.Canonical(a.Askee) == login {
			if err := s.store.DeleteNagAsk(a.Asker, a.Askee, a.PR); err != nil {
				return err
			}
		}
	}
	return nil
}
