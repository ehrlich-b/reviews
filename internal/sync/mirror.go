package sync

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/giteaapi"
)

// What the bridge writes on Gitea, parsed back. Every mirrored comment's Gitea
// author is the bridge's bot, so the real login, GitHub's time and the kind come from the text.
var (
	mirrorTitleRe  = regexp.MustCompile(`^\[#(\d+)\] (.*)$`)
	mirrorAuthorRe = regexp.MustCompile(`^> Mirror of GitHub \[[^\]]*#\d+\]\(([^)\s]+)\) by @([A-Za-z0-9_.\-\[\]]+)`)
	// The bridge's header names GitHub's branches: "(`<base>` ← `<head>`)". The
	// Gitea PR's own head is gh-pr/<N>, so GitHub's head ref is only here.
	mirrorRefsRe = regexp.MustCompile("^> Mirror of GitHub \\[[^\\]]*#\\d+\\]\\([^)\\s]+\\) by @\\S+ \\(`([^`]+)` ← `([^`]+)`\\)")
	headerRe     = regexp.MustCompile("^\\*\\*@([^*\\s]+)\\*\\* (approved|requested changes|reviewed|commented|commented on `[^`]*`) on GitHub · (\\S+)")
)

// The bridge's Gitea login, which is also the prefix of every marker it writes, and the patterns built from it.
// SetBridge sets them from GITEA_MIRROR_BOT before any sync.
var (
	BridgeName   string
	giteaBot     string
	bridgeMarker string
	factsRe      *regexp.Regexp
	activityRe   *regexp.Regexp
	shippedRe    *regexp.Regexp
)

func init() { SetBridge("") }

// SetBridge sets the bridge's Gitea login (GITEA_MIRROR_BOT), which also prefixes its markers.
func SetBridge(name string) {
	BridgeName, giteaBot = name, name
	bridgeMarker = "<!-- " + name + ":source:"
	q := regexp.QuoteMeta(name)
	factsRe = regexp.MustCompile(`<!-- ` + q + `:pr-facts (\{[^\n]*\}) -->\s*$`)
	activityRe = regexp.MustCompile(`<!-- ` + q + `:github-activity:[^:\s]+:(\d+):((?:rc|r|c)\d+) -->`)
	shippedRe = regexp.MustCompile(`<!-- ` + q + `:shipped:(\{[^\n]*\}) -->`)
}

// prFacts is the bridge's marker on a mirrored PR's Gitea body: GitHub's own draft,
// ready and merge facts. Without it they are unknown.
type prFacts struct {
	Number    int     `json:"number"`
	CreatedAt string  `json:"created_at"`
	Draft     bool    `json:"draft"`
	ReadyAt   *string `json:"ready_at"`
	State     string  `json:"state"` // open, merged, closed
	MergedAt  *string `json:"merged_at"`
	ClosedAt  *string `json:"closed_at"`
}

// mirrorFacts is the body's last-line facts marker, or nil.
func mirrorFacts(body string) *prFacts {
	m := factsRe.FindStringSubmatch(body)
	if m == nil {
		return nil
	}
	var f prFacts
	if json.Unmarshal([]byte(m[1]), &f) != nil || f.State == "" {
		return nil
	}
	return &f
}

// normalLogin drops the REST "[bot]" suffix after the bot check, so a login reads as GraphQL has it.
func normalLogin(login string) string { return strings.TrimSuffix(login, "[bot]") }

// loginKind is human, bot or mirror for a login parsed from text.
func loginKind(login string) string {
	if isMirrorLogin(login) {
		return "mirror"
	}
	if isBot(login) || isBot(normalLogin(login)) {
		return "bot"
	}
	return "human"
}

// giteaLogin maps a Gitea user to their GitHub login (BRIDGE_LOGIN_MAP); unmapped logins stay as they are.
func giteaLogin(login string) string {
	if gh, ok := identity.Gitea[login]; ok {
		return gh
	}
	return login
}

