package results

import (
	"errors"
	"io/fs"
	"log"
	"path"
	"slices"
	"strings"

	"github.com/ehrlich-b/reviews/internal/sets"
)

// Current is what the database knows about the set now.
type Current struct {
	Revision string            // "" when the set is no longer open
	Targets  []sets.Member     // the set's targets
	Heads    map[string]string // sets.Key -> the last head seen, for every PR, open or not
}

// choice is the finished review that answers for a set.
type choice struct {
	id, rev string // where it is stored; id can be another than the set's
	st      statusFile
	// current is whether it reviewed every target at the head the target has now. It can have reviewed more PRs, which
	// left the set since: left names those.
	current bool
	left    map[string]bool
}

// choose picks the finished review to serve for the set id; ok is false when there is none. A review is looked for by
// what it reviewed, not only by its name, because merging a PR changes a set's revision, and can change its id, with no
// new code to review. In order:
//
//  1. the current revision's own review;
//  2. one of this id that covers every target at its current head, the newest first;
//  3. one stored under another id that does;
//  4. this id's newest, which is out of date;
//  5. the newest under another id that reviewed one of the targets at an older head, out of date too.
func (s *Store) choose(id string, cur Current) (choice, bool, error) {
	own, err := s.finished(id)
	if err != nil {
		return choice{}, false, err
	}
	if cur.Revision == "" {
		if len(own) == 0 {
			return choice{}, false, nil
		}
		return own[0], true, nil
	}
	for _, c := range own {
		if c.rev == cur.Revision {
			c.current = true
			return c, true, nil
		}
	}
	for _, c := range own {
		if c.left, c.current = s.covers(c, cur.Targets); c.current {
			return c, true, nil
		}
	}
	others, err := s.others()
	if err != nil {
		return choice{}, false, err
	}
	for _, c := range others {
		if c.id == id {
			continue
		}
		if c.left, c.current = s.covers(c, cur.Targets); c.current {
			return c, true, nil
		}
	}
	if len(own) > 0 {
		return own[0], true, nil
	}
	for _, c := range others {
		heads := s.reviewedHeads(c.id, c.rev)
		if slices.ContainsFunc(cur.Targets, func(t sets.Member) bool { _, ok := heads[t.Key()]; return ok }) {
			return c, true, nil
		}
	}
	return choice{}, false, nil
}

// Find is the id of the newest finished review that covers a PR, for a PR that is in no open set any more.
func (s *Store) Find(key string) (string, error) {
	all, err := s.others()
	if err != nil {
		return "", err
	}
	for _, c := range all {
		if _, ok := s.reviewedHeads(c.id, c.rev)[key]; ok {
			return c.id, nil
		}
	}
	return "", nil
}

// finished is a set's finished reviews: the one "latest" names, then the newest first.
func (s *Store) finished(id string) ([]choice, error) {
	names, err := s.revisions(id)
	if err != nil {
		return nil, err
	}
	latest := s.latest(id)
	var out []choice
	for _, name := range names {
		st, ok, err := s.status(id, name)
		if err != nil {
			return nil, err
		}
		if ok && st.Status == Done {
			out = append(out, choice{id: id, rev: name, st: st})
		}
	}
	slices.SortFunc(out, func(a, b choice) int {
		if (a.rev == latest) != (b.rev == latest) {
			if a.rev == latest {
				return -1
			}
			return 1
		}
		return newerFirst(a, b)
	})
	return out, nil
}

// others is every set's finished reviews, newest first, read once per Store. A set's directory that isn't one (a link
// out of the tree) is left out: it has nothing to say about another set.
func (s *Store) others() ([]choice, error) {
	if s.all != nil {
		return s.all, nil
	}
	names, err := s.list("sets")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	all := []choice{}
	for _, id := range names {
		if !sets.IDRe.MatchString(id) {
			continue
		}
		own, err := s.finished(id)
		if unreadable(err) {
			return nil, err
		}
		if err != nil {
			log.Printf("set %s: %v", id, err)
		}
		all = append(all, own...)
	}
	slices.SortStableFunc(all, newerFirst)
	s.all = all
	return all, nil
}

func newerFirst(a, b choice) int {
	if c := started(b.st).Compare(started(a.st)); c != 0 {
		return c
	}
	return strings.Compare(b.id+"/"+b.rev, a.id+"/"+a.rev)
}

// covers is whether a review read every target at the head it has now, and which PRs it read besides.
func (s *Store) covers(c choice, targets []sets.Member) (map[string]bool, bool) {
	if len(targets) == 0 {
		return nil, false
	}
	heads := s.reviewedHeads(c.id, c.rev)
	left := map[string]bool{}
	for k := range heads {
		left[k] = true
	}
	for _, t := range targets {
		if t.HeadSHA == "" || heads[t.Key()] != t.HeadSHA {
			return nil, false
		}
		delete(left, t.Key())
	}
	return left, true
}

// reviewedHeads is the heads a stored review read, by sets.Key. The revision is a hash of exactly that, so a list that
// doesn't hash to the directory's name is damaged or belongs to something else, and counts as nothing: the set is then
// reviewed again, which costs money, where believing it could show an old review as current.
func (s *Store) reviewedHeads(id, rev string) map[string]string {
	name := id + "/" + rev
	if h, ok := s.heads[name]; ok {
		return h
	}
	type list []struct {
		Repo    string `json:"repo"`
		Number  int    `json:"number"`
		HeadSHA string `json:"head_sha"`
	}
	var meta struct{ Targets list }
	var chunks struct{ PRs list }
	s.readJSON(path.Join("sets", name, "meta.json"), &meta)
	var heads map[string]string
	for _, read := range []func() list{func() list { return meta.Targets }, func() list {
		s.readJSON(path.Join("sets", name, "chunks.json"), &chunks)
		return chunks.PRs
	}} {
		var ms []sets.Member
		h := map[string]string{}
		for _, p := range read() {
			ms = append(ms, sets.Member{Repo: p.Repo, Number: p.Number, HeadSHA: p.HeadSHA})
			h[sets.Key(p.Repo, p.Number)] = p.HeadSHA
		}
		if len(ms) > 0 && sets.Revision(ms) == rev {
			heads = h
			break
		}
	}
	if s.heads == nil {
		s.heads = map[string]map[string]string{}
	}
	s.heads[name] = heads
	return heads
}
