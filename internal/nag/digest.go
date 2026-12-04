package nag

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// Links builds the signed "not me" and mute links in a digest. Without a secret the links are left out.
type Links struct {
	BaseURL string
	Secret  string
	Now     time.Time // when the DM is rendered; its links expire LinkLife later
}

// LinkLife is how long a DM's "not me" and mute links work.
const LinkLife = 14 * 24 * time.Hour

func (l Links) until() string { return l.Now.Add(LinkLife).UTC().Format("2006-01-02") }

// Sign authenticates a link's parameters so only the recipient's own DM can opt them out.
func (l Links) Sign(parts ...string) string {
	mac := hmac.New(sha256.New, []byte("nag-links:"+l.Secret))
	mac.Write([]byte(strings.Join(parts, "\x00")))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))[:22]
}

func (l Links) Valid(sig string, parts ...string) bool {
	return l.Secret != "" && hmac.Equal([]byte(sig), []byte(l.Sign(parts...)))
}

func (l Links) notMe(login, pr string) string {
	u := l.until()
	q := url.Values{"login": {login}, "pr": {pr}, "until": {u}, "sig": {l.Sign("notme", login, pr, u)}}
	return l.BaseURL + "/nag/notme?" + q.Encode()
}

func slackEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// Render is one person's DM under the prompt cadence: reviews for them, then their own PRs open too long, under the old nag's
// words (the entries' Ask).
func (l Links) Render(login string, es []Entry, more int) string {
	authorTitle := OpenTooLongAsk(7)
	for _, e := range es {
		if e.Court == "author" && e.Ask != "" {
			authorTitle = e.Ask
			break
		}
	}
	sections := []struct{ court, title string }{
		{"reviewer", "Reviews for you"},
		{"author", authorTitle},
		{"moved", ""},
	}
	var b strings.Builder
	for _, sec := range sections {
		var lines []string
		done := map[string]bool{}
		for i, e := range es {
			if e.Court != sec.court {
				continue
			}
			says := e.Reason
			if e.Says != "" {
				says = e.Says
			}
			if e.Court == "moved" {
				lines = append(lines, "• "+slackEscape(says))
				continue
			}
			if e.Group != "" && e.Court == "reviewer" {
				// A group is one line: its ticket, then its PRs, told about as one.
				if done[e.Group] {
					continue
				}
				done[e.Group] = true
				var prs []string
				for _, o := range es[i:] {
					if o.Group == e.Group && o.Court == e.Court {
						prs = append(prs, fmt.Sprintf("<%s|%s#%d>", o.URL, shortName(o.Repo), o.Number))
					}
				}
				line := fmt.Sprintf("• %s%s: %s: %s", slackEscape(e.GroupLabel), sizeTag(e), strings.Join(prs, ", "), slackEscape(says))
				if l.Secret != "" {
					line += fmt.Sprintf(" · <%s|not me>", l.notMe(login, e.PRKey()))
				}
				lines = append(lines, line)
				continue
			}
			line := fmt.Sprintf("• <%s|%s#%d>%s %s: %s", e.URL, shortName(e.Repo), e.Number, sizeTag(e), slackEscape(e.Title), slackEscape(says))
			if e.Court == "author" {
				line = fmt.Sprintf("• <%s|%s#%d> %s (%s)", e.URL, shortName(e.Repo), e.Number, slackEscape(e.Title), slackEscape(says))
			}
			if e.Court == "reviewer" && l.Secret != "" {
				line += fmt.Sprintf(" · <%s|not me>", l.notMe(login, e.PRKey()))
			}
			lines = append(lines, line)
		}
		if len(lines) == 0 {
			continue
		}
		if sec.title != "" {
			fmt.Fprintf(&b, "*%s*\n", sec.title)
		}
		fmt.Fprintf(&b, "%s\n", strings.Join(lines, "\n"))
	}
	if more > 0 {
		fmt.Fprintf(&b, "and %d more on <%s|the dashboard>\n", more, l.BaseURL)
	}
	fmt.Fprintf(&b, "Manage your reviews: <%s>", l.MeURL(login))
	return strings.TrimSpace(b.String())
}

// sizeTag is a review line's size bucket, " (M)", or "" for an author line or an entry with no size.
func sizeTag(e Entry) string {
	if e.Court != "reviewer" || e.Size == "" {
		return ""
	}
	return " (" + e.Size + ")"
}

func shortName(repo string) string {
	if i := strings.IndexByte(repo, '/'); i >= 0 {
		return repo[i+1:]
	}
	return repo
}
