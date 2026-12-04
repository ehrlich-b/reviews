package server

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/nag"
	"github.com/ehrlich-b/reviews/internal/stats"
)

// /me: each reviewer's own page, linked from every DM: their batches in the DM's two lists, the ones
// they passed on, their own PRs open too long, and their digest stats. With the DM's signed link it has an
// "I can't review this" button per batch; without one (an admin session, or anyone else) it is read-only.

// meBatch is one batch on the page, with what its buttons need.
type meBatch struct {
	nag.Batch
	Anchor, Assigned    string
	User, Sig           string // the page's own link, for the forms
	DeclineSig, UndoSig string // the per-batch action signatures; "" means no button
	AckSig, UnackSig    string // "I'll review this" and its Undo
	AckedOn             string // when they acked it, as the page shows it
	Passed              bool
	Rerouted            string     // why Undo is gone
	Reason              string     // their own decline's "Why?", on a passed-on batch
	PassedBy            []passedBy // others who passed it on before it reached this person
	// Per PR: each PR row has the batch's actions for that PR alone.
	Rows []mePR
	// "Ask someone to review": the batch's form signature and its datalist of people.
	AskSig  string
	AskList string // the datalist's id
	AskKey  string // what its ask form targets: the batch key, or "passed:<key>" for its "Passed on" card
	AskOpts []askOpt
}

// mePR is one PR row of a batch on /me, with its own signed actions (BatchSig over the PR's key).
type mePR struct {
	nag.BatchPR
	Anchor, User, Sig                     string
	AckSig, UnackSig, DeclineSig, UndoSig string
	AskSig, AskList                       string
	Acked, ShowAcked                      bool // ShowAcked: tagged on its row, when not every PR is acked
	Rerouted                              string
}

// askFormData is what one "Ask someone to review" form needs.
type askFormData struct{ User, Sig, Key, Bsig, List, ID string }

// AskForm is the batch's ask form.
func (m meBatch) AskForm() askFormData {
	key := m.Key
	if m.AskKey != "" {
		key = m.AskKey
	}
	return askFormData{User: m.User, Sig: m.Sig, Key: key, Bsig: m.AskSig, List: m.AskList, ID: "b-" + m.Anchor}
}

// AskForm is the PR's ask form, over its batch's datalist.
func (r mePR) AskForm() askFormData {
	return askFormData{User: r.User, Sig: r.Sig, Key: r.Key, Bsig: r.AskSig, List: r.AskList, ID: "p-" + r.Anchor}
}

// askOpt is one person in the ask dropdown: their login, and "(away until <date>)" when they are.
type askOpt struct{ Login, Note string }

// meAsked is one ask this person made that is still in force, with its Cancel.
type meAsked struct {
	Askee, Batch, PRs, Since string
	User, Sig, Target        string
	CancelSig                string
}

// meRange is an "I'm away" range on /me: current (in nag_optouts) or upcoming (nag_away_ranges), with its Cancel.
type meRange struct {
	From, To, Target, CancelSig string
	Current, Admin              bool
}

// passedBy is "Passed on by X: <reason>" on the page of whoever a declined batch moved to. Plain text, escaped by
// the template; it never goes into a Slack DM.
type passedBy struct{ Login, Reason string }

// meAuthor is one of their own PRs open too long, with its silence button: per PR, signed like the
// decline, with an Undo. Silenced stops only that PR's "open too long" line.
type meAuthor struct {
	Key, Anchor, Name, URL, Title, Open string
	User, Sig                           string
	Silenced                            bool
	SilenceSig, UnsilenceSig            string
}

// MaxReasonLen is the longest "Why? (optional)" a decline keeps, in characters.
const MaxReasonLen = 500

type mePageData struct {
	Login, AsOf, Note, Err, Flash string
	FlashBad                      bool
	TodayCount, PreviousCount     string
	Today, Previous, Passed       []meBatch
	Authors                       []meAuthor
	OpenDays                      int
	D7, D28                       nagMissWindow
	StatsMode                     string
	// "I'm away" (in advance too): AwayUntil is the last day away now ("" not away); AwaySig and
	// BackSig sign the form and the current away's Cancel; AwayMin and AwayMax bound the first day (today to
	// MaxAwayStartDays out), AwayLastMax the last. Ranges lists the current away and every upcoming range.
	User, Sig, AwayUntil, AwaySig, BackSig, AwayMin, AwayMax, AwayLastMax string
	Ranges                                                                []meRange
	Asked                                                                 []meAsked
}

// meView is what /me shows login at now: the plan as the tick makes it in the current mode.
type meView struct {
	p       *nag.Planner
	entries []nag.Entry
	lists   nag.Lists
	mode    nag.Mode
	err     string
}

