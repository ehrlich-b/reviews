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
	"slices"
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
// A Store is for one request: what it has read of other sets it keeps.
type Store struct {
	root  *os.Root
	all   []choice                     // every finished review, once others has run
	heads map[string]map[string]string // what reviewedHeads found, by "id/revision"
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

// Status is a set's review as the queue shows it. Revision is the revision the rest describes, and StoredSetID the set
// id it is stored under, which is another one when the set's id changed since.
type Status struct {
	Status      string     `json:"status"`
	Revision    *string    `json:"revision"`
	StoredSetID *string    `json:"stored_set_id"`
	Stale       bool       `json:"stale"`
	Verdict     *string    `json:"verdict"`
	FinishedAt  *time.Time `json:"finished_at"`
	startedAt   *time.Time
}

type statusFile struct {
	Status                string
	StartedAt, FinishedAt *time.Time
}

// Status is the finished review that is current for the set (choose) when there is one. Otherwise it is the attempt at
// the set's current revision, in any state, so a scheduler sees that this exact combination was already tried; failing
// that the newest finished review, or the newest attempt, with Stale set.
func (s *Store) Status(id string, cur Current) (Status, error) {
	none := Status{Status: None}
	if !sets.IDRe.MatchString(id) {
		return none, nil
	}
	c, ok, err := s.choose(id, cur)
	if err != nil {
		return none, err
	}
	if !c.current && sets.RevisionRe.MatchString(cur.Revision) {
		st, tried, err := s.status(id, cur.Revision)
		if err != nil {
			return none, err
		}
		if tried {
			c, ok = choice{id: id, rev: cur.Revision, st: st, current: true}, true
		}
	}
	if !ok {
		if c, ok, err = s.newest(id); err != nil || !ok {
			return none, err
		}
	}
	out := Status{Status: c.st.Status, Revision: &c.rev, StoredSetID: &c.id, Stale: cur.Revision != "" && !c.current,
		FinishedAt: c.st.FinishedAt, startedAt: c.st.StartedAt}
	if c.st.Status == Done {
		var review struct {
			Verdict *string `json:"verdict"`
		}
		// An unreadable review keeps its status; the result route says what is wrong with it.
		if s.readJSON(path.Join("sets", c.id, c.rev, "review.json"), &review) == nil {
			out.Verdict = review.Verdict
		}
	}
	return out, nil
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

// newest is the set's most recently started attempt, in any state.
func (s *Store) newest(id string) (choice, bool, error) {
	names, err := s.revisions(id)
	if err != nil {
		return choice{}, false, err
	}
	var all []choice
	for _, name := range names {
		st, ok, err := s.status(id, name)
		if err != nil {
			return choice{}, false, err
		}
		if ok {
			all = append(all, choice{id: id, rev: name, st: st})
		}
	}
	if len(all) == 0 {
		return choice{}, false, nil
	}
	return slices.MinFunc(all, newerFirst), true, nil
}

// revisions is the names in a set's directory that can be revisions.
func (s *Store) revisions(id string) ([]string, error) {
	names, err := s.list(path.Join("sets", id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("set %s: %w", id, err)
	}
	return slices.DeleteFunc(names, func(n string) bool { return !sets.RevisionRe.MatchString(n) }), nil
}

func (s *Store) list(dir string) ([]string, error) {
	d, err := s.root.Open(dir)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	return d.Readdirnames(-1)
}

func started(st statusFile) time.Time {
	if st.StartedAt == nil {
		return time.Time{}
	}
	return *st.StartedAt
}

// status reads one revision's status.json; ok is false when there is none. One that can't be read or parsed is a failed
// attempt: something ran, and nothing it left can be trusted. It is no error, so one bad file doesn't take the queue
// down, and not "none", so the review isn't run again and again. A bad time is only left out. A system that won't let
// the file be read says nothing about the run, so that is an error.
func (s *Store) status(id, rev string) (statusFile, bool, error) {
	raw, err := s.read(path.Join("sets", id, rev, "status.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return statusFile{}, false, nil
	}
	if unreadable(err) {
		return statusFile{}, false, fmt.Errorf("set %s revision %s: %w", id, rev, err)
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

// unreadable is whether err is the system's (permissions, a disk error, too many open files), not about what is stored.
func unreadable(err error) bool {
	var no syscall.Errno
	if !errors.As(err, &no) {
		return false
	}
	switch no {
	case syscall.ENOENT, syscall.ENOTDIR, syscall.EISDIR, syscall.ELOOP, syscall.ENXIO:
		return false
	}
	return true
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
