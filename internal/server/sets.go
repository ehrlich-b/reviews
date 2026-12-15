package server

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ehrlich-b/reviews/internal/results"
	"github.com/ehrlich-b/reviews/internal/reviewsposted"
	"github.com/ehrlich-b/reviews/internal/sets"
)

// resultsAuth guards the set and review routes with RESULTS_API_TOKEN: findings quote private code and unfixed
// security holes. Without a token or a results tree the routes don't exist.
func (s *Server) resultsAuth(next http.HandlerFunc) http.HandlerFunc {
	want := sha256.Sum256([]byte(s.resultsToken))
	return func(w http.ResponseWriter, r *http.Request) {
		if s.resultsToken == "" {
			jsonError(w, http.StatusNotFound, "review results are not configured")
			return
		}
		scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		got := sha256.Sum256([]byte(strings.TrimSpace(token))) // equal lengths, so the comparison takes the same time
		if subtle.ConstantTimeCompare(got[:], want[:]) != 1 || !strings.EqualFold(scheme, "Bearer") {
			w.Header().Set("WWW-Authenticate", "Bearer")
			jsonError(w, http.StatusUnauthorized, "want Authorization: Bearer <token>")
			return
		}
		if s.chunkResults == "" {
			jsonError(w, http.StatusNotFound, "review results are not configured")
			return
		}
		next(w, r)
	}
}

// queueSet is one set of the queue with its review's state.
type queueSet struct {
	sets.Set
	Review results.Status `json:"review"`
	Next   results.Next   `json:"next"`
}

// handleSets serves the queue: every open posted set, the newest post first; with ?ticket= only those that hold the key.
func (s *Server) handleSets(w http.ResponseWriter, r *http.Request) {
	now := s.now()
	open, heads, err := s.currentSets(now)
	if err != nil {
		s.resultsError(w, "sets", err)
		return
	}
	store, err := results.Open(s.chunkResults)
	if err != nil {
		s.resultsError(w, "sets", err)
		return
	}
	defer store.Close()
	coming, err := s.upcoming(store, open, now)
	if err != nil {
		s.resultsError(w, "sets", err)
		return
	}
	// A key asked for and left empty matches nothing: answering with every set would be taken for that ticket's.
	byTicket, ticket := r.URL.Query().Has("ticket"), strings.TrimSpace(r.URL.Query().Get("ticket"))
	out := struct {
		SchemaVersion int        `json:"schema_version"`
		GeneratedAt   time.Time  `json:"generated_at"`
		Sets          []queueSet `json:"sets"`
	}{1, now.UTC().Truncate(time.Second), make([]queueSet, 0, len(open))}
	for _, set := range open {
		if byTicket && !slices.ContainsFunc(set.Tickets, func(t string) bool { return strings.EqualFold(t, ticket) }) {
			continue
		}
		q, err := coming.state(store, set, heads)
		if err != nil {
			// Not "none": a scheduler would run the review again.
			s.resultsError(w, "sets", err)
			return
		}
		out.Sets = append(out.Sets, q)
	}
	writeResults(w, out)
}

// handleSetReview serves one set's stored review. A set that is no longer open keeps its review.
func (s *Server) handleSetReview(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !sets.IDRe.MatchString(id) {
		jsonError(w, http.StatusBadRequest, "want /api/sets/ID")
		return
	}
	open, heads, err := s.currentSets(s.now())
	if err != nil {
		s.resultsError(w, "set "+id, err)
		return
	}
	for _, set := range open {
		if set.ID == id {
			s.serveReview(w, r, open, set, heads, nil)
			return
		}
	}
	s.serveReview(w, r, open, sets.Set{ID: id}, heads, nil)
}

// handlePRReview serves the review of the open set a PR is in, cut down to that PR. A PR in no open set (merged, closed or
// a draft again) gets the newest review that covered it.
func (s *Server) handlePRReview(w http.ResponseWriter, r *http.Request) {
	owner, repo, num := r.PathValue("owner"), r.PathValue("repo"), r.PathValue("number")
	if !chunkNameRe.MatchString(owner) || !chunkNameRe.MatchString(repo) || !chunkNumberRe.MatchString(num) {
		jsonError(w, http.StatusBadRequest, "want /api/prs/OWNER/REPO/NUMBER/review")
		return
	}
	number, _ := strconv.Atoi(num)
	pr := sets.Member{Repo: owner + "/" + repo, Number: number}
	open, heads, err := s.currentSets(s.now())
	if err != nil {
		s.resultsError(w, pr.Key(), err)
		return
	}
	if set, ok := setHolding(open, pr.Key()); ok {
		s.serveReview(w, r, open, set, heads, &pr)
		return
	}
	store, err := results.Open(s.chunkResults)
	if err != nil {
		s.resultsError(w, pr.Key(), err)
		return
	}
	defer store.Close()
	id, err := store.Find(pr.Key())
	if err != nil {
		s.resultsError(w, pr.Key(), err)
		return
	}
	if id == "" {
		noReview(w, "this PR is in no open set, and no stored review covers it", results.None, notOpen())
		return
	}
	s.serveReview(w, r, open, sets.Set{ID: id}, heads, &pr)
}

