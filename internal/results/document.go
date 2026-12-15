package results

import (
	"encoding/json"
	"fmt"
	"log"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/ehrlich-b/reviews/internal/chunk"
	"github.com/ehrlich-b/reviews/internal/sets"
)

// Document is one set's review as the API serves it.
type Document struct {
	SchemaVersion   int        `json:"schema_version"`
	ID              string     `json:"id"`
	SetID           string     `json:"set_id,omitempty"` // only on the per-PR route
	StoredSetID     string     `json:"stored_set_id"`    // the id the review is stored under, when the set's id changed since
	Revision        string     `json:"revision"`
	Stale           bool       `json:"stale"`
	CurrentRevision *string    `json:"current_revision"`
	FinishedAt      *time.Time `json:"finished_at"`
	// Warnings says in plain words which stored files were missing or damaged, so a short answer never reads as a
	// clean one.
	Warnings []string `json:"warnings"`
	PRs      []PR     `json:"prs"`
	// PRsLeft are PRs the review read that are in the set no longer (merged, closed, a draft again). What it says about
	// them is left out; the overview was written with them in view.
	PRsLeft  []located        `json:"prs_left"`
	Overview Overview         `json:"overview"`
	Findings []map[string]any `json:"findings"`
	Chunks   []map[string]any `json:"chunks"`
	Run      Run              `json:"run"`
	// Next is what is to come; the server fills it in.
	Next Next `json:"next"`

	view view // the same, typed, for Markdown
}

// PR is one reviewed pull request.
type PR struct {
	Repo           string  `json:"repo"`
	Number         int     `json:"number"`
	HeadSHA        *string `json:"head_sha"`
	CurrentHeadSHA *string `json:"current_head_sha"`
	Stale          bool    `json:"stale"`
	Summary        string  `json:"summary"`
	// ChunkError is why this PR has no chunks; a person then has the whole diff to read.
	ChunkError *string `json:"chunk_error"`
	Lines      struct {
		Changed    int `json:"changed"`
		Review     int `json:"review"`
		Fold       int `json:"fold"`
		Exclude    int `json:"exclude"`
		NeedsHuman int `json:"needs_human"`
	} `json:"lines"`

	baseSHA string
}

// Overview is the set-level part of the stored review.
type Overview struct {
	Summary           string           `json:"summary"`
	Verdict           *string          `json:"verdict"`
	DesignAssessment  string           `json:"design_assessment"`
	Perspectives      json.RawMessage  `json:"perspectives"`
	OpenQuestions     json.RawMessage  `json:"open_questions"`
	MergeOrder        []map[string]any `json:"merge_order"`
	CoverageOmissions json.RawMessage  `json:"coverage_omissions"`
}

// Run is what the review cost.
type Run struct {
	ReviewModel *string  `json:"review_model"`
	ScorerModel *string  `json:"scorer_model"`
	Seconds     *float64 `json:"seconds"`
	CostUSD     *float64 `json:"cost_usd"`
}

type located struct {
	Repo   string `json:"repo"`
	Number int    `json:"number"`
}

type finding struct {
	located
	File    string `json:"file"`
	Path    string `json:"path"`
	Line    int    `json:"line"`
	Bucket  string `json:"bucket"`
	Persona string `json:"persona"`
	What    string `json:"what"`
	Why     string `json:"why"`
	Fix     string `json:"fix"`
	id      string
	chunk   int // index into the chunks, -1 for none
}

func (f finding) path() string {
	p := f.File
	if p == "" {
		p = f.Path
	}
	if p == "" {
		return ""
	}
	return path.Clean(p) // "./a.go" is a.go
}

type chunkView struct {
	chunk.Chunk
	located
	damaged  bool // some of it couldn't be read, so nothing about it can be trusted
	needs    bool
	why      string
	scores   map[string]string
	findings []string
}

type view struct {
	findings []finding
	chunks   []chunkView
}

