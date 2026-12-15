package sets

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)

func at(h int) time.Time { return time.Date(2026, 1, 9, h, 0, 0, 0, time.UTC) }

func pr(repo string, n int, ticket string) PR {
	return PR{Repo: "acme/" + repo, Number: n, Title: strings.TrimSpace(ticket + " change"), Author: "alice", Ticket: ticket,
		HeadRef: fmt.Sprintf("%s-%d", repo, n), BaseRef: "main", DefaultBase: true, HeadSHA: fmt.Sprintf("sha-%s-%d", repo, n), PushedAt: at(1)}
}

func on(p PR, base string) PR { p.BaseRef, p.DefaultBase = base, false; return p }
func draft(p PR) PR           { p.Draft = true; return p }

func posted(keys ...string) map[string]time.Time {
	out := map[string]time.Time{}
	for _, k := range keys {
		out["acme/"+k] = at(2)
	}
	return out
}

// shape is a set as "id: targets | context".
func shape(ss []Set) map[string]string {
	names := func(ms []Member) string {
		var out []string
		for _, m := range ms {
			out = append(out, strings.TrimPrefix(m.Key(), "acme/"))
		}
		return strings.Join(out, " ")
	}
	out := map[string]string{}
	for _, s := range ss {
		out[s.ID] = names(s.Targets) + " | " + names(s.Context)
	}
	return out
}

func TestBuild(t *testing.T) {
	var unrelated []PR
	var unrelatedKeys []string
	want14 := map[string]string{}
	for n := 1; n <= 14; n++ {
		unrelated = append(unrelated, pr("api", n, ""))
		unrelatedKeys = append(unrelatedKeys, fmt.Sprintf("api#%d", n))
		want14[fmt.Sprintf("api-%d", n)] = fmt.Sprintf("api#%d | ", n)
	}
	fork := pr("api", 9, "")
	fork.HeadRef = "main"
	for _, tc := range []struct {
		name   string
		prs    []PR
		posted map[string]time.Time
		want   map[string]string
	}{
		{"one PR alone", []PR{pr("api", 7, "")}, posted("api#7"), map[string]string{"api-7": "api#7 | "}},
		{"nothing posted", []PR{pr("api", 7, "ABC-1")}, nil, map[string]string{}},
		{"one ticket across three repos", []PR{pr("api", 7, "ABC-1"), pr("web", 3, "ABC-1"), pr("docs", 5, "ABC-1"), pr("api", 8, "ABC-2")},
			posted("api#7", "web#3", "docs#5"), map[string]string{"ABC-1": "api#7 docs#5 web#3 | "}},
		{"a stack", []PR{pr("api", 7, ""), on(pr("api", 8, ""), "api-7"), on(pr("api", 9, ""), "api-8")},
			posted("api#7", "api#8", "api#9"), map[string]string{"api-7": "api#7 api#8 api#9 | "}},
		{"a stack across two tickets takes the lowest by number", []PR{pr("api", 7, "ABC-10"), on(pr("api", 8, "ABC-9"), "api-7"), pr("web", 2, "ABC-10")},
			posted("api#7", "api#8", "web#2"), map[string]string{"ABC-9": "api#7 api#8 web#2 | "}},
		{"the same branch names in another repo are no stack", []PR{pr("api", 7, ""), on(pr("web", 8, ""), "api-7")},
			posted("api#7", "web#8"), map[string]string{"api-7": "api#7 | ", "web-8": "web#8 | "}},
		{"14 unrelated PRs in one message", unrelated, posted(unrelatedKeys...), want14},
		{"an unposted sibling is context", []PR{pr("api", 7, "ABC-1"), pr("web", 3, "ABC-1")}, posted("web#3"),
			map[string]string{"ABC-1": "web#3 | api#7"}},
		{"a draft sibling is left out, and joins nothing", []PR{pr("api", 7, ""), draft(on(pr("api", 8, ""), "api-7")), on(pr("api", 9, ""), "api-8")},
			posted("api#7", "api#8", "api#9"), map[string]string{"api-7": "api#7 | ", "api-9": "api#9 | "}},
		{"a head named like the default branch joins nothing", []PR{fork, pr("api", 10, ""), pr("api", 11, "")},
			posted("api#9", "api#10", "api#11"), map[string]string{"api-9": "api#9 | ", "api-10": "api#10 | ", "api-11": "api#11 | "}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Build(Input{PRs: tc.prs, Posted: tc.posted, Now: now})
			if !reflect.DeepEqual(shape(got), tc.want) {
				t.Errorf("got  %v\nwant %v", shape(got), tc.want)
			}
			// Any order of the same PRs gives the same sets, down to every field.
			for seed := range 20 {
				prs := append([]PR(nil), tc.prs...)
				rand.New(rand.NewSource(int64(seed))).Shuffle(len(prs), func(i, j int) { prs[i], prs[j] = prs[j], prs[i] })
				if again := Build(Input{PRs: prs, Posted: tc.posted, Now: now}); !reflect.DeepEqual(again, got) {
					t.Fatalf("order changed the result:\n%+v\n%+v", got, again)
				}
			}
		})
	}
}