func (s *Server) meView(now time.Time, login string) (*meView, error) {
	mode, _ := s.nagMode()
	if mode == nag.Off {
		mode = nag.Shadow // the page still shows what shadow would; nothing here sends
	}
	people, err := s.nagPeople()
	if err != nil {
		return nil, err
	}
	gate := s.freshness(now)
	v := &meView{mode: mode}
	p, prs, err := s.planner(now, mode, gate.TierKnown, people)
	var closed *gateClosed
	if errors.As(err, &closed) {
		v.err = "Nothing is planned right now: " + closed.why
	} else if err != nil {
		return nil, err
	}
	v.p = p
	v.entries = p.Plan(prs)
	v.lists = p.Lists(login, v.entries)
	return v, nil
}

// meSigned checks the page's signature: the user it was made for, unexpired. It returns its expiry day.
func (s *Server) meSigned(user, sig string, now time.Time) (string, bool) {
	if sig == "" {
		return "", false
	}
	return s.nagLinksAt(now).ValidMe(user, sig, now)
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	user, sig := r.URL.Query().Get("user"), r.URL.Query().Get("sig")
	if user == "" {
		http.Error(w, "missing ?user=", 400)
		return
	}
	s.renderMe(w, s.now(), user, sig, "", false)
}

func (s *Server) renderMe(w http.ResponseWriter, now time.Time, user, sig, flash string, flashBad bool) {
	until, signed := s.meSigned(user, sig, now)
	login := stats.Canonical(user)
	v, err := s.meView(now, login)
	if err != nil {
		log.Printf("me %s: %v", login, err)
		http.Error(w, "internal error", 500)
		return
	}
	d := mePageData{Login: login, AsOf: now.In(nyLoc()).Format("Mon Jan 2, 3:04 PM MST"), Err: v.err, Flash: flash, FlashBad: flashBad,
		OpenDays: s.nagThresholdDays, StatsMode: v.mode.String()}
	// Labels and values only: no mode, no explanations.
	if !signed {
		d.Note = "Read-only"
		if sig != "" {
			d.Note = "Link expired or invalid · read-only"
		}
	}
	links := s.nagLinksAt(now)
	optouts, err := s.store.ListNagOptOuts(now.UTC().Format(time.RFC3339))
	if err != nil {
		log.Printf("me %s: %v", login, err)
	}
	notMe := map[string][]db.NagOptOut{} // PR -> its declines
	silenced := map[string]bool{}
	awayUntil := ""
	for _, o := range optouts {
		o.Login = stats.Canonical(o.Login)
		switch o.Kind {
		case "notme":
			notMe[o.PR] = append(notMe[o.PR], o)
		case "silence":
			if o.Login == login {
				silenced[o.PR] = true
			}
		case "away":
			if o.Login == login && o.Until > awayUntil {
				awayUntil = o.Until
			}
		}
	}
	people, _ := s.nagPeople()
	d.User, d.Sig = user, sig
	loc := nag.Location(people[login].TZ)
	switch {
	case awayUntil >= forever:
		d.AwayUntil = "further notice (set by the admin)" // a manual strike: only the admin lifts it
		d.Ranges = append(d.Ranges, meRange{From: "now", To: "further notice (set by the admin)", Current: true, Admin: true})
	case awayUntil != "":
		d.AwayUntil = awayLabel(awayUntil, people[login].TZ)
		r := meRange{From: "now", To: d.AwayUntil, Current: true}
		if signed {
			d.BackSig = links.BatchSig("back", user, "away", until)
			r.CancelSig = d.BackSig
		}
		d.Ranges = append(d.Ranges, r)
	}
	if awayUntil < forever {
		if ranges, err := s.store.ListNagAwayRanges(now.UTC().Format(time.RFC3339)); err == nil {
			for _, rg := range ranges {
				if stats.Canonical(rg.Login) != login {
					continue
				}
				r := meRange{From: parseTime(rg.Start).In(loc).Format("Mon Jan 2"), To: awayLabel(rg.Until, people[login].TZ), Target: rg.Start}
				if signed {
					r.CancelSig = links.BatchSig("awaycancel", user, rg.Start, until)
				}
				d.Ranges = append(d.Ranges, r)
			}
		}
		if signed {
			d.AwaySig = links.BatchSig("away", user, "away", until)
			local := now.In(loc)
			d.AwayMin = local.Format("2006-01-02")
			d.AwayMax = local.AddDate(0, 0, MaxAwayStartDays).Format("2006-01-02")
			d.AwayLastMax = local.AddDate(0, 0, MaxAwayStartDays+MaxAwayDays).Format("2006-01-02")
		}
	}
	askable := s.askable(v, now, login, people)
	liveAsks := v.p.LiveAsks()
	anchors := map[string]int{} // a split batch can be two lines (Lists): each needs its own id and datalist
	conv := func(b nag.Batch) meBatch {
		a := anchor(b.Key)
		if anchors[a]++; anchors[a] > 1 {
			a = fmt.Sprintf("%s-%d", a, anchors[a])
		}
		m := meBatch{Batch: b, Anchor: a, User: user, Sig: sig}
		if b.Day != "" {
			if t, err := time.Parse("2006-01-02", b.Day); err == nil {
				m.Assigned = t.Format("Mon Jan 2")
			}
		}
		if signed {
			m.DeclineSig = links.BatchSig("decline", user, b.Key, until)
			if !b.Acked.IsZero() {
				m.UnackSig = links.BatchSig("unack", user, b.Key, until)
			} else if b.Holder == login {
				m.AckSig = links.BatchSig("ack", user, b.Key, until)
			}
		}
		if !b.Acked.IsZero() {
			m.AckedOn = b.Acked.In(nyLoc()).Format("Mon Jan 2")
		}
		m.AskList = "ask-" + m.Anchor
		m.AskOpts = askOptions(askable, login, v.p, b, liveAsks)
		if signed && len(m.AskOpts) > 0 {
			m.AskSig = links.BatchSig("ask", user, b.Key, until)
		}
		for _, pr := range b.PRs {
			row := mePR{BatchPR: pr, Anchor: anchor(pr.Key), User: user, Sig: sig, AskList: m.AskList}
			_, row.Acked = v.p.Acked[pr.Key+"|"+login]
			if signed {
				if len(b.PRs) > 1 {
					row.DeclineSig = links.BatchSig("decline", user, pr.Key, until)
					if row.Acked {
						row.UnackSig = links.BatchSig("unack", user, pr.Key, until)
					} else if b.Holder == login {
						row.AckSig = links.BatchSig("ack", user, pr.Key, until)
					}
				}
				if len(m.AskOpts) > 0 && len(b.PRs) > 1 {
					row.AskSig = links.BatchSig("ask", user, pr.Key, until)
				}
			}
			m.Rows = append(m.Rows, row)
		}
		all := true
		for _, r := range m.Rows {
			all = all && r.Acked
		}
		for i := range m.Rows {
			m.Rows[i].ShowAcked = m.Rows[i].Acked && !all
		}
		seen := map[string]int{}
		today := now.In(nyLoc()).Format("2006-01-02")
		movedHere := b.Holder == login || b.Day == today // "Passed on by" is for whoever it moved to, not earlier holders
		for _, k := range v.p.BatchPRs(b.Key) {
			for _, o := range notMe[k] {
				if o.Login == login {
					if o.Reason != "" {
						m.Reason = o.Reason
					}
					continue
				}
				if !movedHere {
					continue
				}
				if i, ok := seen[o.Login]; ok {
					if m.PassedBy[i].Reason == "" {
						m.PassedBy[i].Reason = o.Reason
					}
					continue
				}
				seen[o.Login] = len(m.PassedBy)
				m.PassedBy = append(m.PassedBy, passedBy{Login: o.Login, Reason: o.Reason})
			}
		}
		return m
	}
	for _, b := range v.lists.Today {
		d.Today = append(d.Today, conv(b))
	}
	for _, b := range v.lists.Previous {
		d.Previous = append(d.Previous, conv(b))
	}
	for _, b := range v.lists.Passed {
		m := conv(b)
		m.DeclineSig, m.AckSig, m.UnackSig, m.AckedOn, m.Passed, m.Status = "", "", "", "", true, ""
		if m.AskSig != "" { // the same batch can be in today's or previous days' list too: ask about these PRs
			m.AskKey = passedPrefix + b.Key
			m.AskSig = links.BatchSig("ask", user, m.AskKey, until)
		}
		why, err := s.rerouted(v, login, b.Key)
		if err != nil {
			log.Printf("me %s: %v", login, err)
		}
		m.Rerouted = why
		if signed && why == "" {
			m.UndoSig = links.BatchSig("undo", user, b.Key, until)
		}
		for i := range m.Rows {
			r := &m.Rows[i]
			r.DeclineSig, r.AckSig, r.UnackSig = "", "", ""
			if len(m.Rows) < 2 {
				continue // the batch's own Undo is this PR's
			}
			if r.Rerouted, err = s.reroutedPRs(v, login, []string{r.Key}); err != nil {
				log.Printf("me %s: %v", login, err)
			}
			if signed && r.Rerouted == "" {
				r.UndoSig = links.BatchSig("undo", user, r.Key, until)
			}
		}
		d.Passed = append(d.Passed, m)
	}
	d.Asked = s.myAsks(v, login, liveAsks, people, user, sig, until, signed)
	d.TodayCount = countLabel(v.lists.Today)
	d.PreviousCount = countLabel(v.lists.Previous)
	for _, e := range v.entries {
		if e.Recipient == login && e.Court == "author" {
			a := meAuthor{Key: e.PRKey(), Anchor: anchor(e.PRKey()), Name: fmt.Sprintf("%s#%d", shortRepo(e.Repo), e.Number), URL: e.URL, Title: e.Title,
				Open: nag.OpenFor(e.Since, now), User: user, Sig: sig, Silenced: silenced[e.PRKey()]}
			if signed && a.Silenced {
				a.UnsilenceSig = links.BatchSig("unsilence", user, a.Key, until)
			} else if signed {
				a.SilenceSig = links.BatchSig("silence", user, a.Key, until)
			}
			d.Authors = append(d.Authors, a)
		}
	}
	if rs, err := s.nagRoutings(now, now.AddDate(0, 0, -29), v.mode, people); err == nil {
		var mine []nag.Routing
		for _, r := range rs {
			if r.Login == login {
				mine = append(mine, r)
			}
		}
		d.D7 = missWindow(nag.MissStats(mine, now.In(nyLoc()).AddDate(0, 0, -7).Format("2006-01-02"))[login])
		d.D28 = missWindow(nag.MissStats(mine, now.In(nyLoc()).AddDate(0, 0, -28).Format("2006-01-02"))[login])
	} else {
		log.Printf("me %s: routings: %v", login, err)
	}
	var b bytes.Buffer
	if err := s.tmpl.ExecuteTemplate(&b, "me", d); err != nil {
		log.Printf("me %s: render: %v", login, err)
		http.Error(w, "internal error", 500)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Referrer-Policy", "no-referrer") // the signed link stays off other sites' logs
	w.Write(b.Bytes())
}

// countLabel is a list's count on /me: no units in anything reviewers read; /nag keeps them.
func countLabel(bs []nag.Batch) string { return fmt.Sprint(len(bs)) }

func anchor(key string) string {
	return strings.NewReplacer("/", "-", "#", "-", ":", "-").Replace(key)
}

// rerouted is why a passed-on batch can't be undone: a digest has already given it to someone else since login
// declined it. "" means Undo still works.
func (s *Server) rerouted(v *meView, login, batch string) (string, error) {
	return s.reroutedPRs(v, login, v.p.BatchPRs(batch))
}

// reroutedPRs is rerouted for some of a batch's PRs (Undo per PR): "" while no digest has listed any
// of them to anyone else since login declined it. Each PR answers to its own decline's time: a batch's Undo after
// an earlier per-PR decline that has since gone to someone else must not take that one back.
func (s *Server) reroutedPRs(v *meView, login string, keys []string) (string, error) {
	first := ""
	for _, k := range keys {
		prs, at := s.declinedOf(v, login, []string{k})
		if len(prs) == 0 {
			continue
		}
		got, err := s.store.NagReroutedAfter(prs, login, at, v.mode.String())
		if err != nil {
			return "", err
		}
		if got != "" && (first == "" || strings.SplitN(got, "|", 2)[1] < strings.SplitN(first, "|", 2)[1]) {
			first = got
		}
	}
	if first == "" {
		return "", nil
	}
	who, when, _ := strings.Cut(first, "|")
	label := when
	if t, err := time.Parse(time.RFC3339, when); err == nil {
		label = t.In(nyLoc()).Format("Mon 3:04 PM MST")
	}
	return fmt.Sprintf("re-routed to %s, %s", who, label), nil
}

// declinedPRs is the batch's PRs login has a "not me" on, and the latest of those marks' times.
func (s *Server) declinedPRs(v *meView, login, batch string) ([]string, string) {
	return s.declinedOf(v, login, v.p.BatchPRs(batch))
}

// declinedOf is which of keys login has a "not me" on, and the latest of those marks' times.
func (s *Server) declinedOf(v *meView, login string, keys []string) ([]string, string) {
	optouts, err := s.store.ListNagOptOuts(v.p.Now.UTC().Format(time.RFC3339))
	if err != nil {
		return nil, ""
	}
	in := map[string]bool{}
	for _, k := range keys {
		in[k] = true
	}
	var prs []string
	at := ""
	for _, o := range optouts {
		if o.Kind == "notme" && stats.Canonical(o.Login) == login && in[o.PR] {
			prs = append(prs, o.PR)
			if o.At > at { // the latest decline: an older per-PR "not me" isn't this one
				at = o.At
			}
		}
	}
	return prs, at
}

// meAction is a POST from a /me button: the page's signature for user, and the action's own for this batch or, per
// PR, this PR (the form's "batch" carries either key; for silence and unsilence, the form's "pr").
func (s *Server) meAction(w http.ResponseWriter, r *http.Request, action string) (user, sig, batch string, now time.Time, ok bool) {
	now = s.now()
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", 400)
		return
	}
	field := "batch"
	if action == "silence" || action == "unsilence" { // per PR; decline, undo, ack and unack are per batch
		field = "pr"
	}
	if action == "away" || action == "back" { // per person: "what" is always "away"
		field = "what"
	}
	if action == "awaycancel" { // an upcoming range, by its start
		field = "start"
	}
	if action == "unask" { // "askee|batch"
		field = "target"
	}
	user, sig, batch = r.PostForm.Get("user"), r.PostForm.Get("sig"), r.PostForm.Get(field)
	until, signed := s.meSigned(user, sig, now)
	if !signed || batch == "" || !s.nagLinksAt(now).ValidBatch(r.PostForm.Get("bsig"), action, user, batch, until) {
		http.Error(w, "This link isn't valid for that. Open your page from the link in your latest review DM.", 403)
		return
	}
	return user, sig, batch, now, true
}