// axes are the ratings a valid score must have.
var axes = []string{"risk", "security", "performance", "design"}

var levels = map[string]bool{"none": true, "low": true, "medium": true, "high": true}

// Load builds the document of the review to serve for a set (choose), marked stale unless it read every target at the
// head it has now. ErrNoReview when there is none.
func (s *Store) Load(id string, cur Current) (*Document, error) {
	if !sets.IDRe.MatchString(id) {
		return nil, ErrNoReview
	}
	pick, ok, err := s.choose(id, cur)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrNoReview
	}
	rev, left := pick.rev, pick.left
	dir := path.Join("sets", pick.id, rev)
	doc := &Document{SchemaVersion: 1, ID: id, StoredSetID: pick.id, Revision: rev, FinishedAt: pick.st.FinishedAt, Warnings: []string{},
		PRs: []PR{}, PRsLeft: []located{}, Findings: []map[string]any{}, Chunks: []map[string]any{}}
	if cur.Revision != "" {
		doc.CurrentRevision = &cur.Revision
		doc.Stale = !pick.current
	}
	warn := func(format string, args ...any) {
		doc.Warnings = append(doc.Warnings, fmt.Sprintf(format, args...))
		log.Printf("set %s revision %s: %s", id, rev, fmt.Sprintf(format, args...))
	}

	var review struct {
		Summary           string            `json:"summary"`
		Verdict           *string           `json:"verdict"`
		DesignAssessment  string            `json:"design_assessment"`
		Perspectives      json.RawMessage   `json:"perspectives"`
		OpenQuestions     json.RawMessage   `json:"open_questions"`
		CoverageOmissions json.RawMessage   `json:"coverage_omissions"`
		MergeOrder        []json.RawMessage `json:"merge_order"`
		Findings          []json.RawMessage `json:"findings"`
		PRs               []struct {
			located
			Summary string `json:"summary"`
		} `json:"prs"`
	}
	if err := s.readJSON(path.Join(dir, "review.json"), &review); err != nil {
		return nil, fmt.Errorf("set %s revision %s: %w", id, rev, err)
	}

	// The PRs: one chunk document each, then any the review names without one.
	var stored struct {
		PRs []struct {
			located
			BaseSHA string            `json:"base_sha"`
			HeadSHA string            `json:"head_sha"`
			Totals  *chunk.Totals     `json:"totals"`
			Chunks  []json.RawMessage `json:"chunks"`
			Error   *string           `json:"error"`
		} `json:"prs"`
		HighPaths *[]struct {
			located
			Path string `json:"path"`
		} `json:"high_paths"`
	}
	chunksErr := s.readJSON(path.Join(dir, "chunks.json"), &stored)
	if chunksErr != nil {
		warn("the stored chunks can't be read, so no chunk is listed: a person has every changed line to read")
		stored.PRs, stored.HighPaths = nil, nil
	}
	// The stored chunks come first: they name the repos the reviewer saw, even when an owner was renamed since.
	names := namer{stored: map[string]string{}, open: map[string]string{}}
	for _, p := range stored.PRs {
		names.add(names.stored, p.located)
	}
	for _, t := range cur.Targets {
		names.add(names.open, located{t.Repo, t.Number})
	}
	prAt := map[string]int{}
	addPR := func(repo string, number int) int {
		k := sets.Key(repo, number)
		if i, ok := prAt[k]; ok {
			return i
		}
		prAt[k] = len(doc.PRs)
		doc.PRs = append(doc.PRs, PR{Repo: repo, Number: number})
		return prAt[k]
	}
	for _, p := range stored.PRs {
		repo := names.full(p.located)
		if left[sets.Key(repo, p.Number)] {
			doc.PRsLeft = append(doc.PRsLeft, located{repo, p.Number})
			continue
		}
		_, twice := prAt[sets.Key(repo, p.Number)]
		pr := &doc.PRs[addPR(repo, p.Number)]
		// A problem found first stays: a second one can't make the PR whole again.
		problem := func(msg string) {
			if pr.ChunkError == nil {
				pr.ChunkError = &msg
			}
			warn("%s#%d: %s: a person has its whole diff to read", repo, p.Number, msg)
		}
		if twice {
			problem("its chunks are stored twice")
		}
		if p.Error != nil {
			problem("it was not cut into chunks (" + *p.Error + ")")
		} else if p.Totals == nil || p.Chunks == nil {
			problem("its stored chunks are incomplete")
		}
		if p.Totals == nil {
			p.Totals = &chunk.Totals{}
		}
		if p.HeadSHA != "" {
			pr.HeadSHA = &p.HeadSHA
		}
		pr.baseSHA = p.BaseSHA
		pr.Lines.Changed, pr.Lines.Review = p.Totals.Lines.Changed, p.Totals.Lines.Review
		pr.Lines.Fold, pr.Lines.Exclude = p.Totals.Lines.Fold, p.Totals.Lines.Exclude
		lines := 0
		for i, raw := range p.Chunks {
			var out map[string]any
			if json.Unmarshal(raw, &out) != nil || out == nil {
				warn("%s#%d: stored chunk %d is damaged and left out", repo, p.Number, i)
				continue
			}
			v := chunkView{located: located{repo, p.Number}}
			if err := json.Unmarshal(raw, &v.Chunk); err != nil {
				v.damaged = true
			}
			if v.Chunk.Path == "" || v.ID == "" {
				v.damaged = true
			}
			if v.damaged {
				warn("%s#%d: stored chunk %d is damaged: a person has it to read", repo, p.Number, i)
				v.Class = chunk.ClassReview
			}
			lines += v.Added + v.Deleted
			out["repo"], out["number"] = repo, p.Number
			doc.Chunks = append(doc.Chunks, out)
			doc.view.chunks = append(doc.view.chunks, v)
		}
		if p.Error == nil && lines != p.Totals.Lines.Changed {
			problem(fmt.Sprintf("the stored chunks hold %d of %d changed lines", lines, p.Totals.Lines.Changed))
		}
	}
	for _, p := range review.PRs {
		if p.Repo == "" || p.Number <= 0 || left[sets.Key(names.full(p.located), p.Number)] {
			continue
		}
		i := addPR(names.full(p.located), p.Number)
		doc.PRs[i].Summary = p.Summary
	}
	if rev == cur.Revision { // a target the files forgot still shows up, as one without chunks
		for _, t := range cur.Targets {
			addPR(t.Repo, t.Number)
		}
	}
	for i := range doc.PRs {
		pr := &doc.PRs[i]
		if pr.HeadSHA == nil && pr.ChunkError == nil {
			msg := "no chunks are stored for this PR"
			pr.ChunkError = &msg
			if chunksErr == nil {
				warn("%s#%d has no stored chunks: a person has its whole diff to read", pr.Repo, pr.Number)
			}
		}
		if head := cur.Heads[sets.Key(pr.Repo, pr.Number)]; head != "" {
			pr.CurrentHeadSHA = &head
			// Without the reviewed head, the set's own answer stands.
			pr.Stale = (pr.HeadSHA == nil && doc.Stale) || (pr.HeadSHA != nil && *pr.HeadSHA != head)
			doc.Stale = doc.Stale || pr.Stale // a set that is no longer open can still hold a PR that moved
		} else if cur.Revision == "" {
			warn("%s#%d is no longer open and its last commit isn't known: commits pushed after this review wouldn't show", pr.Repo, pr.Number)
		}
	}

	doc.Overview = Overview{Summary: review.Summary, Verdict: review.Verdict, DesignAssessment: review.DesignAssessment,
		Perspectives: list(review.Perspectives), OpenQuestions: list(review.OpenQuestions),
		CoverageOmissions: list(review.CoverageOmissions), MergeOrder: []map[string]any{}}
	for _, raw := range review.MergeOrder {
		var at located
		var out map[string]any
		if json.Unmarshal(raw, &at) != nil || json.Unmarshal(raw, &out) != nil || out == nil {
			warn("a merge order entry is damaged and left out")
			continue
		}
		out["repo"] = names.full(at)
		if left[sets.Key(names.full(at), at.Number)] {
			continue
		}
		doc.Overview.MergeOrder = append(doc.Overview.MergeOrder, out)
	}

	chunksOf := map[string][]int{} // PR key + path -> chunks
	oldPaths := map[string]bool{}
	for i, c := range doc.view.chunks {
		k := fileKey(c.located, c.Chunk.Path)
		chunksOf[k] = append(chunksOf[k], i)
		if c.OldPath != nil && *c.OldPath != c.Chunk.Path { // a path rule can name a moved file by its old place
			oldPaths[fileKey(c.located, *c.OldPath)] = true
		}
	}
	// A finding that can't be placed may sit on any chunk of its file, or of its PR or the set when those are unknown
	// too, so all of them go to a person. The keys are a file key, a PR key and "".
	doubt := map[string]bool{}
	if review.Findings == nil {
		warn("the stored review has no list of findings: every review chunk is marked for a person")
		doubt[""] = true
	}
	if review.Verdict == nil {
		warn("the stored review has no verdict")
	}
	for i, raw := range review.Findings {
		f := finding{id: fmt.Sprintf("f%d", i+1), chunk: -1}
		var out map[string]any
		if json.Unmarshal(raw, &out) != nil || out == nil {
			warn("stored finding %d is damaged and left out: every review chunk is marked for a person", i+1)
			doubt[""] = true
			continue
		}
		damaged := json.Unmarshal(raw, &f) != nil
		f.Repo = names.full(f.located)
		if !damaged && left[sets.Key(f.Repo, f.Number)] {
			continue
		}
		nameless := f.Repo == "" || f.Number <= 0 || f.path() == ""
		f.chunk = place(f, doc.view.chunks, chunksOf[fileKey(f.located, f.path())])
		if damaged || nameless || (f.chunk < 0 && f.Line <= 0) {
			warn("stored finding %d doesn't say where it is: every review chunk it may sit on is marked for a person", i+1)
			_, known := prAt[sets.Key(f.Repo, f.Number)]
			switch {
			case len(chunksOf[fileKey(f.located, f.path())]) > 0:
				doubt[fileKey(f.located, f.path())] = true
			case known:
				doubt[sets.Key(f.Repo, f.Number)] = true
			default:
				doubt[""] = true
			}
		}
		out["id"], out["repo"], out["chunk_id"], out["ordinal"] = f.id, f.Repo, nil, nil
		if f.chunk >= 0 {
			c := &doc.view.chunks[f.chunk]
			c.findings = append(c.findings, f.id)
			out["chunk_id"], out["ordinal"] = c.ID, c.Ordinal
		}
		doc.Findings = append(doc.Findings, out)
		doc.view.findings = append(doc.view.findings, f)
	}

	high := map[string]bool{}
	highKnown := stored.HighPaths != nil
	if highKnown {
		for _, h := range *stored.HighPaths {
			if h.Repo == "" || h.Number <= 0 || h.Path == "" {
				highKnown = false
				continue
			}
			h.Repo = names.full(h.located)
			h.Path = path.Clean(h.Path)
			if _, reviewed := prAt[sets.Key(h.Repo, h.Number)]; !left[sets.Key(h.Repo, h.Number)] &&
				(!reviewed || len(chunksOf[fileKey(h.located, h.Path)]) == 0 && !oldPaths[fileKey(h.located, h.Path)] && doc.PRs[prAt[sets.Key(h.Repo, h.Number)]].ChunkError == nil) {
				highKnown = false // it should be on some chunk, and there is no telling which
				continue
			}
			high[fileKey(h.located, h.Path)] = true
		}
	}
	if !highKnown && chunksErr == nil {
		warn("the list of high-risk paths is missing or damaged: every review chunk is marked for a person")
	}
	scores, scorer := s.scores(dir, names, warn)
	unscored := 0
	for i := range doc.view.chunks {
		c, out := &doc.view.chunks[i], doc.Chunks[i]
		// A class this code doesn't know is read as review: doubt goes to a person.
		review := c.Class != chunk.ClassFold && c.Class != chunk.ClassExclude
		var why []string
		if c.damaged {
			why = append(why, "its stored chunk is damaged")
		}
		if len(c.findings) > 0 {
			why = append(why, "has "+plural(len(c.findings), "finding")+" on it ("+strings.Join(c.findings, ", ")+")")
		}
		sc, scored := scores[chunkKey(c.located, c.ID, c.Ordinal)]
		if scored {
			c.scores = sc.levels
		}
		if review {
			if doubt[""] || doubt[sets.Key(c.Repo, c.Number)] || doubt[fileKey(c.located, c.Chunk.Path)] {
				why = append(why, "a finding that couldn't be placed may be on it")
			}
			inHigh := high[fileKey(c.located, c.Chunk.Path)] || (c.OldPath != nil && high[fileKey(c.located, *c.OldPath)])
			switch {
			case inHigh:
				why = append(why, "in a high-risk path")
			case !highKnown:
				why = append(why, "high-risk paths unknown")
			}
			if !scored {
				why = append(why, "not scored")
				unscored++
			}
		}
		c.needs = len(why) > 0 || (review && sc.needs)
		if scored && sc.why != "" {
			why = append(why, sc.why)
		}
		c.why = strings.Join(why, "; ")
		if c.needs && c.why == "" {
			c.why = "the scorer asks for a person"
		}
		if c.needs {
			doc.PRs[prAt[sets.Key(c.Repo, c.Number)]].Lines.NeedsHuman += c.Added + c.Deleted
		}
		out["scores"] = nil
		if c.scores != nil {
			out["scores"] = c.scores
		}
		out["needs_human"], out["needs_human_why"] = c.needs, c.why
		out["finding_ids"] = append([]string{}, c.findings...)
	}
	if unscored > 0 {
		warn("%s without a valid score, marked for a person", plural(unscored, "review chunk"))
	}
	doc.Run = s.run(dir, scorer)
	sort.SliceStable(doc.PRs, func(i, j int) bool {
		a, b := strings.ToLower(doc.PRs[i].Repo), strings.ToLower(doc.PRs[j].Repo)
		return a < b || (a == b && doc.PRs[i].Number < doc.PRs[j].Number)
	})
	return doc, nil
}

