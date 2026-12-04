package nag

import (
	"encoding/json"
	"fmt"
	"math"
	"path"
	"sort"
	"strings"
)

// A review group's size is the lines changed (additions + deletions) across its PRs, generated files left out
// (stats.Generated). It is weighed in units: reviews done, demand, owes and the daily cap all count
// units, so one big ticket isn't worth the same as one typo fix.
const (
	SmallLines  = 200 // up to this many lines: S, 1 unit
	MediumLines = 800 // up to this many: M, 2 units; more: L, 3 units
)

// Units is how much reviewing a group of this many lines is: 1, 2 or 3.
func Units(lines int) int {
	switch {
	case lines <= SmallLines:
		return 1
	case lines <= MediumLines:
		return 2
	}
	return 3
}

// SizeLabel is the bucket's letter: S, M or L.
func SizeLabel(lines int) string {
	return [...]string{"", "S", "M", "L"}[Units(lines)]
}

// Boost is one NAG_BOOSTS entry: a hand-set nudge to a person's path familiarity for PRs whose files match Paths.
// Weight is positive for someone who knows the area, negative to keep them away from it. Paths are globs over
// "<repo>/<path>", repo without the owner ("cloud/billing/**"); ** matches any number of directories.
type Boost struct {
	Login  string   `json:"login"`
	Paths  []string `json:"paths"`
	Weight float64  `json:"weight"`
	Label  string   `json:"label,omitempty"` // how /nag names the area; default: the first glob's fixed part
}

// ParseBoosts reads NAG_BOOSTS. Empty is no boosts; anything malformed is an error, and the caller routes without
// boosts rather than with some of them.
func ParseBoosts(s string) ([]Boost, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	var bs []Boost
	dec := json.NewDecoder(strings.NewReader(s))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&bs); err != nil {
		return nil, fmt.Errorf("NAG_BOOSTS: %w", err)
	}
	for i, b := range bs {
		if b.Login == "" || len(b.Paths) == 0 || b.Weight == 0 || math.IsNaN(b.Weight) || math.IsInf(b.Weight, 0) {
			return nil, fmt.Errorf("NAG_BOOSTS: entry %d needs a login, at least one path and a non-zero weight", i+1)
		}
		for _, g := range b.Paths {
			if _, err := path.Match(strings.ReplaceAll(g, "**", "x"), ""); err != nil || g == "" {
				return nil, fmt.Errorf("NAG_BOOSTS: entry %d: bad glob %q", i+1, g)
			}
		}
		if bs[i].Label == "" {
			bs[i].Label = globStem(b.Paths[0])
		}
	}
	return bs, nil
}

// globStem is a glob's leading fixed directories: "cloud/billing/**" -> "cloud/billing".
func globStem(g string) string {
	var out []string
	for _, seg := range strings.Split(g, "/") {
		if strings.ContainsAny(seg, "*?[") {
			break
		}
		out = append(out, seg)
	}
	if len(out) == 0 {
		return g
	}
	return strings.Join(out, "/")
}

// globMatch matches a "/"-separated name against a glob in which "**" is any number of whole segments.
func globMatch(glob, name string) bool {
	return matchSegs(strings.Split(glob, "/"), strings.Split(name, "/"))
}

func matchSegs(g, n []string) bool {
	for len(g) > 0 {
		if g[0] == "**" {
			for i := 0; i <= len(n); i++ {
				if matchSegs(g[1:], n[i:]) {
					return true
				}
			}
			return false
		}
		if len(n) == 0 {
			return false
		}
		if ok, _ := path.Match(g[0], n[0]); !ok {
			return false
		}
		g, n = g[1:], n[1:]
	}
	return len(n) == 0
}

// SizedFile is one changed, non-generated file of a routed PR and its changed lines.
type SizedFile struct {
	Repo, Path string
	Lines      int
}

// Applied is the boost that applied to one person for one routed PR or group.
type Applied struct {
	Value float64 // weight × matching share of lines
	Share float64 // the share of the group's non-generated lines in the boost's paths
	Label string
}

func (a Applied) String() string {
	if a.Value == 0 {
		return ""
	}
	v, sh := fmt.Sprintf("%+.2f", a.Value), fmt.Sprintf("%.0f%%", a.Share*100)
	if math.Abs(a.Value) < 0.005 {
		v = fmt.Sprintf("%+.3f", a.Value) // a sliver of the group: say so, not "+0.00"
	}
	if a.Share < 0.01 {
		sh = fmt.Sprintf("%.1f%%", a.Share*100)
	}
	return fmt.Sprintf("boost %s %s (%s of lines)", v, a.Label, sh)
}

// BoostsFor is what each boosted person gets for these files: per boost, its weight times the share of the files'
// lines its paths match (by file count when no file has a line count). A person with two boosts gets their sum.
func BoostsFor(bs []Boost, files []SizedFile) map[string]Applied {
	if len(bs) == 0 || len(files) == 0 {
		return nil
	}
	total := 0
	for _, f := range files {
		total += f.Lines
	}
	out := map[string]Applied{}
	for _, b := range bs {
		matched := 0
		n := 0
		for _, f := range files {
			name := shortName(f.Repo) + "/" + f.Path
			for _, g := range b.Paths {
				if globMatch(g, name) {
					matched += f.Lines
					n++
					break
				}
			}
		}
		share := float64(matched) / float64(max(total, 1))
		if total == 0 {
			share = float64(n) / float64(len(files))
		}
		if share == 0 {
			continue
		}
		a := out[b.Login]
		a.Value += b.Weight * share
		a.Share += share
		if a.Label == "" {
			a.Label = b.Label
		} else {
			a.Label += ", " + b.Label
		}
		out[b.Login] = a
	}
	return out
}

// sortedLogins is m's keys, sorted.
func sortedLogins[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