// meTarget is what a batch action's "batch" field names in login's lists: a whole batch (its key) or one PR of it.
// A lone PR is its own batch. It returns the batch, the PRs the action covers, and whether it's the
// whole batch.
func meTarget(lists [][]nag.Batch, target string) (b *nag.Batch, prs []string, whole bool) {
	for _, bs := range lists {
		for i := range bs {
			if bs[i].Key == target {
				return &bs[i], nil, true
			}
		}
	}
	for _, bs := range lists {
		for i := range bs {
			for _, pr := range bs[i].PRs {
				if pr.Key == target {
					return &bs[i], []string{pr.Key}, false
				}
			}
		}
	}
	return nil, nil, false
}

// handleMeDecline is "I can't review this": for the whole batch, a "not me" on every PR of it for 30 days (the
// planner forgets a PR once it closes), so the next tick routes it down the ranking through the usual walk, cap and
// exclusions; for one PR, a "not me" on that PR only: they keep the rest, and the PRs of a batch they
// declined become their own unit that routes on together.
func (s *Server) handleMeDecline(w http.ResponseWriter, r *http.Request) {
	user, sig, target, now, ok := s.meAction(w, r, "decline")
	if !ok {
		return
	}
	reason, okReason := cleanReason(r.PostForm.Get("reason"))
	if !okReason {
		s.renderMe(w, now, user, sig, fmt.Sprintf("Reason over %d characters · not recorded", MaxReasonLen), true)
		return
	}
	login := stats.Canonical(user)
	v, err := s.meView(now, login)
	if err != nil {
		log.Printf("me decline: %v", err)
		http.Error(w, "internal error", 500)
		return
	}
	found, prs, whole := meTarget([][]nag.Batch{v.lists.Today, v.lists.Previous}, target)
	if found == nil {
		s.renderMe(w, now, user, sig, "Not in your lists", true)
		return
	}
	if whole {
		prs = v.p.BatchPRs(found.Key) // every PR in the batch, not just the ones listed to them
	}
	at := now.UTC().Format(time.RFC3339)
	until := now.Add(nag.MeLife).UTC().Format(time.RFC3339)
	for _, pr := range prs {
		if err := s.store.SetNagOptOut(db.NagOptOut{Login: login, PR: pr, Kind: "notme", Until: until, At: at, Reason: reason}); err != nil {
			log.Printf("me decline: %v", err)
			http.Error(w, "internal error", 500)
			return
		}
	}
	if err := s.store.DeleteNagMarks(login, "ack", prs); err != nil { // a decline ends their ack
		log.Printf("me decline: %v", err)
		http.Error(w, "internal error", 500)
		return
	}
	if err := s.endAsksOf(login, prs); err != nil { // and asks of them: for good, not only while the "not me" lasts
		log.Printf("me decline: %v", err)
		http.Error(w, "internal error", 500)
		return
	}
	s.invalidateNagPage()
	log.Printf("nag: %s can't review %s (%d PRs)", login, target, len(prs))
	s.renderMe(w, now, user, sig, "Passed on", false)
}