// ForPR is the document cut down to one PR; ok is false when the review doesn't cover it. The overview and the merge
// order stay the set's.
func (d *Document) ForPR(repo string, number int) (*Document, bool) {
	key := sets.Key(repo, number)
	out := *d
	out.SetID = d.ID
	out.PRs, out.Findings, out.Chunks, out.view = []PR{}, []map[string]any{}, []map[string]any{}, view{}
	for _, p := range d.PRs {
		if sets.Key(p.Repo, p.Number) == key {
			out.PRs = append(out.PRs, p)
		}
	}
	// A finding about no PR of the review belongs to every view: nothing else would show it.
	known := map[string]bool{}
	for _, p := range d.PRs {
		known[sets.Key(p.Repo, p.Number)] = true
	}
	for i, f := range d.view.findings {
		if k := sets.Key(f.Repo, f.Number); k == key || !known[k] {
			out.Findings = append(out.Findings, d.Findings[i])
			out.view.findings = append(out.view.findings, f)
		}
	}
	for i, c := range d.view.chunks {
		if sets.Key(c.Repo, c.Number) == key {
			out.Chunks = append(out.Chunks, d.Chunks[i])
			out.view.chunks = append(out.view.chunks, c)
		}
	}
	return &out, len(out.PRs) > 0
}

