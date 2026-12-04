package sync

import (
	"fmt"
	"log"
	gosync "sync"
)

// maxMergeWalk bounds the first-parent walk past merge commits. A branch that has only merged main for longer than
// this keeps the head's date, as before the rule.
const maxMergeWalk = 50

// commitRule names how gitea_prs.last_commit_at is computed. A repo whose stored rule differs has its open PRs'
// dates recomputed once, though their heads haven't moved (the rows written before the rule hold the head's date).
const (
	commitRule    = "newest-non-merge"
	commitRuleKey = "gitea_last_commit_rule:"
)

// commitCache memoizes the walk by commit sha (commits never change): a merge's answer is its first parent's, so a
// push that merges main again costs one read, not a walk back to the last real commit.
type commitCache struct {
	mu       gosync.Mutex
	resolved map[string]string // repo@sha -> committed date of the newest non-merge commit on its first-parent line
	logged   map[string]bool   // repo!idx@head whose fallback was logged
	retry    map[string]bool   // repo@head that fell back on a failed read: walked again next sync, not left on the head's date
}

const commitCacheMax = 20000

func (c *commitCache) get(key string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	d, ok := c.resolved[key]
	return d, ok
}

func (c *commitCache) put(keys []string, date string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.resolved == nil || len(c.resolved)+len(keys) > commitCacheMax {
		c.resolved = map[string]string{}
	}
	for _, k := range keys {
		c.resolved[k] = date
	}
}

func (c *commitCache) setRetry(key string, on bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.retry == nil || len(c.retry) > commitCacheMax {
		c.retry = map[string]bool{}
	}
	if on {
		c.retry[key] = true
	} else {
		delete(c.retry, key)
	}
}

// retrying is whether repo's head fell back on a failed read and must be walked again.
func (s *Syncer) retrying(repo, head string) bool {
	s.commits.mu.Lock()
	defer s.commits.mu.Unlock()
	return s.commits.retry[repo+"@"+head]
}

// once is whether key's fallback hasn't been logged yet, and marks it.
func (c *commitCache) once(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.logged == nil || len(c.logged) > commitCacheMax {
		c.logged = map[string]bool{}
	}
	if c.logged[key] {
		return false
	}
	c.logged[key] = true
	return true
}

// lastCommitAt is a PR's last commit as the court reads it: the committed date of the newest
// non-merge commit, found by walking first parents from the head until a commit with at most one parent. Merging
// main into the branch isn't the author answering a review, so it moves neither "comment-addressed" nor
// "changes-addressed". A failed head read is an error, as before; a failed parent read or a walk past
// maxMergeWalk falls back to the head's own date (the previous rule), logged once per PR and head. A failed read
// is walked again on the next sync (in this process), so a transient error doesn't leave a merge-only push looking
// like an answer until the head moves.
func (s *Syncer) lastCommitAt(repo string, idx int, head string) (string, error) {
	key := func(sha string) string { return repo + "@" + sha }
	if d, ok := s.commits.get(key(head)); ok {
		s.commits.setRetry(key(head), false)
		return d, nil
	}
	h, err := s.gt.Commit(s.giteaOrg, repo, head)
	if err != nil {
		return "", err
	}
	fallback := func(why string) (string, error) {
		if s.commits.once(fmt.Sprintf("%s!%d@%s", repo, idx, head)) {
			log.Printf("gitea %s!%d: last commit: %s; using the head %.8s's date", repo, idx, why, head)
		}
		return h.Date, nil
	}
	seen := []string{key(head)}
	cur := h
	for hops := 0; len(cur.Parents) > 1; hops++ {
		if hops == maxMergeWalk {
			return fallback(fmt.Sprintf("no non-merge commit within %d first parents", maxMergeWalk))
		}
		next := cur.Parents[0]
		if d, ok := s.commits.get(key(next)); ok {
			s.commits.put(seen, d)
			return d, nil
		}
		if cur, err = s.gt.Commit(s.giteaOrg, repo, next); err != nil {
			s.commits.setRetry(key(head), true)
			return fallback(fmt.Sprintf("reading %.8s: %v", next, err))
		}
		seen = append(seen, key(next))
	}
	s.commits.put(seen, cur.Date)
	s.commits.setRetry(key(head), false)
	return cur.Date, nil
}