// cleanReason is a decline's "Why? (optional)" as stored: plain text on one line, control characters as spaces,
// trimmed. False when it is over MaxReasonLen characters. It is escaped wherever it's shown and never sent to Slack.
func cleanReason(s string) (string, bool) {
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) || r == '\u2028' || r == '\u2029' {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, "\uFFFD")))
	return s, utf8.RuneCountInString(s) <= MaxReasonLen
}

// handleMeSilence silences the "open too long" line for one of the user's own PRs open too long: a
// nag_optouts row of kind "silence" on that PR, until Undo. The PR stays in /nag's 30-day list, the miss stats and
// "Open authored PRs", and its author stays in the pool.
func (s *Server) handleMeSilence(w http.ResponseWriter, r *http.Request) {
	user, sig, pr, now, ok := s.meAction(w, r, "silence")
	if !ok {
		return
	}
	login := stats.Canonical(user)
	v, err := s.meView(now, login)
	if err != nil {
		log.Printf("me silence: %v", err)
		http.Error(w, "internal error", 500)
		return
	}
	mine := false
	for _, e := range v.entries {
		if e.Recipient == login && e.Court == "author" && e.PRKey() == pr {
			mine = true
		}
	}
	if !mine {
		s.renderMe(w, now, user, sig, "Not in your PRs open too long", true)
		return
	}
	if err := s.store.SetNagOptOut(db.NagOptOut{Login: login, PR: pr, Kind: "silence", Until: forever, // until Undo; the planner forgets a PR once it closes

		At: now.UTC().Format(time.RFC3339)}); err != nil {
		log.Printf("me silence: %v", err)
		http.Error(w, "internal error", 500)
		return
	}
	s.invalidateNagPage()
	log.Printf("nag: %s silenced %s", login, pr)
	s.renderMe(w, now, user, sig, "Silenced", false)
}