// parseComment turns one Gitea comment into activity: mirrored GitHub reviews, inline comments and comments
// (from the bridge's text and marker), shipping receipts, and native Gitea comments.
func parseComment(repo string, c giteaapi.Comment) (db.GiteaActivity, bool) {
	a := db.GiteaActivity{Repo: repo, Idx: c.Issue()}
	if c.User == nil || c.User.Login == "" || a.Idx == 0 {
		return a, false
	}
	if c.User.Login != giteaBot {
		// A person on Gitea. "Gitea sync:" lines the bridge echoes are GitHub's, already skipped there.
		a.Key, a.Login, a.Kind, a.At, a.Body = fmt.Sprintf("gc%d", c.ID), giteaLogin(c.User.Login), "comment", c.CreatedAt, true
		return a, true
	}
	if m := shippedRe.FindStringSubmatch(c.Body); m != nil {
		var r struct {
			Number int `json:"number"`
		}
		if json.Unmarshal([]byte(m[1]), &r) != nil || r.Number < 1 {
			return a, false
		}
		a.Key, a.Kind, a.State, a.At = "ship", "ship", strconv.Itoa(r.Number), c.CreatedAt
		return a, true
	}
	mk := activityRe.FindStringSubmatch(c.Body)
	lines := strings.Split(strings.TrimSpace(c.Body), "\n")
	h := headerRe.FindStringSubmatch(lines[0])
	if mk == nil || h == nil {
		return a, false
	}
	a.Key, a.Login, a.At = mk[2], h[1], h[3]
	if _, err := time.Parse(time.RFC3339, a.At); err != nil {
		a.At = c.CreatedAt // GitHub's time is unreadable: the mirror's
	}
	switch {
	case strings.HasPrefix(a.Key, "rc"):
		a.Kind = "inline"
	case strings.HasPrefix(a.Key, "r"):
		a.Kind = "review"
		a.State = map[string]string{"approved": "APPROVED", "requested changes": "CHANGES_REQUESTED", "reviewed": "COMMENTED"}[h[2]]
	default:
		a.Kind = "comment"
	}
	// Text of its own: anything between the header and the closing "View on GitHub" link and marker.
	for _, l := range lines[1:] {
		l = strings.TrimSpace(l)
		if l != "" && !strings.HasPrefix(l, "[View on GitHub](") && !strings.HasPrefix(l, "<!-- "+BridgeName+":") && l != "_(empty)_" {
			a.Body = true
		}
	}
	return a, true
}

// giteaReviewActivity is a native Gitea review (a person reviewing on Gitea, forwarded to GitHub as the App's).
func giteaReviewActivity(repo string, idx int, r giteaapi.Review) (db.GiteaActivity, bool) {
	state := map[string]string{"APPROVED": "APPROVED", "REQUEST_CHANGES": "CHANGES_REQUESTED", "COMMENT": "COMMENTED"}[r.State]
	if r.User == nil || r.User.Login == "" || r.User.Login == giteaBot || state == "" || r.SubmittedAt == "" || r.Dismissed {
		return db.GiteaActivity{}, false
	}
	return db.GiteaActivity{Repo: repo, Idx: idx, Key: fmt.Sprintf("g%d", r.ID), Login: giteaLogin(r.User.Login),
		Kind: "review", State: state, At: r.SubmittedAt, Body: strings.TrimSpace(r.Body) != "" || r.CommentsCount > 0}, true
}

// inlineWindow: inline comments by the same person this long before a review belong to it (GitHub stamps a review
// comment when it's written, the review when it's submitted). reviewGap splits inline-only activity into reviews.
const (
	inlineWindow = 6 * time.Hour
	reviewGap    = 30 * time.Minute
)

