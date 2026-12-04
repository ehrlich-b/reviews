// Package nag decides who the reviews nag tells about which PR, and makes sure nothing reaches a person
// unless the data is fresh, the mode allows it, and the caps hold.
package nag

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Mode is how far the nag is allowed to go. Each mode includes the ones before it.
type Mode int

const (
	Off      Mode = iota // nothing runs
	Shadow               // plan into nag_plan, send nothing
	Digest               // plan, and DM the admin once a day with who would be told what
	Redirect             // every DM goes to NAG_REDIRECT_SLACK_ID only, labeled with who it would have gone to
	Live                 // DM allowlisted recipients
)

func (m Mode) String() string {
	return [...]string{"off", "shadow", "digest", "redirect", "live"}[m]
}

func ParseMode(s string) (Mode, error) {
	switch strings.TrimSpace(s) {
	case "", "off":
		return Off, nil
	case "shadow":
		return Shadow, nil
	case "digest":
		return Digest, nil
	case "redirect":
		return Redirect, nil
	case "live":
		return Live, nil
	}
	return Off, fmt.Errorf("unknown NAG_MODE %q", s)
}

// Settings are the nag's environment: NAG_MODE, NAG_ENABLED, NAG_DRY_RUN, NAG_LIVE_ALLOWLIST and the admin login.
type Settings struct {
	Mode       Mode
	Disabled   bool // NAG_ENABLED=false: nothing is ever sent
	DryRun     bool // NAG_DRY_RUN=true: nothing is ever sent
	Allowlist  map[string]bool
	AdminLogin string // GitHub login that gets the digest and the escalation list
	// RedirectSlackID (NAG_REDIRECT_SLACK_ID) is the one Slack user every DM goes to in Redirect mode.
	RedirectSlackID string
	Cadence         Cadence // NAG_CADENCE: daily (the default) or prompt
	PublicURL       string  // PUBLIC_URL: DM links are relative without it, so redirect and live need it
	// TeamsOff (NAG_TEAMS_OFF) is the admin teams, lower-cased, that don't count for teammates-first routing
	// (for example a team that hasn't opted in yet).
	TeamsOff map[string]bool
}

// ParseTeamsOff reads NAG_TEAMS_OFF: a comma list of admin team names, matched without case or surrounding space.
// Empty: every team counts.
func ParseTeamsOff(s string) map[string]bool {
	out := map[string]bool{}
	for _, t := range strings.Split(s, ",") {
		if t = strings.ToLower(strings.TrimSpace(t)); t != "" {
			out[t] = true
		}
	}
	return out
}

// TeamChannel is one entry of NAG_TEAM_CHANNELS: an admin team's own review channel (where the team
// posts its own PRs; cross-cutting work still goes to #reviews). A PR first posted there, and not in #reviews, is that team's rotation
// PR. Tag is how a DM names the channel: "#team-platform".
type TeamChannel struct {
	Team, Channel, Tag string
}

// ParseTeamChannels reads NAG_TEAM_CHANNELS: a comma list of team=channelID, each optionally team=channelID:name
// (the channel's name for the DM tag; default team-<team>, spaces as dashes). Example: platform=C10000001. A
// malformed entry is an error and none of the setting is used; a channel or team named twice is an error too.
func ParseTeamChannels(s string) ([]TeamChannel, error) {
	var out []TeamChannel
	seenTeam, seenChan := map[string]bool{}, map[string]bool{}
	for _, part := range strings.Split(s, ",") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		team, ch, ok := strings.Cut(part, "=")
		team, ch = strings.TrimSpace(team), strings.TrimSpace(ch)
		name := ""
		if c, n, ok := strings.Cut(ch, ":"); ok {
			ch, name = strings.TrimSpace(c), strings.TrimPrefix(strings.TrimSpace(n), "#")
		}
		if !ok || team == "" || ch == "" {
			return nil, fmt.Errorf("NAG_TEAM_CHANNELS: want team=channelID[:name], got %q", part)
		}
		if seenTeam[strings.ToLower(team)] || seenChan[ch] {
			return nil, fmt.Errorf("NAG_TEAM_CHANNELS: %q names a team or channel twice", part)
		}
		seenTeam[strings.ToLower(team)], seenChan[ch] = true, true
		if name == "" {
			name = "team-" + strings.ReplaceAll(strings.ToLower(team), " ", "-")
		}
		out = append(out, TeamChannel{Team: team, Channel: ch, Tag: "#" + name})
	}
	return out, nil
}