func TestRevision(t *testing.T) {
	a, b, c := pr("api", 7, "ABC-1"), pr("web", 3, "ABC-1"), pr("docs", 5, "ABC-1")
	in := func(prs ...PR) Set {
		t.Helper()
		ss := Build(Input{PRs: prs, Posted: posted("api#7", "web#3"), Now: now})
		if len(ss) != 1 {
			t.Fatalf("%d sets", len(ss))
		}
		return ss[0]
	}
	first := in(a, b, c)
	sum := sha256.Sum256([]byte("acme/api#7@sha-api-7\nacme/web#3@sha-web-3\n"))
	if want := hex.EncodeToString(sum[:])[:12]; first.Revision != want || !RevisionRe.MatchString(want) {
		t.Errorf("revision %s, want %s", first.Revision, want)
	}
	movedTarget, movedContext := b, c
	movedTarget.HeadSHA, movedContext.HeadSHA = "new", "new"
	if in(a, movedTarget, c).Revision == first.Revision {
		t.Error("a new commit on a target kept the revision")
	}
	if in(a, b, movedContext).Revision != first.Revision {
		t.Error("a new commit on a context PR changed the revision")
	}
	merged := in(b, c) // api#7 merged: it is no longer among the open PRs
	if merged.ID != first.ID || merged.Revision == first.Revision || len(merged.Targets) != 1 {
		t.Errorf("after a merge: %+v", merged)
	}
}

func TestTimesAndTitle(t *testing.T) {
	a, b, c := pr("api", 7, "ABC-1"), pr("web", 3, "ABC-1"), pr("docs", 5, "ABC-1")
	a.PushedAt, b.PushedAt, c.PushedAt = at(5), at(3), at(9)
	in := Input{PRs: []PR{a, b, c}, Posted: map[string]time.Time{"acme/api#7": at(4), "acme/web#3": at(2)}, Now: now}
	s := Build(in)[0]
	if !s.PostedAt.Equal(at(2)) || !s.SettledAt.Equal(at(5)) {
		t.Errorf("posted %v settled %v: a context PR's push must not count", s.PostedAt, s.SettledAt)
	}
	if s.Title != "ABC-1 change" {
		t.Errorf("title %q", s.Title)
	}
	in.PRs[0].PushedAt = now.Add(48 * time.Hour)
	in.TicketTitles = map[string]string{"ABC-1": "Faster search"}
	if s = Build(in)[0]; !s.SettledAt.Equal(at(4)) || s.Title != "Faster search" {
		t.Errorf("a commit dated in the future: settled %v, title %q", s.SettledAt, s.Title)
	}
}

func TestIDs(t *testing.T) {
	other := pr("api", 7, "")
	other.Repo = "globex/api"
	in := Input{PRs: []PR{pr("api", 7, ""), other, pr("API", 12, ""), pr("web", 1, "API-12"), pr(".github", 4, "")},
		Posted: map[string]time.Time{"acme/api#7": at(1), "globex/api#7": at(1), "acme/api#12": at(1), "acme/web#1": at(1), "acme/.github#4": at(1)}, Now: now}
	seen := map[string]bool{}
	for _, s := range Build(in) {
		if !IDRe.MatchString(s.ID) || seen[strings.ToLower(s.ID)] {
			t.Errorf("id %q is invalid or used twice", s.ID)
		}
		seen[strings.ToLower(s.ID)] = true
	}
	if len(seen) != 5 || !seen["api-12"] {
		t.Errorf("ids %v", seen)
	}
}
