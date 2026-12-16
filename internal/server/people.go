package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/ehrlich-b/reviews/internal/auth"
	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/stats"
)

// Who people are and who runs the site. An admin ties a GitHub login to an email and a Slack account, and only then can it go
// on a team; being on a team lets that email sign in. Admins are the emails in ADMIN_EMAILS, and need no team.

// isAdmin says whether an email is one of ADMIN_EMAILS.
func (s *Server) isAdmin(email string) bool {
	return email != "" && slices.ContainsFunc(s.adminEmails, func(a string) bool { return strings.EqualFold(a, email) })
}

// maySignIn is asked on every request, so leaving a team counts at once.
func (s *Server) maySignIn(email string) (bool, error) {
	if s.isAdmin(email) {
		return true, nil
	}
	login, err := s.store.LoginOf(email)
	if err != nil || login == "" {
		return false, err
	}
	teams, err := s.store.ListTeamMemberships()
	if err != nil {
		return false, err
	}
	return len(teamsOf(teams, login)) > 0, nil
}

func sameLogin(a, b string) bool { return strings.EqualFold(stats.Canonical(a), stats.Canonical(b)) }

func teamsOf(teams map[string][]string, login string) []string {
	out := []string{}
	for t, ms := range teams {
		if slices.ContainsFunc(ms, func(m string) bool { return sameLogin(m, login) }) {
			out = append(out, t)
		}
	}
	sort.Strings(out)
	return out
}

// adminAuth guards the admin pages and their API: a browser signed in as an admin. An app's access token isn't enough, as the
// person let that app read reviews and ask for them, not run the site.
func (s *Server) adminAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Frame-Options", "DENY")
		if s.auth == nil {
			http.Error(w, "admin needs the Google sign-in, and it is off (GOOGLE_CLIENT_ID, GOOGLE_CLIENT_SECRET, PUBLIC_URL)", http.StatusServiceUnavailable)
			return
		}
		p, err := s.auth.Session(r)
		if errors.Is(err, auth.ErrNobody) {
			if r.Method == http.MethodGet && strings.Contains(r.Header.Get("Accept"), "text/html") {
				http.Redirect(w, r, s.auth.LoginURL(r), http.StatusFound)
				return
			}
			http.Error(w, "sign in first", http.StatusUnauthorized)
			return
		}
		if err != nil {
			log.Printf("admin: %v", err)
			http.Error(w, "the sign-in can't be checked right now", http.StatusServiceUnavailable)
			return
		}
		if !s.isAdmin(p.Email) {
			http.Error(w, p.Email+" is not an admin of this site", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			// A page on a neighboring host gets the cookie sent too, so a change must come from this site's own page.
			if r.Header.Get("Origin") == "" || !s.auth.SameOrigin(r) {
				http.Error(w, "changes are made on this site's own admin page", http.StatusForbidden)
				return
			}
			log.Printf("admin: %q %s %s", p.Email, r.Method, r.URL.RequestURI())
		}
		next(w, withPerson(r, p))
	}
}

type personRow struct {
	Login    string   `json:"login"`
	Email    string   `json:"email"`
	SlackID  string   `json:"slack_user_id"`
	Timezone string   `json:"timezone"`
	Fixed    bool     `json:"slack_fixed"` // SLACK_MAPPINGS sets it, so it can't be changed here
	Teams    []string `json:"teams"`
}

// people is everyone on a team or with an email or a Slack account, by login.
func (s *Server) people() ([]personRow, error) {
	emails, err := s.store.Emails()
	if err != nil {
		return nil, err
	}
	mapped, err := s.store.ListSlackMappings()
	if err != nil {
		return nil, err
	}
	teams, err := s.store.ListTeamMemberships()
	if err != nil {
		return nil, err
	}
	rows := map[string]*personRow{}
	row := func(login string) *personRow {
		login = stats.Canonical(login)
		key := strings.ToLower(login)
		if rows[key] == nil {
			rows[key] = &personRow{Login: login, Teams: teamsOf(teams, login)}
		}
		return rows[key]
	}
	for _, ms := range teams {
		for _, m := range ms {
			row(m)
		}
	}
	for login, email := range emails {
		row(login).Email = email
	}
	for _, m := range mapped {
		if p := row(m.GithubUsername); p.SlackID == "" || strings.EqualFold(p.Login, m.GithubUsername) { // the current login's wins over an old one's
			p.SlackID, p.Timezone = m.SlackUserID, m.Timezone
		}
	}
	for login, m := range s.slackMappings {
		p := row(login)
		p.SlackID, p.Fixed = m.SlackID, true
		if m.TZ != "" {
			p.Timezone = m.TZ
		}
	}
	out := make([]personRow, 0, len(rows))
	for _, p := range rows {
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Login) < strings.ToLower(out[j].Login) })
	return out, nil
}