// mirrorReviews are the PR's reviews as GitHub counts them. A review with a body (or an approval or change request)
// comes through as one item; a review that was only inline comments comes through as its comments, so they're
// grouped back into one COMMENTED review per person and sitting. An approval carried a comment if it had a body or
// inline comments of its own.
func mirrorReviews(acts []db.GiteaActivity) []db.StatsReview {
	var out []db.StatsReview
	var reviews, inline []db.GiteaActivity
	for _, a := range acts {
		switch a.Kind {
		case "review":
			reviews = append(reviews, a)
		case "inline":
			inline = append(inline, a)
		}
	}
	claimed := map[string]bool{}
	for _, r := range reviews {
		at := parseTime(r.At)
		commented := r.Body
		for _, c := range inline {
			ct := parseTime(c.At)
			if c.Login == r.Login && !ct.After(at.Add(time.Minute)) && at.Sub(ct) <= inlineWindow && !claimed[c.Key] {
				claimed[c.Key], commented = true, true
			}
		}
		out = append(out, db.StatsReview{Key: r.Key, Reviewer: normalLogin(r.Login), ReviewerKind: loginKind(r.Login),
			State: r.State, SubmittedAt: r.At, Commented: commented})
	}
	last := map[string]int{} // login -> index in out of their open inline-only review
	lastAt := map[string]time.Time{}
	for _, c := range inline {
		if claimed[c.Key] {
			continue
		}
		ct := parseTime(c.At)
		if i, ok := last[c.Login]; ok && ct.Sub(lastAt[c.Login]) <= reviewGap {
			out[i].SubmittedAt, lastAt[c.Login] = c.At, ct
			continue
		}
		last[c.Login], lastAt[c.Login] = len(out), ct
		out = append(out, db.StatsReview{Key: c.Key, Reviewer: normalLogin(c.Login), ReviewerKind: loginKind(c.Login),
			State: "COMMENTED", SubmittedAt: c.At, Commented: true})
	}
	return out
}

// mirrorPR is what a Gitea PR says about its GitHub PR.
type mirrorPR struct {
	Number     int // GitHub's; 0: not on GitHub (a native PR not shipped yet)
	Native     bool
	Title, URL string
	Author     string
	AuthorKind string
	CreatedAt  string
	Facts      *prFacts
	// HeadRef and BaseRef are the PR's branches (stacks). Mirrored: GitHub's head from the body's header
	// line, the base from the Gitea PR (GitHub's base when the bridge created it), else the header's. Native: its own.
	HeadRef, BaseRef string
	// GiteaBase is the Gitea PR's own base: for a mirrored PR, GitHub's base when the bridge created it.
	GiteaBase string
}

// readMirrorPR identifies a Gitea PR: a mirrored one by its "[#N] " title and "by @login" first line, a native
// one by its author and the bridge's shipping receipt among its activity.
func readMirrorPR(ghOrg, name string, p giteaapi.Pull, acts []db.GiteaActivity) mirrorPR {
	m := mirrorPR{CreatedAt: p.CreatedAt}
	if p.Base != nil {
		m.BaseRef, m.GiteaBase = p.Base.Ref, p.Base.Ref
	}
	if p.User != nil && p.User.Login == giteaBot {
		if r := mirrorRefsRe.FindStringSubmatch(strings.SplitN(p.Body, "\n", 2)[0]); r != nil {
			// The header is GitHub's base now (the bridge rewrites the body each run); the Gitea PR's base is
			// GitHub's base when the bridge created it. The header wins: a PR stacked after it was mirrored has main
			// as its Gitea base. refsOf still reads the Gitea base for a stack base the header lost to a retarget.
			m.HeadRef, m.BaseRef = r[2], r[1]
		}
		t := mirrorTitleRe.FindStringSubmatch(p.Title)
		a := mirrorAuthorRe.FindStringSubmatch(strings.SplitN(p.Body, "\n", 2)[0])
		if t == nil {
			return m
		}
		m.Number, _ = strconv.Atoi(t[1])
		m.Title = t[2]
		m.URL = fmt.Sprintf("https://github.com/%s/%s/pull/%d", ghOrg, name, m.Number)
		if a != nil {
			m.URL, m.Author = a[1], a[2]
			m.AuthorKind = "human"
			if loginKind(m.Author) != "human" {
				m.AuthorKind = "bot"
			}
			m.Author = normalLogin(m.Author)
		} else {
			m.AuthorKind = "unknown-author"
		}
		if m.Facts = mirrorFacts(p.Body); m.Facts != nil && m.Facts.CreatedAt != "" {
			m.CreatedAt = m.Facts.CreatedAt
		}
		return m
	}
	m.Native, m.Title, m.HeadRef = true, p.Title, p.Head.Ref
	if p.User != nil {
		m.Author, m.AuthorKind = giteaLogin(p.User.Login), "bridge"
	}
	for _, a := range acts {
		if a.Kind == "ship" {
			m.Number, _ = strconv.Atoi(a.State)
		}
	}
	m.URL = fmt.Sprintf("https://github.com/%s/%s/pull/%d", ghOrg, name, m.Number)
	return m
}
