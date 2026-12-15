package results

import (
	"errors"
	"io/fs"
	"log"
	"slices"
	"time"
)

// Pending is a set whose first review is still to come: the queue file or a kick says one is due.
const Pending = "pending"

// Why a set's next review hasn't started (Next.Reason).
const (
	ReasonQueued  = "queued"      // it is due and starts when a run is free
	ReasonOff     = "off"         // reviews are off, or this kind of review is
	ReasonNone    = "not_covered" // the scheduler doesn't review this set
	ReasonUnknown = "unknown"     // nothing recent from the scheduler, so nothing is claimed
)

// queueMaxAge is how old the scheduler's file may be. It is rewritten every minute or so.
const queueMaxAge = 20 * time.Minute

// runMax is longer than any run may take. A run that was killed outright can't write that it ended.
const runMax = 4 * time.Hour

// Next is what is to come for a set, beside the review it has.
type Next struct {
	State     string     `json:"state"` // pending, running or none
	Reason    *string    `json:"reason"`
	NotBefore *time.Time `json:"not_before"` // when the scheduler may start it, where known
	KickedAt  *time.Time `json:"kicked_at"`
}

// Queue is queue.json, what the scheduler last decided about each set.
type Queue struct {
	UpdatedAt time.Time             `json:"updated_at"`
	Enabled   bool                  `json:"enabled"` // false: nothing starts, whatever the sets say
	Stopped   bool                  `json:"stopped"` // off until a newer file: nothing writes one, so this one doesn't age
	Sets      map[string]QueueEntry `json:"sets"`
}

// QueueEntry is one set in queue.json.
type QueueEntry struct {
	Revision  string      `json:"revision"`
	State     string      `json:"state"`
	Reason    *string     `json:"reason"`
	NotBefore *time.Time  `json:"not_before"`
	KickedAt  *time.Time  `json:"kicked_at"`  // the kick this entry is about: one it waits with, or the one being run
	KicksUsed []time.Time `json:"kicks_used"` // those runs took: they are over
}

// Used says whether a run took the kick of that time.
func (e QueueEntry) Used(at time.Time) bool { return slices.ContainsFunc(e.KicksUsed, at.Equal) }

// Queue reads queue.json. It is nil when the file is missing, damaged or old: the scheduler then may have stopped, and what
// it last said is no answer.
func (s *Store) Queue(now time.Time) *Queue {
	var q Queue
	if err := s.readJSON("queue.json", &q); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Printf("results: queue.json: %v", err)
		}
		return nil
	}
	if q.Stopped && !q.Enabled {
		return &q
	}
	if age := now.Sub(q.UpdatedAt); age > queueMaxAge || age < -queueMaxAge {
		return nil
	}
	return &q
}

// NextReview is what is to come for a set, from the scheduler's file (nil when there is none to go by), the newest kick no
// run took yet, and whether the set's review is current.
func NextReview(q *Queue, id, revision string, kicked *time.Time, current bool) Next {
	none := func(reason string) Next { return Next{State: None, Reason: &reason} }
	if current {
		return Next{State: None}
	}
	var e QueueEntry
	if q != nil {
		e = q.Sets[id]
	}
	if e.State == Running && e.Revision == revision {
		return Next{State: Running, KickedAt: e.KickedAt}
	}
	if e.State == Running { // a run on older commits: it says nothing about these
		e = QueueEntry{}
	}
	told := e.KickedAt != nil && (kicked == nil || !kicked.After(*e.KickedAt)) // the scheduler knows of the kick
	if kicked == nil {
		kicked = e.KickedAt // one whose run ended before it reviewed anything
	}
	out := Next{State: e.State, Reason: e.Reason, NotBefore: e.NotBefore, KickedAt: kicked}
	switch {
	case q == nil:
		out = none(ReasonUnknown)
	case !q.Enabled:
		out = none(ReasonOff)
	case kicked != nil && told:
		return out
	case kicked != nil:
		out = none(ReasonQueued)
	case e.Revision != revision || (e.State != Pending && e.State != None):
		out = none(ReasonUnknown) // posted or pushed since the scheduler last looked
	}
	if kicked != nil {
		out.State, out.KickedAt = Pending, kicked
	}
	return out
}

// With is the review's state in the light of what is to come. "none" then means that no review is coming. A run that was
// killed leaves "running" behind: the scheduler saying that this revision waits for a run is the better witness. So is a
// scheduler that is there (told) and doesn't say it runs, once no run could take that long.
func (st Status) With(next Next, revision string, told bool, now time.Time) Status {
	if next.State == Pending && (st.Status == None || (st.Status == Running && st.Revision != nil && *st.Revision == revision)) {
		st.Status = Pending
	}
	if told && st.Status == Running && next.State != Running && st.startedAt != nil && now.Sub(*st.startedAt) > runMax {
		st.Status = Failed
	}
	return st
}