// handleAdminPeople is what the admin page shows and completes from.
func (s *Server) handleAdminPeople(w http.ResponseWriter, r *http.Request) {
	fail := func(err error) {
		log.Printf("admin people: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
	people, err := s.people()
	if err != nil {
		fail(err)
		return
	}
	known, err := s.store.ListKnownAuthors()
	if err != nil {
		fail(err)
		return
	}
	asked, err := s.store.SignInRequests()
	if err != nil {
		fail(err)
		return
	}
	type waiting struct {
		Email string `json:"email"`
		Asked string `json:"asked_at"`
	}
	wait := []waiting{}
	for _, q := range asked {
		ok, err := s.maySignIn(q.Email)
		if err != nil {
			fail(err)
			return
		}
		if !ok {
			wait = append(wait, waiting{q.Email, q.At.UTC().Format(time.RFC3339)})
		}
	}
	type slackUser struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		Email    string `json:"email"`
		Timezone string `json:"timezone"`
	}
	slackUsers := []slackUser{}
	s.slackCacheMu.RLock()
	for _, u := range s.slackCache {
		name := u.DisplayName
		if name == "" {
			name = u.RealName
		} else if u.RealName != "" && u.RealName != name {
			name += " (" + u.RealName + ")"
		}
		slackUsers = append(slackUsers, slackUser{u.ID, name, u.Email, u.TZ})
	}
	s.slackCacheMu.RUnlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"people": people, "waiting": wait, "logins": append([]string{}, known...), "slack": slackUsers})
}

