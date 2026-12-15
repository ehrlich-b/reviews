// Package results reads what the review runner stores for a set, RESULTS/sets/<id>/<revision>/*.json, and turns it
// into the document the API serves: findings joined to chunks, what a person must read, and what is out of date.
package results

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path"
	"path/filepath"
	"syscall"
	"time"

	"github.com/ehrlich-b/reviews/internal/sets"
)

// maxFile bounds one stored file. Chunk documents hold no code text, so even a large set is far below it.
const maxFile = 64 << 20

// ErrNoReview is a set with no finished review.
var ErrNoReview = errors.New("no stored review")

const (
	None    = "none"
	Running = "running"
	Done    = "done"
	Failed  = "failed"
)

// Store is the results tree. Every read goes through os.Root, which refuses a symlink that leaves the tree.
type Store struct {
	root *os.Root
}

// Open opens the results tree. A tree that isn't there is an error, not an empty one: answering "nothing is reviewed"
// while a disk is missing would have every set reviewed again.
func Open(dir string) (*Store, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("results dir: %w", err)
	}
	return &Store{root: root}, nil
}

func (s *Store) Close() error { return s.root.Close() }

// Status is a set's review as the queue shows it. Revision is the revision the rest describes.
type Status struct {
	Status     string     `json:"status"`
	Revision   *string    `json:"revision"`
	Stale      bool       `json:"stale"`
	Verdict    *string    `json:"verdict"`
	FinishedAt *time.Time `json:"finished_at"`
}

type statusFile struct {
	Status                string
	StartedAt, FinishedAt *time.Time
}

// Status is the review of the set's current revision when there is one, in any state, so a scheduler sees that this
// exact combination was already tried. Otherwise it is the newest finished review, or failing that the newest attempt,
// with Stale set. current is "" for a set that is no longer open.
func (s *Store) Status(id, current string) (Status, error) {
	none := Status{Status: None}
	if !sets.IDRe.MatchString(id) {
		return none, nil
	}
	rev, st, err := s.pick(id, current)
	if err != nil || rev == "" {
		return none, err
	}
	out := Status{Status: st.Status, Revision: &rev, Stale: current != "" && rev != current, FinishedAt: st.FinishedAt}
	if st.Status == Done {
		var review struct {
			Verdict *string `json:"verdict"`
		}
		// An unreadable review keeps its status; the result route says what is wrong with it.
		if s.readJSON(path.Join("sets", id, rev, "review.json"), &review) == nil {
			out.Verdict = review.Verdict
		}
	}
	return out, nil
}

func (s *Store) pick(id, current string) (string, statusFile, error) {
	if sets.RevisionRe.MatchString(current) {
		st, ok, err := s.status(id, current)
		if err != nil || ok {
			return current, st, err
		}
	}
	if rev, st, err := s.pickDone(id, ""); err != nil || rev != "" {
		return rev, st, err
	}
	return s.newest(id, func(statusFile) bool { return true })
}

// pickDone is the finished review to serve: the current revision's, else the one "latest" names, else the newest.
func (s *Store) pickDone(id, current string) (string, statusFile, error) {
	for _, rev := range []string{current, s.latest(id)} {
		if !sets.RevisionRe.MatchString(rev) {
			continue
		}
		if st, ok, err := s.status(id, rev); err != nil || (ok && st.Status == Done) {
			return rev, st, err
		}
	}
	return s.newest(id, func(st statusFile) bool { return st.Status == Done })
}

// latest reads the "latest" link as a name and never follows it: only a revision directory beside it counts.
func (s *Store) latest(id string) string {
	dir := path.Join("sets", id)
	target, err := s.root.Readlink(path.Join(dir, "latest"))
	if err != nil {
		return ""
	}
	want := filepath.FromSlash(dir)
	if filepath.IsAbs(target) {
		if want, err = filepath.Abs(filepath.Join(s.root.Name(), want)); err != nil {
			return ""
		}
	} else {
		target = filepath.Join(want, target)
	}
	if filepath.Dir(filepath.Clean(target)) != want {
		return ""
	}
	return filepath.Base(target)
}

// newest is the set's most recently started attempt that keep accepts, "" when there is none.
func (s *Store) newest(id string, keep func(statusFile) bool) (string, statusFile, error) {
	dir, err := s.root.Open(path.Join("sets", id))
	if errors.Is(err, fs.ErrNotExist) {
		return "", statusFile{}, nil
	}
	if err != nil {
		return "", statusFile{}, fmt.Errorf("set %s: %w", id, err)
	}
	defer dir.Close()
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return "", statusFile{}, fmt.Errorf("set %s: %w", id, err)
	}
	best, bestSt := "", statusFile{}
	for _, name := range names {
		if !sets.RevisionRe.MatchString(name) {
			continue
		}
		st, ok, err := s.status(id, name)
		if err != nil {
			return "", statusFile{}, err
		}
		if !ok || !keep(st) {
			continue
		}
		if best == "" || started(st).After(started(bestSt)) || (started(st).Equal(started(bestSt)) && name > best) {
			best, bestSt = name, st
		}
	}
	return best, bestSt, nil
}

func started(st statusFile) time.Time {
	if st.StartedAt == nil {
		return time.Time{}
	}
	return *st.StartedAt
}

// status reads one revision's status.json; ok is false when there is none. One that can't be read or parsed is a failed
// attempt: something ran, and nothing it left can be trusted. It is no error, so one bad file doesn't take the queue
// down, and not "none", so the review isn't run again and again. A bad time is only left out.
func (s *Store) status(id, rev string) (statusFile, bool, error) {
	raw, err := s.read(path.Join("sets", id, rev, "status.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return statusFile{}, false, nil
	}
	if err != nil {
		log.Printf("set %s revision %s: %v", id, rev, err)
		return statusFile{Status: Failed}, true, nil
	}
	var file struct {
		Status     string          `json:"status"`
		StartedAt  json.RawMessage `json:"started_at"`
		FinishedAt json.RawMessage `json:"finished_at"`
	}
	err = json.Unmarshal(raw, &file)
	st := statusFile{Status: file.Status, StartedAt: when(file.StartedAt), FinishedAt: when(file.FinishedAt)}
	if err != nil || (st.Status != Running && st.Status != Done && st.Status != Failed) {
		return statusFile{Status: Failed}, true, nil
	}
	return st, true, nil
}

func when(raw json.RawMessage) *time.Time {
	var t *time.Time
	if json.Unmarshal(raw, &t) != nil {
		return nil
	}
	return t
}

func (s *Store) readJSON(name string, into any) error {
	raw, err := s.read(name)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return fmt.Errorf("parse %s: %w", path.Base(name), err)
	}
	return nil
}

// read reads one regular file of the tree. Opening without blocking keeps a named pipe from holding a request.
func (s *Store) read(name string) ([]byte, error) {
	st, err := s.root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path.Base(name))
	}
	f, err := s.root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if st, err = f.Stat(); err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path.Base(name))
	}
	b, err := io.ReadAll(io.LimitReader(f, maxFile+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path.Base(name), err)
	}
	if len(b) > maxFile {
		return nil, fmt.Errorf("%s is over %d bytes", path.Base(name), maxFile)
	}
	return b, nil
}