// handleMeUnsilence is the silence's Undo.
func (s *Server) handleMeUnsilence(w http.ResponseWriter, r *http.Request) {
	user, sig, pr, now, ok := s.meAction(w, r, "unsilence")
	if !ok {
		return
	}
	login := stats.Canonical(user)
	optouts, err := s.store.ListNagOptOuts(now.UTC().Format(time.RFC3339))
	if err != nil {
		log.Printf("me unsilence: %v", err)
		http.Error(w, "internal error", 500)
		return
	}
	var logins []string
	for _, o := range optouts {
		if o.Kind == "silence" && o.PR == pr && stats.Canonical(o.Login) == login {
			logins = append(logins, o.Login) // the stored login, which may be an alias's
		}
	}
	if len(logins) == 0 {
		s.renderMe(w, now, user, sig, "Not silenced", true)
		return
	}
	for _, l := range logins {
		if err := s.store.DeleteNagSilence(l, pr); err != nil {
			log.Printf("me unsilence: %v", err)
			http.Error(w, "internal error", 500)
			return
		}
	}
	s.invalidateNagPage()
	log.Printf("nag: %s unsilenced %s", login, pr)
	s.renderMe(w, now, user, sig, "Undone", false)
}

// handleMeAck is "I'll review this": an "ack" mark on every PR of a batch they hold, with no time
// limit, or on one PR of it. What they acked stays with them, never re-routed for a missed digest, and isn't a
// miss while acked; it leaves when approved, merged or closed, or when they decline it. Acking one PR makes only that
// PR stick: the rest of the batch can still move on after a missed digest.
func (s *Server) handleMeAck(w http.ResponseWriter, r *http.Request) {
	user, sig, target, now, ok := s.meAction(w, r, "ack")
	if !ok {
		return
	}
	login := stats.Canonical(user)
	v, err := s.meView(now, login)
	if err != nil {
		log.Printf("me ack: %v", err)
		http.Error(w, "internal error", 500)
		return
	}
	found, prs, whole := meTarget([][]nag.Batch{v.lists.Today, v.lists.Previous}, target)
	if found == nil || found.Holder != login {
		s.renderMe(w, now, user, sig, "Not yours now", true)
		return
	}
	if whole {
		for _, pr := range v.p.BatchPRs(found.Key) {
			if !v.p.NotMe[pr+"|"+login] { // a PR they passed on stays passed on
				prs = append(prs, pr)
			}
		}
	}
	at := now.UTC().Format(time.RFC3339)
	for _, pr := range prs {
		if err := s.store.SetNagOptOut(db.NagOptOut{Login: login, PR: pr, Kind: "ack", Until: forever, At: at}); err != nil {
			log.Printf("me ack: %v", err)
			http.Error(w, "internal error", 500)
			return
		}
	}
	s.invalidateNagPage()
	log.Printf("nag: %s acked %s (%d PRs)", login, target, len(prs))
	s.renderMe(w, now, user, sig, "Acked: you'll review "+targetName(found, prs, whole), false)
}