// place is the chunk a finding sits on, -1 for none. Lines are the head file's. A declaration holds every line of its
// extent; other chunks hold only their hunks, since what lies between two hunks is unchanged code. In a deleted file
// the only lines are the old ones. A declaration deleted from a file that stays has no head lines, so it holds its hunks
// there. A finding sits on its file's only chunk when it has no line, or when the chunk has none (a rename or a mode
// change).
func place(f finding, chunks []chunkView, candidates []int) int {
	if len(candidates) == 1 {
		if c := chunks[candidates[0]]; f.Line <= 0 || (c.New == nil && c.Old == nil && len(c.Hunks) == 0) {
			return candidates[0]
		}
	}
	if f.Line <= 0 {
		return -1
	}
	deleted := true // nothing of the file is left at the head
	for _, i := range candidates {
		deleted = deleted && chunks[i].New == nil
		for _, h := range chunks[i].Hunks {
			deleted = deleted && h.NewLines == 0
		}
	}
	best, bestSpan := -1, 0
	consider := func(i, from, to int) {
		if f.Line >= from && f.Line <= to && (best < 0 || to-from < bestSpan) {
			best, bestSpan = i, to-from
		}
	}
	const extents, goneDeclarations, hunks = 0, 1, 2
	for _, pass := range []int{extents, goneDeclarations, hunks} {
		for _, i := range candidates {
			c := chunks[i]
			if (c.Kind == "hunks" || c.Kind == "file") != (pass == hunks) || (pass == goneDeclarations && c.New != nil) {
				continue
			}
			if pass == extents {
				if deleted && c.Old != nil {
					consider(i, c.Old[0], c.Old[1])
				} else if c.New != nil {
					consider(i, c.New[0], c.New[1])
				}
				continue
			}
			for _, h := range c.Hunks {
				if from, n := side(h, deleted); n > 0 {
					consider(i, from, from+n-1)
				}
			}
		}
		if best >= 0 {
			return best
		}
	}
	return -1
}

