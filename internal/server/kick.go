package server

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/results"
	"github.com/ehrlich-b/reviews/internal/sets"
)

// kickAuth guards the kick routes with RESULTS_KICK_TOKEN: a kick spends money, so reading isn't enough.
func (s *Server) kickAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.kickToken == "" || s.resultsToken == "" || s.chunkResults == "" {
			jsonError(w, http.StatusNotFound, "kicks are not configured")
			return
		}
		scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		is := func(want string) bool { // hashed to equal lengths, so the comparison takes the same time
			a, b := sha256.Sum256([]byte(strings.TrimSpace(token))), sha256.Sum256([]byte(want))
			return subtle.ConstantTimeCompare(a[:], b[:]) == 1 && strings.EqualFold(scheme, "Bearer")
		}
		switch {
		case is(s.kickToken):
			next(w, r)
		case is(s.resultsToken):
			jsonError(w, http.StatusForbidden, "this token only reads; a kick needs the kick token")
		default:
			w.Header().Set("WWW-Authenticate", "Bearer")
			jsonError(w, http.StatusUnauthorized, "want Authorization: Bearer <kick token>")
		}
	}
}

// upcoming is what is known about the reviews to come, for one request.
type upcoming struct {
	queue *results.Queue
	kicks []db.Kick // the unused ones and today's
	now   time.Time
	open  map[string]time.Time // set id -> its newest kick that no run took
	use   func(db.Kick)        // stores that a kick is over
}

// upcoming reads the scheduler's file and the kicks, and stores which kicks the file says were taken: a later file may
// not name them, and a kick must not come back.
func (s *Server) upcoming(store *results.Store, open []sets.Set, now time.Time) (*upcoming, error) {
	kicks, err := s.store.Kicks(utcDay(now))
	if err != nil {
		return nil, err
	}
	u := &upcoming{now: now, queue: store.Queue(now), kicks: kicks, open: map[string]time.Time{}}
	u.use = func(k db.Kick) {
		if err := s.store.UseKick(k.ID, now); err != nil {
			log.Printf("results: %v", err) // the next read tries again
		}
	}
	for _, k := range kicks {
		if k.Used {
			continue
		}
		id := kickedSet(k, open)
		if id == "" {
			continue
		}
		if u.queue != nil {
			if u.queue.Sets[id].Used(k.At) {
				u.use(k)
				continue
			}
		}
		if k.At.After(u.open[id]) {
			u.open[id] = k.At
		}
	}
	return u, nil
}

// kickedSet is the open set a kick is for: the one that still holds one of its PRs, since commits and merges change a
// set's revision and id. When the kicked set split up it is the one that kept the id, else the first by id: one kick never
// starts two reviews. "" when all its PRs are gone.
func kickedSet(k db.Kick, open []sets.Set) string {
	id := ""
	for _, set := range open {
		if !sharesTarget(k, set) {
			continue
		}
		if set.ID == k.SetID {
			return set.ID
		}
		if id == "" || set.ID < id {
			id = set.ID
		}
	}
	return id
}

func sharesTarget(k db.Kick, set sets.Set) bool {
	return slices.ContainsFunc(set.Targets, func(m sets.Member) bool { return slices.Contains(k.PRs, m.Key()) })
}

// state is a set's entry in the queue: its review, and what is to come. A set with no Revision is not open.
func (u *upcoming) state(store *results.Store, set sets.Set, heads map[string]string) (queueSet, error) {
	st, err := store.Status(set.ID, results.Current{Revision: set.Revision, Targets: set.Targets, Heads: heads})
	if err != nil {
		return queueSet{}, err
	}
	if set.Revision == "" {
		return queueSet{set, st, notOpen()}, nil
	}
	current := st.Status == results.Done && !st.Stale
	if _, ok := u.open[set.ID]; ok && current {
		// What it was for is reviewed, undone or merged: the kick is over. Kept, it would start a review of a later push.
		for _, k := range u.kicks {
			if !k.Used && kickedSet(k, []sets.Set{set}) != "" {
				u.use(k)
			}
		}
		delete(u.open, set.ID)
	}
	var kicked *time.Time
	if at, ok := u.open[set.ID]; ok {
		kicked = &at
	}
	next := results.NextReview(u.queue, set.ID, set.Revision, kicked, current)
	return queueSet{set, st.With(next, set.Revision, u.queue != nil, u.now), next}, nil
}

// notOpen is what is to come for a set or PR that isn't in the queue: nothing.
func notOpen() results.Next {
	reason := results.ReasonNone
	return results.Next{State: results.None, Reason: &reason}
}