// serveReview writes set's stored review, for one PR when pr is set. A set with no Revision is not open; open is all that are.
func (s *Server) serveReview(w http.ResponseWriter, r *http.Request, open []sets.Set, set sets.Set, heads map[string]string, pr *sets.Member) {
	format := r.URL.Query().Get("format")
	if format != "" && format != "json" && format != "md" {
		jsonError(w, http.StatusBadRequest, "format is json or md")
		return
	}
	store, err := results.Open(s.chunkResults)
	if err != nil {
		s.resultsError(w, "set "+set.ID, err)
		return
	}
	defer store.Close()
	coming, err := s.upcoming(store, open, s.now())
	if err != nil {
		s.resultsError(w, "set "+set.ID, err)
		return
	}
	q, err := coming.state(store, set, heads)
	if err != nil {
		s.resultsError(w, "set "+set.ID, err)
		return
	}
	doc, err := store.Load(set.ID, results.Current{Revision: set.Revision, Targets: set.Targets, Heads: heads})
	why := "no stored review for this set"
	if err == nil && pr != nil {
		var ok bool
		if doc, ok = doc.ForPR(pr.Repo, pr.Number); !ok {
			err, why = results.ErrNoReview, "the stored review of set "+set.ID+" doesn't cover this PR"
		}
	}
	if errors.Is(err, results.ErrNoReview) {
		noReview(w, why, q.Review.Status, q.Next)
		return
	}
	if err != nil {
		s.resultsError(w, "set "+set.ID, err)
		return
	}
	doc.Next = q.Next
	if format == "md" {
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		io.WriteString(w, doc.Markdown())
		return
	}
	writeResults(w, doc)
}

// currentSets is the sets of the open PRs as last synced, and the last head seen of every PR, open or not.
func (s *Server) currentSets(now time.Time) ([]sets.Set, map[string]string, error) {
	prs, err := s.store.ListPRs()
	if err != nil {
		return nil, nil, err
	}
	refs, err := s.store.ListPRRefs()
	if err != nil {
		return nil, nil, err
	}
	posted, err := s.postedPRs()
	if err != nil {
		return nil, nil, err
	}
	// A PR with no stack base has only ever targeted the default branch, which is how the default is known.
	type branches struct{ head, base string }
	refOf, defaults := map[string]branches{}, map[string]bool{}
	for _, r := range refs {
		refOf[sets.Key(r.Repo, r.Number)] = branches{r.Head, r.Base}
		if r.StackBase == "" && r.Base != "" {
			defaults[strings.ToLower(r.Repo)+"\x00"+r.Base] = true
		}
	}
	in := sets.Input{Posted: posted, Now: now}
	heads := map[string]string{}
	for _, r := range refs {
		heads[sets.Key(r.Repo, r.Number)] = r.HeadSHA
	}
	var tickets []string
	for _, p := range prs {
		k := sets.Key(p.Repo, p.Number)
		ref := refOf[k]
		sp := sets.PR{Repo: p.Repo, Number: p.Number, Title: p.Title, Author: p.Author, URL: p.URL, Draft: p.Draft,
			HeadRef: ref.head, BaseRef: ref.base, DefaultBase: defaults[strings.ToLower(p.Repo)+"\x00"+ref.base],
			HeadSHA: deref(p.HeadSHA), Ticket: deref(p.TicketKey), Tier: s.risk.tier(p.Repo, p.Number),
			PushedAt: parseTime(deref(p.LastCommitAt))}
		if seen := parseTime(p.HeadSeenAt); seen.After(sp.PushedAt) || sp.PushedAt.After(now) {
			sp.PushedAt = seen
		}
		if sp.Ticket != "" {
			tickets = append(tickets, sp.Ticket)
		}
		heads[k] = sp.HeadSHA
		in.PRs = append(in.PRs, sp)
	}
	issues, err := s.store.GetJiraIssues(tickets)
	if err != nil {
		return nil, nil, err
	}
	in.TicketTitles = map[string]string{}
	for k, issue := range issues {
		in.TicketTitles[k] = issue.Summary
	}
	return sets.Build(in), heads, nil
}

// postedPRs is every PR posted in the review channel as last read, plus the hand-kept list. Unlike the nag's gate it
// doesn't ask for a recent read: an old read only misses the newest posts. An unreadable list is an error, since
// dropping its PRs would change revisions and have sets reviewed again.
func (s *Server) postedPRs() (map[string]time.Time, error) {
	posted, err := reviewsposted.Posted(s.store)
	if err != nil {
		return nil, err
	}
	if s.posted == nil || s.posted.path == "" {
		return posted, nil
	}
	file, err := s.posted.file()
	if err != nil {
		return nil, err
	}
	for k, at := range file {
		if old, ok := posted[k]; !at.Before(s.posted.since) && (!ok || at.Before(old)) {
			posted[k] = at
		}
	}
	return posted, nil
}

func (s *Server) resultsError(w http.ResponseWriter, what string, err error) {
	log.Printf("results: %s: %v", what, err)
	jsonError(w, http.StatusInternalServerError, "stored results are unreadable")
}

// noReview is the 404 of a set without a finished review; status and next are the queue's, so a reader knows whether to wait.
func noReview(w http.ResponseWriter, msg, status string, next results.Next) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNotFound)
	json.NewEncoder(w).Encode(map[string]any{"error": msg, "status": status, "next": next})
}

func writeResults(w http.ResponseWriter, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		log.Printf("results: %v", err)
		jsonError(w, http.StatusInternalServerError, "could not write the response")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	fmt.Fprintf(w, "%s\n", raw)
}