// side is a hunk's first line and line count, at the head or at the base.
func side(h chunk.HunkRange, base bool) (int, int) {
	if base {
		return h.OldStart, h.OldLines
	}
	return h.NewStart, h.NewLines
}

type score struct {
	levels map[string]string
	needs  bool
	why    string
}

// scores reads scores.json. A missing or damaged file, or a damaged entry, only loses scores: those chunks are then
// "not scored". Two entries for one chunk are no score at all, since nothing says which is right.
func (s *Store) scores(dir string, names namer, warn func(string, ...any)) (map[string]score, *string) {
	var file struct {
		ScorerModel json.RawMessage   `json:"scorer_model"`
		Scores      []json.RawMessage `json:"scores"`
	}
	if err := s.readJSON(path.Join(dir, "scores.json"), &file); err != nil {
		warn("the stored scores are missing or can't be read")
		return nil, nil
	}
	out, twice := map[string]score{}, map[string]bool{}
	bad := 0
	for _, raw := range file.Scores {
		var e struct {
			located
			ChunkID    string `json:"chunk_id"`
			Ordinal    *int   `json:"ordinal"`
			NeedsHuman *bool  `json:"needs_human"`
			Why        string `json:"why"`
		}
		var fields map[string]any
		if json.Unmarshal(raw, &e) != nil || json.Unmarshal(raw, &fields) != nil || e.ChunkID == "" || e.Ordinal == nil || e.NeedsHuman == nil {
			bad++
			continue
		}
		sc := score{levels: map[string]string{}, needs: *e.NeedsHuman, why: strings.TrimSpace(e.Why)}
		for _, a := range axes {
			if l, _ := fields[a].(string); levels[l] {
				sc.levels[a] = l
			}
		}
		if len(sc.levels) != len(axes) {
			bad++
			continue
		}
		e.Repo = names.full(e.located)
		k := chunkKey(e.located, e.ChunkID, *e.Ordinal)
		if _, ok := out[k]; ok {
			twice[k] = true
		}
		out[k] = sc
	}
	for k := range twice {
		delete(out, k)
		bad++
	}
	if bad > 0 {
		warn("%s damaged and ignored", plural(bad, "stored score"))
	}
	var model *string
	if json.Unmarshal(file.ScorerModel, &model) != nil {
		model = nil
	}
	return out, model
}