// targetName is how a flash names what an action covered: the batch's label, or the one PR.
func targetName(b *nag.Batch, prs []string, whole bool) string {
	if !whole && len(prs) == 1 {
		for _, pr := range b.PRs {
			if pr.Key == prs[0] {
				return pr.Name
			}
		}
	}
	if b.Label != "" {
		return b.Label
	}
	var names []string
	for _, pr := range b.PRs {
		names = append(names, pr.Name)
	}
	return strings.Join(names, ", ")
}

// handleMeUnack is the ack's Undo, for the batch or one PR.
func (s *Server) handleMeUnack(w http.ResponseWriter, r *http.Request) {
	user, sig, target, now, ok := s.meAction(w, r, "unack")
	if !ok {
		return
	}
	login := stats.Canonical(user)
	v, err := s.meView(now, login)
	if err != nil {
		log.Printf("me unack: %v", err)
		http.Error(w, "internal error", 500)
		return
	}
	prs := v.p.BatchPRs(target)
	if len(prs) == 0 {
		if _, _, whole := meTarget([][]nag.Batch{v.lists.Today, v.lists.Previous}, target); !whole {
			prs = []string{target} // one PR
		}
	}
	if err := s.store.DeleteNagMarks(login, "ack", prs); err != nil {
		log.Printf("me unack: %v", err)
		http.Error(w, "internal error", 500)
		return
	}
	s.invalidateNagPage()
	log.Printf("nag: %s un-acked %s", login, target)
	s.renderMe(w, now, user, sig, "Undone", false)
}