func setHolding(open []sets.Set, pr string) (sets.Set, bool) {
	for _, set := range open {
		for _, ms := range [][]sets.Member{set.Targets, set.Context} {
			if slices.ContainsFunc(ms, func(m sets.Member) bool { return m.Key() == pr }) {
				return set, true
			}
		}
	}
	return sets.Set{}, false
}

func (s *Server) handleKickSet(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !sets.IDRe.MatchString(id) {
		jsonError(w, http.StatusBadRequest, "want /api/sets/ID/kick")
		return
	}
	s.kick(w, r, "set "+id, func(open []sets.Set) (sets.Set, bool) {
		for _, set := range open {
			if set.ID == id {
				return set, true
			}
		}
		return sets.Set{}, false
	})
}

func (s *Server) handleKickPR(w http.ResponseWriter, r *http.Request) {
	owner, repo, num := r.PathValue("owner"), r.PathValue("repo"), r.PathValue("number")
	if !chunkNameRe.MatchString(owner) || !chunkNameRe.MatchString(repo) || !chunkNumberRe.MatchString(num) {
		jsonError(w, http.StatusBadRequest, "want /api/prs/OWNER/REPO/NUMBER/kick")
		return
	}
	number, _ := strconv.Atoi(num)
	key := sets.Key(owner+"/"+repo, number)
	s.kick(w, r, key, func(open []sets.Set) (sets.Set, bool) { return setHolding(open, key) })
}

// kick asks for a review of the set find picks. It starts nothing itself: the scheduler reads the kick from the queue.
func (s *Server) kick(w http.ResponseWriter, r *http.Request, what string, find func([]sets.Set) (sets.Set, bool)) {
	var body struct {
		By string `json:"by"`
	}
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body)
	body.By = strings.TrimSpace(body.By)
	if err != nil || body.By == "" || len(body.By) > 200 || strings.ContainsFunc(body.By, unicode.IsControl) {
		jsonError(w, http.StatusBadRequest, `want a body like {"by": "alice"}`)
		return
	}
	s.kickMu.Lock()
	defer s.kickMu.Unlock()
	now := s.now()
	open, heads, err := s.currentSets(now)
	if err != nil {
		s.resultsError(w, what, err)
		return
	}
	set, ok := find(open)
	if !ok {
		noReview(w, "not in a posted set: post the PR in the review channel first", results.None, notOpen())
		return
	}
	store, err := results.Open(s.chunkResults)
	if err != nil {
		s.resultsError(w, what, err)
		return
	}
	defer store.Close()
	coming, err := s.upcoming(store, open, now)
	if err != nil {
		s.resultsError(w, what, err)
		return
	}
	q, err := coming.state(store, set, heads)
	if err != nil {
		s.resultsError(w, what, err)
		return
	}
	answer := func(code int, msg string) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(code)
		out := map[string]any{"schema_version": 1, "id": set.ID, "revision": set.Revision, "review": q.Review, "next": q.Next}
		if msg != "" {
			out["error"] = msg
		}
		json.NewEncoder(w).Encode(out)
	}
	if q.Review.Status == results.Done && !q.Review.Stale {
		answer(http.StatusOK, "")
		return
	}
	if q.Next.State == results.Running || q.Next.KickedAt != nil {
		answer(http.StatusAccepted, "")
		return
	}
	today := 0
	for _, k := range coming.kicks {
		if !k.At.Before(utcDay(now)) && (k.SetID == set.ID || sharesTarget(k, set)) {
			today++
		}
	}
	if today >= s.kicksPerDay {
		w.Header().Set("Retry-After", strconv.Itoa(int(utcDay(now).Add(24*time.Hour).Sub(now).Seconds())+1))
		answer(http.StatusTooManyRequests, fmt.Sprintf("this set was kicked %d times today, which is the limit; it resets at 00:00 UTC", today))
		return
	}
	k := db.Kick{SetID: set.ID, By: body.By, At: now.UTC().Truncate(time.Millisecond)}
	for _, t := range set.Targets {
		k.PRs = append(k.PRs, t.Key())
	}
	if err := s.store.AddKick(k); err != nil {
		s.resultsError(w, what, err)
		return
	}
	log.Printf("kick: set %s at %s by %q (%d of %d today)", set.ID, set.Revision, body.By, today+1, s.kicksPerDay)
	coming.open[set.ID] = k.At
	if q, err = coming.state(store, set, heads); err != nil {
		s.resultsError(w, what, err)
		return
	}
	answer(http.StatusAccepted, "")
}

func utcDay(t time.Time) time.Time { return t.UTC().Truncate(24 * time.Hour) }