// run reads meta.json. Everything in it is for information, so whatever is missing is null. Seconds and costs may be
// one number, or one per pass: their "total" when there is one, else their sum. A model called "default" is whatever the
// runner's own default was, so the models it says were used stand in for it.
func (s *Store) run(dir string, scorer *string) Run {
	out := Run{ScorerModel: scorer}
	var m map[string]json.RawMessage
	if s.readJSON(path.Join(dir, "meta.json"), &m) != nil {
		return out
	}
	var models map[string]json.RawMessage
	json.Unmarshal(m["models"], &models)
	text := func(raws ...json.RawMessage) *string {
		for _, raw := range raws {
			var v string
			if json.Unmarshal(raw, &v) == nil && v != "" {
				return &v
			}
		}
		return nil
	}
	out.ReviewModel = text(m["review_model"], models["review"])
	var used []string
	if json.Unmarshal(m["review_models_used"], &used) == nil && len(used) > 0 && (out.ReviewModel == nil || *out.ReviewModel == "default") {
		all := strings.Join(used, ", ")
		out.ReviewModel = &all
	}
	if out.ScorerModel == nil {
		out.ScorerModel = text(m["scorer_model"], models["scorer"], models["score"], models["scores"])
	}
	out.Seconds = total(m["seconds"])
	out.CostUSD = total(m["cost_usd"])
	return out
}