var (
	loginRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,38}$`)
	slackIDRe = regexp.MustCompile(`^[UW][A-Z0-9]{6,}$`)
	emailRe   = regexp.MustCompile(`^[^@\s<>",;]+@[^@\s<>",;]+$`)
)

// handleAdminSetPerson ties a GitHub login, an email and a Slack account together, and puts the person on a team when one is
// named. All three are required.
func (s *Server) handleAdminSetPerson(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Login    string `json:"login"`
		Email    string `json:"email"`
		SlackID  string `json:"slack_user_id"`
		Timezone string `json:"timezone"`
		Team     string `json:"team"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	in.Login, in.Email, in.SlackID = strings.TrimSpace(in.Login), strings.ToLower(strings.TrimSpace(in.Email)), strings.TrimSpace(in.SlackID)
	in.Timezone, in.Team = strings.TrimSpace(in.Timezone), strings.TrimSpace(in.Team)
	if in.Timezone == "" {
		in.Timezone = "America/New_York"
	}
	if _, err := time.LoadLocation(in.Timezone); err != nil {
		http.Error(w, "that isn't a time zone", http.StatusBadRequest)
		return
	}
	switch {
	case !loginRe.MatchString(in.Login):
		http.Error(w, "a GitHub login is required", http.StatusBadRequest)
		return
	case !slackIDRe.MatchString(in.SlackID):
		http.Error(w, "a Slack account is required: pick one from the list", http.StatusBadRequest)
		return
	case !emailRe.MatchString(in.Email) || !s.auth.InDomain(in.Email):
		http.Error(w, "an email of the sign-in's domain is required", http.StatusBadRequest)
		return
	}
	fail := func(err error) {
		log.Printf("admin person: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
	s.peopleMu.Lock()
	defer s.peopleMu.Unlock()
	people, err := s.people()
	if err != nil {
		fail(err)
		return
	}
	known, err := s.store.ListKnownAuthors()
	if err != nil {
		fail(err)
		return
	}
	// GitHub ignores case in a login and the nag doesn't, so the spelling is the one on their PRs, else the one here already.
	in.Login = stats.Canonical(in.Login)
	onPRs := false
	for _, k := range known {
		if sameLogin(k, in.Login) {
			in.Login, onPRs = stats.Canonical(k), true
		}
	}
	for _, p := range people {
		if sameLogin(p.Login, in.Login) {
			if !onPRs {
				in.Login = p.Login
			}
			if p.Fixed && p.SlackID != in.SlackID {
				http.Error(w, "SLACK_MAPPINGS in the site's settings gives "+p.Login+" another Slack account: change it there", http.StatusConflict)
				return
			}
		} else if p.SlackID == in.SlackID {
			http.Error(w, "that Slack account is "+p.Login+"'s", http.StatusConflict)
			return
		}
	}
	// Not from people: someone renamed after both logins got an email has two, and it shows one.
	emails, err := s.store.Emails()
	if err != nil {
		fail(err)
		return
	}
	for l, e := range emails {
		if strings.EqualFold(e, in.Email) && !sameLogin(l, in.Login) {
			http.Error(w, in.Email+" is "+stats.Canonical(l)+"'s", http.StatusConflict)
			return
		}
	}
	if in.Team != "" {
		teams, err := s.store.ListTeams()
		if err != nil {
			fail(err)
			return
		}
		if !slices.Contains(teams, in.Team) {
			http.Error(w, "there is no team "+in.Team, http.StatusBadRequest)
			return
		}
	}
	stored, err := s.storedAs(in.Login)
	if err != nil {
		fail(err)
		return
	}
	if err := s.store.SetIdentity(db.Identity{Login: in.Login, Email: in.Email, SlackUserID: in.SlackID, Timezone: in.Timezone},
		stored, in.Team, signedInAs(r), time.Now()); err != nil {
		fail(err)
		return
	}
	log.Printf("admin: %q set %s: email %q, Slack %s, team %q", signedInAs(r), in.Login, in.Email, in.SlackID, in.Team)
	w.WriteHeader(http.StatusNoContent)
}

// handleAdminRemovePerson forgets a person who is on no team.
func (s *Server) handleAdminRemovePerson(w http.ResponseWriter, r *http.Request) {
	login := r.URL.Query().Get("login")
	s.peopleMu.Lock()
	defer s.peopleMu.Unlock()
	people, err := s.people()
	if err != nil {
		log.Printf("admin person: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	i := slices.IndexFunc(people, func(p personRow) bool { return sameLogin(p.Login, login) })
	if i < 0 {
		http.Error(w, "nobody has that login here", http.StatusNotFound)
		return
	}
	if len(people[i].Teams) > 0 {
		http.Error(w, people[i].Login+" is on "+strings.Join(people[i].Teams, ", ")+": take them off first", http.StatusConflict)
		return
	}
	stored, err := s.storedAs(people[i].Login)
	if err == nil {
		err = s.store.RemoveIdentity(stored)
	}
	if err != nil {
		log.Printf("admin person: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// storedAs is every way a person's login is written in the database: another case, or a login from before a rename.
func (s *Server) storedAs(login string) ([]string, error) {
	emails, err := s.store.Emails()
	if err != nil {
		return nil, err
	}
	mapped, err := s.store.ListSlackMappings()
	if err != nil {
		return nil, err
	}
	teams, err := s.store.ListTeamMemberships()
	if err != nil {
		return nil, err
	}
	all := slices.Collect(maps.Keys(emails))
	for _, m := range mapped {
		all = append(all, m.GithubUsername)
	}
	for _, ms := range teams {
		all = append(all, ms...)
	}
	all = slices.DeleteFunc(all, func(l string) bool { return !sameLogin(l, login) })
	slices.Sort(all)
	return slices.Compact(all), nil
}

// complete is the person a login is, or why it can't go on a team yet.
func (s *Server) complete(login string) (personRow, error) {
	people, err := s.people()
	if err != nil {
		return personRow{}, err
	}
	for _, p := range people {
		if sameLogin(p.Login, login) && p.Email != "" && p.SlackID != "" {
			return p, nil
		}
	}
	return personRow{}, fmt.Errorf("%w: give %s an email and a Slack account first", errIncomplete, login)
}

var errIncomplete = errors.New("not on a team yet")