// handleMeUndo takes a decline back, for the batch or one PR, only while no digest has given any of
// those PRs to someone else since.
func (s *Server) handleMeUndo(w http.ResponseWriter, r *http.Request) {
	user, sig, target, now, ok := s.meAction(w, r, "undo")
	if !ok {
		return
	}
	login := stats.Canonical(user)
	v, err := s.meView(now, login)
	if err != nil {
		log.Printf("me undo: %v", err)
		http.Error(w, "internal error", 500)
		return
	}
	keys := v.p.BatchPRs(target)
	if len(keys) == 0 {
		keys = []string{target} // one PR of a batch
	}
	prs, _ := s.declinedOf(v, login, keys)
	if len(prs) == 0 {
		s.renderMe(w, now, user, sig, "Nothing to undo", true)
		return
	}
	why, err := s.reroutedPRs(v, login, keys)
	if err != nil {
		log.Printf("me undo: %v", err)
		http.Error(w, "internal error", 500)
		return
	}
	if why != "" {
		s.renderMe(w, now, user, sig, "Can't undo · "+why, true)
		return
	}
	if err := s.store.DeleteNagNotMe(login, prs); err != nil {
		log.Printf("me undo: %v", err)
		http.Error(w, "internal error", 500)
		return
	}
	s.invalidateNagPage()
	log.Printf("nag: %s took back %s", login, target)
	s.renderMe(w, now, user, sig, "Undone", false)
}

// MaxAwayDays is the longest "I'm away" range: its last day at most this many days after its first.
const MaxAwayDays = 30

// MaxAwayStartDays is how far out a range's first day may be (away in advance).
const MaxAwayStartDays = 90

// handleMeAway is "I'm away" (in advance too): a first day (today, or up to MaxAwayStartDays out) and
// a last day (on or after it, at most MaxAwayDays after it), through that day in their zone. One starting today is the
// existing away opt-out: no DM, no new routing, and what they hold moves on at the next tick. One starting later is
// stored in nag_away_ranges, which older binaries never read, so nothing changes before its first day; the tick moves it
// into nag_optouts when it starts. Several upcoming ranges are fine. It never replaces the admin's strike.
func (s *Server) handleMeAway(w http.ResponseWriter, r *http.Request) {
	user, sig, _, now, ok := s.meAction(w, r, "away")
	if !ok {
		return
	}
	login := stats.Canonical(user)
	people, _ := s.nagPeople()
	loc := nag.Location(people[login].TZ)
	today := now.In(loc)
	today = time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, loc)
	fromS := r.PostForm.Get("from")
	if fromS == "" {
		fromS = today.Format("2006-01-02") // the old form: away from today
	}
	from, err1 := time.ParseInLocation("2006-01-02", fromS, loc)
	last, err2 := time.ParseInLocation("2006-01-02", r.PostForm.Get("until"), loc)
	switch {
	case err1 != nil || err2 != nil:
		s.renderMe(w, now, user, sig, "Pick a first and a last day", true)
		return
	case from.Before(today) || from.After(today.AddDate(0, 0, MaxAwayStartDays)):
		s.renderMe(w, now, user, sig, fmt.Sprintf("Pick a first day from today to %d days out", MaxAwayStartDays), true)
		return
	case last.Before(from) || last.After(from.AddDate(0, 0, MaxAwayDays)):
		s.renderMe(w, now, user, sig, fmt.Sprintf("Pick a last day from the first day to %d days after it", MaxAwayDays), true)
		return
	}
	optouts, err := s.store.ListNagOptOuts(now.UTC().Format(time.RFC3339))
	if err != nil {
		log.Printf("me away: %v", err)
		http.Error(w, "internal error", 500)
		return
	}
	current := ""
	for _, o := range optouts {
		if o.Kind == "away" && stats.Canonical(o.Login) == login {
			if o.Until >= forever {
				s.renderMe(w, now, user, sig, "Away is set by the admin", true)
				return
			}
			current = max(current, o.Until)
		}
	}
	at := now.UTC().Format(time.RFC3339)
	until := last.AddDate(0, 0, 1).UTC().Format(time.RFC3339) // through the last day
	if from.Equal(today) {
		if err := s.store.SetNagOptOut(db.NagOptOut{Login: login, Kind: "away", Until: max(until, current), At: at}); err != nil {
			log.Printf("me away: %v", err)
			http.Error(w, "internal error", 500)
			return
		}
	} else if err := s.store.AddNagAwayRange(db.NagAwayRange{Login: login, Start: from.UTC().Format(time.RFC3339), Until: until, At: at}); err != nil {
		log.Printf("me away: %v", err)
		http.Error(w, "internal error", 500)
		return
	}
	s.invalidateNagPage()
	log.Printf("nag: %s away %s to %s", login, from.Format("2006-01-02"), last.Format("2006-01-02"))
	msg := "Away until " + last.Format("Mon Jan 2")
	if !from.Equal(today) {
		msg = "Away " + from.Format("Mon Jan 2") + " to " + last.Format("Mon Jan 2")
	}
	s.renderMe(w, now, user, sig, msg, false)
}