// Cadence is when people hear about their queue.
type Cadence int

const (
	// Daily is one DM a day per person, in their 30-minute slot between 13:00 and 17:00, about PRs that have
	// waited past the threshold (8 working hours; 4 for High).
	Daily Cadence = iota
	// Prompt is a DM when a PR lands in someone's review queue (during their working hours, at most one per PR
	// and person), plus a short digest at 10:00 local of everything still waiting on them.
	Prompt
)

func (c Cadence) String() string { return [...]string{"daily", "prompt"}[c] }

// ParseCadence reads NAG_CADENCE. Empty is daily.
func ParseCadence(s string) (Cadence, error) {
	switch strings.TrimSpace(s) {
	case "", "daily":
		return Daily, nil
	case "prompt":
		return Prompt, nil
	}
	return Daily, fmt.Errorf("unknown NAG_CADENCE %q; using daily", s)
}

func ParseSettings(mode, enabled, dryRun, allowlist, admin string) (Settings, error) {
	m, err := ParseMode(mode)
	st := Settings{
		Mode:       m,
		Disabled:   offIfSet(enabled, false),
		DryRun:     offIfSet(dryRun, true),
		Allowlist:  map[string]bool{},
		AdminLogin: strings.TrimSpace(admin),
	}
	for _, l := range strings.Split(allowlist, ",") {
		if l = strings.TrimSpace(l); l != "" {
			st.Allowlist[l] = true
		}
	}
	return st, err
}

// offIfSet reads a boolean env var that can stop sends. It stops them when it parses to stopValue, or when it's
// set to something that doesn't parse ("NAG_ENABLED=nope" is not a yes).
func offIfSet(v string, stopValue bool) bool {
	v = strings.TrimSpace(v)
	if v == "" {
		return false
	}
	b, err := strconv.ParseBool(v)
	return err != nil || b == stopValue
}

// Effective is the mode a tick runs in, and why it is lower than asked. The admin off switch stops everything.
// NAG_ENABLED=false, NAG_DRY_RUN, a tripped circuit, a missing Slack client or admin login, and live without
// an allowlist all cap the mode at shadow: planning continues, nothing is sent.
func (st Settings) Effective(adminOff, tripped, canSend bool) (Mode, string) {
	if adminOff {
		return Off, "admin off switch"
	}
	if st.Mode <= Shadow {
		return st.Mode, ""
	}
	switch {
	case st.Disabled:
		return Shadow, "NAG_ENABLED=false"
	case st.DryRun:
		return Shadow, "NAG_DRY_RUN=true"
	case tripped:
		return Shadow, "circuit tripped"
	case !canSend:
		return Shadow, "no Slack client"
	case st.AdminLogin == "":
		return Shadow, "no admin login"
	case st.Mode == Live && len(st.Allowlist) == 0:
		return Shadow, "live refused: NAG_LIVE_ALLOWLIST is empty"
	case st.Mode == Redirect && strings.TrimSpace(st.RedirectSlackID) == "":
		return Shadow, "redirect refused: NAG_REDIRECT_SLACK_ID is empty"
	case st.Mode >= Redirect && strings.TrimSpace(st.PublicURL) == "":
		return Shadow, st.Mode.String() + " refused: PUBLIC_URL is empty, so DM links would be broken"
	}
	return st.Mode, ""
}

// ParseMappings reads SLACK_MAPPINGS: comma-separated login=SLACKID, each optionally followed by :Zone/Name
// (e.g. "alice=U0123:America/Chicago,bob=U0456"). A malformed entry is an error, not skipped.
func ParseMappings(s string) (map[string]Person, error) {
	out := map[string]Person{}
	for _, item := range strings.Split(s, ",") {
		if item = strings.TrimSpace(item); item == "" {
			continue
		}
		login, rest, ok := strings.Cut(item, "=")
		login, rest = strings.TrimSpace(login), strings.TrimSpace(rest)
		id, tz, _ := strings.Cut(rest, ":")
		if !ok || login == "" || !slackIDRe.MatchString(id) {
			return nil, fmt.Errorf("entry %q is not login=SLACKID[:Zone]", item)
		}
		if _, dup := out[login]; dup {
			return nil, fmt.Errorf("%s is mapped twice", login)
		}
		out[login] = Person{SlackID: id, TZ: strings.TrimSpace(tz)}
	}
	return out, nil
}

var slackIDRe = regexp.MustCompile(`^[UW][A-Z0-9]{6,}$`)