func total(raw json.RawMessage) *float64 {
	var one *float64
	if json.Unmarshal(raw, &one) == nil {
		return one
	}
	var passes map[string]*float64
	if json.Unmarshal(raw, &passes) != nil || len(passes) == 0 {
		return nil
	}
	if t := passes["total"]; t != nil {
		return t
	}
	sum := 0.0
	for _, v := range passes {
		if v != nil {
			sum += *v
		}
	}
	return &sum
}

// namer turns the repo a stored file names into "owner/name": the reviewer writes repos without their owner. Both maps
// go from "name#12" to "owner/name", "" when two owners share it.
type namer struct{ stored, open map[string]string }

func (n namer) add(to map[string]string, at located) {
	if !strings.Contains(at.Repo, "/") {
		return
	}
	k := sets.Key(at.Repo[strings.IndexByte(at.Repo, '/')+1:], at.Number)
	if old, ok := to[k]; ok && !strings.EqualFold(old, at.Repo) {
		to[k] = ""
		return
	}
	to[k] = at.Repo
}

func (n namer) full(at located) string {
	if strings.Contains(at.Repo, "/") {
		return at.Repo
	}
	k := sets.Key(at.Repo, at.Number)
	full, ok := n.stored[k]
	if !ok {
		full = n.open[k]
	}
	if full == "" {
		return at.Repo
	}
	return full
}

func fileKey(at located, file string) string { return sets.Key(at.Repo, at.Number) + "\x00" + file }

func chunkKey(at located, id string, ordinal int) string {
	return fmt.Sprintf("%s\x00%s\x00%d", sets.Key(at.Repo, at.Number), id, ordinal)
}

// list is a stored array, or an empty one when it is missing or something else.
func list(raw json.RawMessage) json.RawMessage {
	var v []json.RawMessage
	if json.Unmarshal(raw, &v) != nil || v == nil {
		return json.RawMessage("[]")
	}
	return raw
}

func plural(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}
