package chunk

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"strings"
)

// rules.json holds the file rules as data, so they can be read and changed without reading the code.
//
//go:embed rules.json
var rulesJSON []byte

// rule is one row of rules.json. Every field given must hold; each list matches any of its entries.
type rule struct {
	Class         string   `json:"class"`
	Reason        string   `json:"reason"`
	Test          bool     `json:"test"`
	Names         []string `json:"names"`
	Globs         []string `json:"globs"`
	Suffixes      []string `json:"suffixes"`
	Contains      []string `json:"contains"`
	Exts          []string `json:"exts"`
	Dirs          []string `json:"dirs"`
	BaseGenerated bool     `json:"base_generated"`
	NewGenerated  bool     `json:"new_generated"`
	HeaderRemoved bool     `json:"header_removed"`
	Binary        bool     `json:"binary"`
	Any           bool     `json:"any"`
}

// fileFacts is what the rules look at for one changed file.
type fileFacts struct {
	Path          string // the head path, or the base path of a deleted file
	Binary        bool
	BaseGenerated bool // the base version carries the generated-code header and the head still does (or is deleted)
	HeaderRemoved bool // the base version carries the header and the head version doesn't
	NewGenerated  bool // a new file that carries the header
}

// rules is read once from the embedded file. A broken file (the tests catch it) makes every Build an error.
var rules, rulesErr = loadRules(rulesJSON)

func loadRules(b []byte) ([]rule, error) {
	var doc struct {
		Rules []rule `json:"rules"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("parse rules: %w", err)
	}
	if len(doc.Rules) == 0 {
		return nil, fmt.Errorf("parse rules: no rules")
	}
	for i, r := range doc.Rules {
		switch r.Class {
		case ClassReview, ClassFold, ClassExclude:
		default:
			return nil, fmt.Errorf("rule %d: class %q", i, r.Class)
		}
		if r.Reason == "" {
			return nil, fmt.Errorf("rule %d: no reason", i)
		}
		for _, g := range r.Globs {
			if _, err := path.Match(g, ""); err != nil {
				return nil, fmt.Errorf("rule %d: glob %q: %w", i, g, err)
			}
		}
		if !r.matchesSomething() {
			return nil, fmt.Errorf("rule %d: matches nothing", i)
		}
	}
	if !doc.Rules[len(doc.Rules)-1].Any {
		return nil, fmt.Errorf("parse rules: the last rule must match any file")
	}
	return doc.Rules, nil
}

func (r rule) matchesSomething() bool {
	return r.Any || r.Binary || r.BaseGenerated || r.NewGenerated || r.HeaderRemoved || len(r.Names)+len(r.Globs)+len(r.Suffixes)+
		len(r.Contains)+len(r.Exts)+len(r.Dirs) > 0
}

func (r rule) match(f fileFacts) bool {
	if r.Any {
		return true
	}
	segs := strings.Split(f.Path, "/")
	base := segs[len(segs)-1]
	dirs := segs[:len(segs)-1]
	if r.Binary && !f.Binary || r.BaseGenerated && !f.BaseGenerated || r.NewGenerated && !f.NewGenerated ||
		r.HeaderRemoved && !f.HeaderRemoved {
		return false
	}
	// The base-name tests are one criterion: any of names, globs, suffixes and contains.
	if len(r.Names)+len(r.Globs)+len(r.Suffixes)+len(r.Contains) > 0 && !matchBase(r, base) {
		return false
	}
	if len(r.Exts) > 0 && !hasAny(r.Exts, strings.ToLower(path.Ext(base))) {
		return false
	}
	if len(r.Dirs) > 0 && !anyIn(dirs, r.Dirs) {
		return false
	}
	return true
}

func matchBase(r rule, base string) bool {
	if hasAny(r.Names, base) {
		return true
	}
	for _, g := range r.Globs {
		if ok, _ := path.Match(g, base); ok {
			return true
		}
	}
	for _, s := range r.Suffixes {
		if strings.HasSuffix(base, s) {
			return true
		}
	}
	for _, c := range r.Contains {
		if strings.Contains(base, c) {
			return true
		}
	}
	return false
}

func hasAny(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func anyIn(segs, want []string) bool {
	for _, s := range segs {
		if hasAny(want, s) {
			return true
		}
	}
	return false
}

// classify returns the first matching rule's class and reason, and whether the test conditions apply.
func classify(f fileFacts) (class, reason string, test bool) {
	for _, r := range rules {
		if r.match(f) {
			return r.Class, r.Reason, r.Test
		}
	}
	return ClassReview, "code", false
}

// generatedRe is Go's convention for generated code (https://go.dev/s/generatedcode).
var generatedRe = regexp.MustCompile(`^// Code generated .* DO NOT EDIT\.$`)

// isGenerated reports whether the header appears before the file's first line that is neither blank nor a comment,
// which for Go is before the package clause.
func isGenerated(src []byte) bool {
	for _, line := range strings.Split(string(src), "\n") {
		line = strings.TrimRight(line, "\r")
		if generatedRe.MatchString(line) {
			return true
		}
		s := strings.TrimSpace(line)
		if s == "" || strings.HasPrefix(s, "//") || strings.HasPrefix(s, "/*") || strings.HasPrefix(s, "*") ||
			strings.HasPrefix(s, "#") {
			continue
		}
		return false
	}
	return false
}