// handleMeAwayCancel cancels an upcoming range (one that hasn't started; a started one is Undo on the current away).
func (s *Server) handleMeAwayCancel(w http.ResponseWriter, r *http.Request) {
	user, sig, start, now, ok := s.meAction(w, r, "awaycancel")
	if !ok {
		return
	}
	login := stats.Canonical(user)
	ranges, err := s.store.ListNagAwayRanges(now.UTC().Format(time.RFC3339))
	if err != nil {
		log.Printf("me away cancel: %v", err)
		http.Error(w, "internal error", 500)
		return
	}
	done := false
	for _, rg := range ranges {
		if rg.Start == start && stats.Canonical(rg.Login) == login {
			if _, err := s.store.DeleteNagAwayRange(rg.Login, rg.Start); err != nil {
				log.Printf("me away cancel: %v", err)
				http.Error(w, "internal error", 500)
				return
			}
			done = true
		}
	}
	if !done {
		s.renderMe(w, now, user, sig, "No such range", true)
		return
	}
	s.invalidateNagPage()
	log.Printf("nag: %s cancelled the away range from %s", login, start)
	s.renderMe(w, now, user, sig, "Cancelled", false)
}

// handleMeBack is the away's Undo. It removes only an away they set themselves, never the admin's strike.
func (s *Server) handleMeBack(w http.ResponseWriter, r *http.Request) {
	user, sig, _, now, ok := s.meAction(w, r, "back")
	if !ok {
		return
	}
	login := stats.Canonical(user)
	optouts, err := s.store.ListNagOptOuts(now.UTC().Format(time.RFC3339))
	if err != nil {
		log.Printf("me back: %v", err)
		http.Error(w, "internal error", 500)
		return
	}
	var logins []string
	for _, o := range optouts {
		if o.Kind != "away" || stats.Canonical(o.Login) != login {
			continue
		}
		if o.Until >= forever {
			s.renderMe(w, now, user, sig, "Away is set by the admin", true)
			return
		}
		logins = append(logins, o.Login) // the stored login, which may be an alias's
	}
	if len(logins) == 0 {
		s.renderMe(w, now, user, sig, "Not away", true)
		return
	}
	for _, l := range logins {
		if err := s.store.DeleteNagMarks(l, "away", []string{""}); err != nil {
			log.Printf("me back: %v", err)
			http.Error(w, "internal error", 500)
			return
		}
	}
	s.invalidateNagPage()
	log.Printf("nag: %s is back", login)
	s.renderMe(w, now, user, sig, "Undone", false)
}

// handleAdminMeLink is a signed /me link for anyone, so the admin can open any reviewer's page (in shadow, too).
func (s *Server) handleAdminMeLink(w http.ResponseWriter, r *http.Request) {
	user := r.URL.Query().Get("user")
	if user == "" {
		http.Error(w, "missing ?user=", 400)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprintln(w, s.nagLinksAt(s.now()).MeURL(user))
}

func (s *Server) now() time.Time {
	if s.clock != nil {
		return s.clock()
	}
	return time.Now()
}

func (s *Server) invalidateNagPage() {
	s.nagPageMu.Lock()
	s.nagPageHTML = nil
	s.nagPageMu.Unlock()
}
