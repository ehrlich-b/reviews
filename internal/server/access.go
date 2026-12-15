package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"log"
	"net/http"
	"strings"

	"github.com/ehrlich-b/reviews/internal/auth"
)

// Who may read the sets, read a review and ask for one. Findings quote private code and unfixed security holes, and a kick
// spends money, so both need a person who signed in. The scheduler has a token of its own that only lists the sets.

type personKey struct{}

// signedInAs is the email of the person a request comes from, "" for the scheduler.
func signedInAs(r *http.Request) string {
	p, _ := r.Context().Value(personKey{}).(auth.Person)
	return p.Email
}

func withPerson(r *http.Request, p auth.Person) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), personKey{}, p))
}

// isQueueToken says whether a request carries the scheduler's token. Both are hashed to equal lengths, so the comparison
// takes the same time.
func (s *Server) isQueueToken(r *http.Request) bool {
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	got, want := sha256.Sum256([]byte(strings.TrimSpace(token))), sha256.Sum256([]byte(s.queueToken))
	return subtle.ConstantTimeCompare(got[:], want[:]) == 1 && strings.EqualFold(scheme, "Bearer") && s.queueToken != ""
}

// queueAccess guards the list of sets: the scheduler's token, or anyone signed in.
func (s *Server) queueAccess(next http.HandlerFunc) http.HandlerFunc {
	people := s.reviewAccess(next)
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case s.isQueueToken(r) && s.chunkResults != "":
			next(w, r)
		case s.auth == nil && s.queueToken != "" && s.chunkResults != "":
			w.Header().Set("WWW-Authenticate", "Bearer")
			jsonError(w, http.StatusUnauthorized, "want Authorization: Bearer <token>")
		default:
			people(w, r)
		}
	}
}

// reviewAccess guards the stored reviews: an app's access token, or a browser's sign-in.
func (s *Server) reviewAccess(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.auth == nil || s.chunkResults == "" {
			jsonError(w, http.StatusNotFound, "review results are not configured")
			return
		}
		if s.isQueueToken(r) {
			jsonError(w, http.StatusForbidden, "this token only lists the sets")
			return
		}
		p, err := s.auth.Bearer(r)
		if errors.Is(err, auth.ErrNobody) && r.Header.Get("Authorization") == "" {
			p, err = s.auth.Session(r)
			if errors.Is(err, auth.ErrNobody) && strings.Contains(r.Header.Get("Accept"), "text/html") {
				w.Header().Set("Cache-Control", "no-store")
				http.Redirect(w, r, s.auth.LoginURL(r), http.StatusFound)
				return
			}
		}
		if err != nil {
			s.notSignedIn(w, r, err)
			return
		}
		log.Printf("results: %q reads %s", p.Email, r.URL.Path)
		next(w, withPerson(r, p))
	}
}

// kickAccess guards the kicks. A browser's sign-in isn't enough: another site's page could make the browser send one.
func (s *Server) kickAccess(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.auth == nil || s.chunkResults == "" {
			jsonError(w, http.StatusNotFound, "kicks are not configured")
			return
		}
		if s.isQueueToken(r) {
			jsonError(w, http.StatusForbidden, "this token only lists the sets; a kick needs a person who signed in")
			return
		}
		p, err := s.auth.Bearer(r)
		if err != nil {
			s.notSignedIn(w, r, err)
			return
		}
		next(w, withPerson(r, p))
	}
}

// notSignedIn is the 401 that tells a client how to sign in. A sign-in that couldn't be checked isn't one: the client
// would throw away tokens that still work.
func (s *Server) notSignedIn(w http.ResponseWriter, r *http.Request, err error) {
	if !errors.Is(err, auth.ErrNobody) {
		log.Printf("sign-in: %v", err)
		jsonError(w, http.StatusServiceUnavailable, "the sign-in can't be checked right now")
		return
	}
	w.Header().Set("WWW-Authenticate", s.auth.Challenge(r))
	jsonError(w, http.StatusUnauthorized, "sign in first: want Authorization: Bearer <access token>")
}
