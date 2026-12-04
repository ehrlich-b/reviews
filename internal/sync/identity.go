package sync

import (
	"encoding/json"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/ehrlich-b/reviews/internal/github"
	"github.com/ehrlich-b/reviews/internal/nag"
)

// Identity says who is a bot and who really wrote a bridge-shipped PR.
type Identity struct {
	Bots   map[string]bool   // logins that are bots even when GraphQL calls them a User
	Mirror string            // GitHub login of the Gitea bridge's app
	Gitea  map[string]string // Gitea login -> GitHub login
}

// DefaultIdentity is the generic bot denylist. Site logins (the bridge app, site bots, Gitea users) come from
// SetIdentity and SetBridgeApp: BOT_LOGINS, BRIDGE_LOGIN_MAP and BRIDGE_APP_LOGIN.
func DefaultIdentity() Identity {
	return Identity{
		Bots: map[string]bool{
			"coderabbitai": true, "copilot-pull-request-reviewer": true, "github-actions": true, "dependabot": true,
		},
		Gitea: map[string]string{},
	}
}

// SetBridgeApp sets the bridge app's GitHub login (BRIDGE_APP_LOGIN). It is also a bot: its own posts are nobody's
// review, only the Gitea reviews it forwards. Empty leaves no bridge app, so no comment is read as forwarded.
func SetBridgeApp(login string) {
	if login = strings.TrimSpace(login); login != "" {
		identity.Mirror = login
		identity.Bots[login] = true
	}
}

// identity is set once at startup by SetIdentity, before any sync runs.
var identity = DefaultIdentity()

// SetIdentity adds site bot logins ("a,b") and Gitea mappings ("gitea=github,...") to the defaults.
func SetIdentity(extraBots, giteaMap string) {
	for _, b := range strings.Split(extraBots, ",") {
		if b = strings.TrimSpace(b); b != "" {
			identity.Bots[b] = true
		}
	}
	for _, pair := range strings.Split(giteaMap, ",") {
		if k, v, ok := strings.Cut(strings.TrimSpace(pair), "="); ok && k != "" && v != "" {
			identity.Gitea[k] = v
		}
	}
}

func isBot(login string) bool {
	return strings.HasSuffix(login, "[bot]") || identity.Bots[login]
}

// actorBot uses GraphQL's own answer first: bot logins come back without "[bot]".
func actorBot(a *github.Actor) bool {
	return a != nil && (a.Typename == "Bot" || isBot(a.Login))
}

// reviewBot is a bot whose reviews and comments are not review activity. The bridge app is the exception: what
// it posts are Gitea reviews forwarded from people. It is never a reviewer to tell (it has no Slack mapping).
func reviewBot(a *github.Actor) bool {
	return actorBot(a) && !isMirror(a)
}

// isMirrorLogin is the bridge app's login, with or without REST's "[bot]"; never true when no app is set.
func isMirrorLogin(l string) bool {
	return identity.Mirror != "" && (l == identity.Mirror || l == identity.Mirror+"[bot]")
}

func isMirror(a *github.Actor) bool {
	return a != nil && (isMirrorLogin(a.Login))
}

// reviewerActivity is true when a review or comment by a counts as someone other than the author acting on pr.
// On a PR the bridge opened, the bridge's own posts may be the author's forwarded comments, so they don't.
func reviewerActivity(a *github.Actor, author string, pr *github.PullRequestNode) bool {
	return a != nil && a.Login != "" && a.Login != author && !reviewBot(a) && !(isMirror(a) && isMirror(pr.Author))
}

// bridgeSource is the login in the body's one bridge marker. None, two (a quoted marker in a copied
// description), or JSON that doesn't decode all give "": the author is then unknown, never guessed.
func bridgeSource(body string) string {
	i := strings.Index(body, bridgeMarker)
	if i < 0 || strings.Count(body, bridgeMarker) != 1 {
		return ""
	}
	var src struct {
		Login string `json:"login"`
	}
	dec := json.NewDecoder(strings.NewReader(body[i+len(bridgeMarker):]))
	if err := dec.Decode(&src); err != nil {
		return ""
	}
	rest := body[i+len(bridgeMarker)+int(dec.InputOffset()):]
	if !strings.HasPrefix(strings.TrimLeft(rest, " "), "-->") {
		return ""
	}
	return src.Login
}

// resolveAuthor returns the real GitHub author. A PR opened by the bridge app is its Gitea author's, mapped to
// GitHub; without a marker or a mapping the author is unknown and nobody is nagged as the author.
func resolveAuthor(a *github.Actor, body string) (login, kind string) {
	if a == nil || a.Login == "" {
		return "", "unknown-author"
	}
	if isMirrorLogin(a.Login) {
		src := bridgeSource(body)
		if src == "" {
			return "", "unknown-author"
		}
		gh, ok := identity.Gitea[src]
		if !ok {
			log.Printf("bridge author %q has no GitHub login mapping", src)
			return "", "unknown-author"
		}
		return gh, "bridge"
	}
	if actorBot(a) {
		return a.Login, "bot"
	}
	return a.Login, "human"
}

func parseTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

// buildFacts keeps what the court and router need, with bots and the author already filtered out.
func buildFacts(pr github.PullRequestNode, author, kind string) nag.Facts {
	f := nag.Facts{Author: author, AuthorKind: kind, CreatedAt: parseTime(pr.CreatedAt), HeadSHA: pr.HeadRefOid}
	if len(pr.Commits.Nodes) > 0 {
		f.LastCommitAt = parseTime(pr.Commits.Nodes[0].Commit.CommittedDate)
	}
	human := func(a *github.Actor) bool { return reviewerActivity(a, author, &pr) }
	for _, r := range pr.Reviews.Nodes {
		if human(r.Author) && r.SubmittedAt != "" && r.State != "PENDING" {
			state := r.State
			if isMirror(r.Author) {
				state = "COMMENTED" // whose decision it was is lost behind the app's login
			}
			f.Reviews = append(f.Reviews, nag.Review{Login: r.Author.Login, State: state, At: parseTime(r.SubmittedAt)})
		}
	}
	sort.SliceStable(f.Reviews, func(i, j int) bool { return f.Reviews[i].At.Before(f.Reviews[j].At) })
	for _, c := range pr.Comments.Nodes {
		if human(c.Author) {
			f.Comments = append(f.Comments, nag.Activity{Login: c.Author.Login, At: parseTime(c.CreatedAt)})
		}
	}
	for _, n := range pr.ReviewRequests.Nodes {
		switch r := n.RequestedReviewer; {
		case r == nil:
		case r.Typename == "Team" && r.Slug != "":
			f.RequestedTeams = append(f.RequestedTeams, r.Slug)
		case r.Login != "" && r.Typename != "Bot" && !isBot(r.Login) && r.Login != author:
			f.Requested = append(f.Requested, r.Login)
		}
	}
	for _, ev := range pr.TimelineItems.Nodes {
		at := parseTime(ev.CreatedAt)
		switch ev.Typename {
		case "ReadyForReviewEvent":
			if at.After(f.ReadyAt) {
				f.ReadyAt = at
			}
		case "ReviewRequestedEvent":
			if r := ev.RequestedReviewer; r != nil && r.Login != "" && r.Typename != "Bot" && !isBot(r.Login) {
				f.RequestEvents = append(f.RequestEvents, nag.Activity{Login: r.Login, At: at})
			}
		case "ReviewDismissedEvent":
			if ev.Review != nil && human(ev.Review.Author) && ev.PreviousReviewState == "APPROVED" {
				f.Dismissed = append(f.Dismissed, nag.Activity{Login: ev.Review.Author.Login, At: at})
			}
		}
	}
	for _, n := range pr.Files.Nodes {
		f.Files = append(f.Files, n.Path)
	}
	for _, l := range pr.Labels.Nodes {
		if t, ok := strings.CutPrefix(l.Name, "risk-tier-"); ok {
			f.Tier = t
		}
	}
	// The windows are the newest items. Older reviews can hold a change request, and older events a request or
	// dismissal, so either being cut makes the court unknown. Cut comments only matter when no human comment
	// made it into the window: the newest one may be behind the bots.
	switch {
	case pr.Reviews.TotalCount > len(pr.Reviews.Nodes):
		f.Incomplete = "reviews"
	case pr.TimelineItems.PageInfo.HasPreviousPage:
		f.Incomplete = "timeline"
	case pr.Comments.TotalCount > len(pr.Comments.Nodes) && len(f.Comments) == 0:
		f.Incomplete = "comments"
	}
	return f
}

// Fresh is a PR as GitHub has it right now, for the pre-send re-read.
type Fresh struct {
	Open  bool
	Title string
	Draft bool
	Facts nag.Facts
}

// FactsOf builds a PR's court facts the same way the sync does.
func FactsOf(pr github.PullRequestNode) nag.Facts {
	login, kind := resolveAuthor(pr.Author, pr.Body)
	return buildFacts(pr, login, kind)
}

// ResolveAuthor is resolveAuthor for a login and GraphQL type from outside the sync (the GitHub baseline tool).
func ResolveAuthor(login, typename, body string) (string, string) {
	if login == "" {
		return resolveAuthor(nil, body)
	}
	return resolveAuthor(&github.Actor{Login: login, Typename: typename}, body)
}

// ReviewerKind is human, bot, or mirror (a Gitea review forwarded under the bridge's one login).
func ReviewerKind(login, typename string) string {
	a := &github.Actor{Login: login, Typename: typename}
	switch {
	case isMirror(a):
		return "mirror"
	case actorBot(a):
		return "bot"
	}
	return "human"
}
