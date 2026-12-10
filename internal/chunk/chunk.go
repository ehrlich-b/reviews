// Package chunk splits one pull request head's diff into chunks a reviewer must read, may skim, or need not read,
// each with a reason. It is pure: a unified diff and two file readers in, a document out. No network, no database,
// and no code text in what it returns.
package chunk

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"go/scanner"
	"strings"
	"time"
)

// Version changes whenever the same input could give different chunks.
const Version = "2"

// DiffSource names the diff the chunks are computed from: git diff from the merge base to the head.
const DiffSource = "git merge-base"

const (
	ClassReview  = "review"
	ClassFold    = "fold"
	ClassExclude = "exclude"
)

// ErrNotFound is what a Reader returns for a path that doesn't exist on its side.
var ErrNotFound = errors.New("file not found")

// Reader reads one side of the diff (base or head).
type Reader interface {
	ReadFile(path string) ([]byte, error)
}

// Files is a Reader over a map of path to content.
type Files map[string]string

func (f Files) ReadFile(path string) ([]byte, error) {
	s, ok := f[path]
	if !ok {
		return nil, ErrNotFound
	}
	return []byte(s), nil
}

// HunkRange is one diff hunk's header.
type HunkRange struct {
	OldStart int `json:"old_start"`
	OldLines int `json:"old_lines"`
	NewStart int `json:"new_start"`
	NewLines int `json:"new_lines"`
}

// Chunk is one unit of review: a Go declaration, a Go file's lines outside every declaration, a group of hunks
// with the same header context, or a rename, mode change, binary or empty file with no lines.
//
// Symbol is a Go declaration's name (an identifier) and null for every other kind. A hunk group's header context
// is a source line, so it is never stored: it only feeds the chunk's id, which stays stable across heads.
type Chunk struct {
	ID          string      `json:"id"`
	Ordinal     int         `json:"ordinal"`
	ContentHash string      `json:"content_hash"`
	Path        string      `json:"path"`
	OldPath     *string     `json:"old_path"`
	Lang        *string     `json:"lang"`
	Kind        string      `json:"kind"`
	Symbol      *string     `json:"symbol"`
	New         *[2]int     `json:"new"`
	Old         *[2]int     `json:"old"`
	Hunks       []HunkRange `json:"hunks"`
	Added       int         `json:"added"`
	Deleted     int         `json:"deleted"`
	Class       string      `json:"class"`
	Reason      string      `json:"reason"`
}

// Totals counts changed lines and chunks by class.
type Totals struct {
	Lines struct {
		Changed int `json:"changed"`
		Review  int `json:"review"`
		Fold    int `json:"fold"`
		Exclude int `json:"exclude"`
	} `json:"lines"`
	Chunks struct {
		Review  int `json:"review"`
		Fold    int `json:"fold"`
		Exclude int `json:"exclude"`
	} `json:"chunks"`
}

// Document is what the chunker stores and serves for one PR head.
type Document struct {
	ChunkerVersion string  `json:"chunker_version"`
	Repo           string  `json:"repo"`
	Number         int     `json:"number"`
	BaseSHA        string  `json:"base_sha"`
	HeadSHA        string  `json:"head_sha"`
	DiffSource     string  `json:"diff_source"`
	ComputedAt     string  `json:"computed_at"`
	Totals         Totals  `json:"totals"`
	Chunks         []Chunk `json:"chunks"`
	Error          *string `json:"error"`
}

// Input is one PR head to chunk.
type Input struct {
	Repo    string // owner/name
	Number  int
	BaseSHA string // the merge base
	HeadSHA string
	Diff    string // git diff BaseSHA HeadSHA
	Base    Reader
	Head    Reader
	// ExpectedLines, when set, is the diff's additions plus deletions counted another way (git diff --numstat,
	// binary files left out). The document is an error unless the diff and the chunks both agree with it.
	ExpectedLines *int
	Now           time.Time
}

// Build chunks one PR head. It never fails: a chunking failure is a document with no chunks and Error set.
func Build(in Input) Document {
	doc := Document{
		ChunkerVersion: Version, Repo: in.Repo, Number: in.Number, BaseSHA: in.BaseSHA, HeadSHA: in.HeadSHA,
		DiffSource: DiffSource, ComputedAt: in.Now.UTC().Format(time.RFC3339), Chunks: []Chunk{},
	}
	chunks, err := chop(in)
	if err != nil {
		msg := err.Error()
		doc.Error = &msg
		return doc
	}
	doc.Chunks = chunks
	doc.Totals = totals(chunks)
	return doc
}

// piece is a chunk being built, with what the PR-wide test rule needs.
type piece struct {
	Chunk
	classReason string // the file rule's reason
	note        string // added to the reason (the Go parse fallback)
	test        bool   // the file matched a test rule
	noBase      bool   // nothing of this chunk exists on base: a new Go declaration, or any chunk of a new file
}

func chop(in Input) ([]Chunk, error) {
	if rulesErr != nil {
		return nil, rulesErr
	}
	if in.Base == nil || in.Head == nil {
		return nil, fmt.Errorf("no file readers")
	}
	files, err := parseDiff(in.Diff)
	if err != nil {
		return nil, fmt.Errorf("parse diff: %w", err)
	}
	var pieces []*piece
	diffLines := 0
	for _, f := range files {
		if !f.Binary {
			a, d := f.changed()
			diffLines += a + d
		}
		ps, err := chopFile(f, in.Base, in.Head)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", f.path(), err)
		}
		pieces = append(pieces, ps...)
	}
	applyTestRule(pieces)

	// The invariant: every changed line is in exactly one chunk. Nothing else catches dropped lines.
	got := 0
	for _, p := range pieces {
		got += p.Added + p.Deleted
	}
	if got != diffLines {
		return nil, fmt.Errorf("line accounting mismatch: the chunks hold %d changed lines, the diff has %d", got, diffLines)
	}
	if in.ExpectedLines != nil && *in.ExpectedLines != diffLines {
		return nil, fmt.Errorf("line accounting mismatch: the diff has %d changed lines, git diff --numstat counts %d",
			diffLines, *in.ExpectedLines)
	}

	out := make([]Chunk, len(pieces))
	count := map[string]int{}
	for _, p := range pieces {
		count[p.ID]++
	}
	next := map[string]int{}
	for i, p := range pieces {
		c := p.Chunk
		c.Reason = p.classReason
		if p.note != "" {
			c.Reason += "; " + p.note
		}
		if count[c.ID] > 1 {
			next[c.ID]++
			c.Ordinal = next[c.ID]
		}
		if c.Hunks == nil {
			c.Hunks = []HunkRange{}
		}
		out[i] = c
	}
	return out, nil
}

// applyTestRule settles the chunks of test files. A test chunk folds only when it has no base side (a Go
// declaration that doesn't exist on base, or any chunk of a file that is new as a whole) and the PR has at least one
// review-class code chunk. Any change to existing test code is review: an added t.Skip(), early return or build
// constraint in an existing test changes what it checks, though it deletes nothing.
func applyTestRule(pieces []*piece) {
	reviewCode := false
	for _, p := range pieces {
		if p.Class == ClassReview && !p.test && p.Added+p.Deleted > 0 {
			reviewCode = true
			break
		}
	}
	for _, p := range pieces {
		if !p.test {
			continue
		}
		switch {
		case !p.noBase:
			p.Class, p.classReason = ClassReview, "change to existing test code"
		case !reviewCode:
			p.Class, p.classReason = ClassReview, "test change in a PR with no review-class code"
		default:
			p.Class, p.classReason = ClassFold, "new test code"
		}
	}
}

func chopFile(f *fileDiff, baseR, headR Reader) ([]*piece, error) {
	p := f.path()
	var base, head []byte
	var err error
	if f.Submodule {
		// Nothing to read: the hunks are the submodule's commit ids, chunked as they are.
	} else if f.Status != 'A' {
		if base, err = baseR.ReadFile(f.OldPath); err != nil {
			return nil, fmt.Errorf("read base %s: %w", f.OldPath, err)
		}
	}
	if f.Status != 'D' && !f.Submodule {
		if head, err = headR.ReadFile(f.NewPath); err != nil {
			return nil, fmt.Errorf("read head %s: %w", f.NewPath, err)
		}
	}
	facts := fileFacts{Path: p, Binary: f.Binary}
	if !f.Binary {
		// The base header excludes a file only while the head keeps it (or the file is deleted): a PR that strips
		// the header and edits the file by hand is review.
		onBase := f.Status != 'A' && isGenerated(base)
		facts.BaseGenerated = onBase && (f.Status == 'D' || isGenerated(head))
		facts.HeaderRemoved = onBase && f.Status != 'D' && !isGenerated(head)
		facts.NewGenerated = f.Status == 'A' && isGenerated(head)
	}
	class, reason, test := classify(facts)
	var oldPath *string
	if (f.Status == 'R' || f.Status == 'C') && f.OldPath != f.NewPath {
		oldPath = strptr(f.OldPath)
	}
	lang := langOf(p)
	whole := contentHash(string(base), string(head))
	newFile := f.Status == 'A'
	mk := func(kind string, symbol *string) *piece {
		return &piece{Chunk: Chunk{Path: p, OldPath: oldPath, Lang: lang, Kind: kind, Symbol: symbol}, noBase: newFile}
	}

	var out []*piece
	// A rename and a mode change are each a review chunk of no lines: a move or a new +x can matter by itself.
	if oldPath != nil {
		verb := "renamed"
		if f.Status == 'C' {
			verb = "copied"
		}
		c := mk("rename", nil)
		c.ID, c.ContentHash, c.Class, c.classReason = idOf(p, "rename"), whole, ClassReview, verb+" "+f.OldPath+" → "+f.NewPath
		out = append(out, c)
	}
	if f.OldMode != "" && f.NewMode != "" && f.OldMode != f.NewMode {
		c := mk("mode", nil)
		c.ID, c.ContentHash, c.Class, c.classReason = idOf(p, "mode"), whole, ClassReview, "mode "+f.OldMode+" → "+f.NewMode
		out = append(out, c)
	}
	switch {
	case f.Binary:
		c := mk("file", nil)
		c.ID, c.ContentHash, c.Class, c.classReason, c.test = idOf(p, "file"), whole, class, reason, test
		if reason != "binary" {
			c.note = "binary"
		}
		return append(out, c), nil
	case len(f.Hunks) == 0:
		if f.Status == 'A' || f.Status == 'D' {
			c := mk("file", nil)
			c.ID, c.ContentHash, c.Class, c.classReason, c.test = idOf(p, "file"), whole, class, reason, test
			c.note = map[byte]string{'A': "empty file added", 'D': "empty file deleted"}[f.Status]
			out = append(out, c)
		}
		return out, nil
	}

	var ps []*piece
	if strings.HasSuffix(p, ".go") && !f.Submodule {
		ps, err = goPieces(f, base, head) // sets noBase per declaration
		if err != nil {
			var pe *parseError
			if !errors.As(err, &pe) {
				return nil, err
			}
			ps = hunkPieces(f, base, head)
			for _, c := range ps {
				c.note = pe.Error() + "; chunked by hunks"
				c.noBase = newFile
			}
		}
	} else {
		ps = hunkPieces(f, base, head)
		for _, c := range ps {
			c.noBase = newFile
		}
		if f.Submodule {
			for _, c := range ps {
				c.note = "submodule"
			}
		}
	}
	for _, c := range ps {
		c.Path, c.OldPath, c.Lang = p, oldPath, lang
		c.Class, c.classReason, c.test = class, reason, test
	}
	return append(out, ps...), nil
}

// parseError is a Go file the parser can't read: the file is chunked by hunks instead.
type parseError struct {
	side string
	err  error
}

// Error gives the position and the parser's message without the source text it quotes.
func (e *parseError) Error() string {
	msg := e.err.Error()
	var list scanner.ErrorList
	if errors.As(e.err, &list) && len(list) > 0 {
		msg = fmt.Sprintf("line %d: %s", list[0].Pos.Line, list[0].Msg)
	}
	if i := strings.Index(msg, ", found"); i >= 0 {
		msg = msg[:i]
	}
	return "go parse error on " + e.side + ": " + msg
}

// goPieces chunks a Go file by top-level declaration: added lines by the head's declarations, deleted lines by the
// base's. Changed lines outside every declaration form one file chunk.
func goPieces(f *fileDiff, base, head []byte) ([]*piece, error) {
	var bd, hd []goDecl
	var err error
	if f.Status != 'A' {
		if bd, err = goDecls(base); err != nil {
			return nil, &parseError{side: "base", err: err}
		}
	}
	if f.Status != 'D' {
		if hd, err = goDecls(head); err != nil {
			return nil, &parseError{side: "head", err: err}
		}
	}
	baseLines, headLines := splitLines(base), splitLines(head)
	bIdx, hIdx := declIndex(bd, len(baseLines)), declIndex(hd, len(headLines))
	bByKey, hByKey := map[string]*goDecl{}, map[string]*goDecl{}
	for i := range bd {
		bByKey[bd[i].key()] = &bd[i]
	}
	for i := range hd {
		hByKey[hd[i].key()] = &hd[i]
	}

	const fileKey = "\x00file"
	byKey := map[string]*piece{}
	var order []string
	lastHunk := map[string]int{}
	for hi, h := range f.Hunks {
		for _, l := range h.Lines {
			key := fileKey
			switch l.Op {
			case '-':
				if l.Old < 1 || l.Old > len(baseLines) {
					return nil, fmt.Errorf("deleted line %d is past the base file's %d lines", l.Old, len(baseLines))
				}
				if i := bIdx[l.Old]; i >= 0 {
					key = bd[i].key()
				}
			case '+':
				if l.New < 1 || l.New > len(headLines) {
					return nil, fmt.Errorf("added line %d is past the head file's %d lines", l.New, len(headLines))
				}
				if i := hIdx[l.New]; i >= 0 {
					key = hd[i].key()
				}
			default:
				continue
			}
			p := byKey[key]
			if p == nil {
				p = &piece{}
				byKey[key] = p
				order = append(order, key)
				lastHunk[key] = -1
			}
			if l.Op == '-' {
				p.Deleted++
			} else {
				p.Added++
			}
			if lastHunk[key] != hi {
				lastHunk[key] = hi
				p.Hunks = append(p.Hunks, hunkRange(h))
			}
		}
	}

	path := f.path()
	var out []*piece
	for _, key := range order {
		p := byKey[key]
		if key == fileKey {
			p.Kind = "file"
			p.ID = idOf(path, "file")
			p.noBase = f.Status == 'A' // package clause and imports exist on base unless the file is new
			p.ContentHash = contentHash(outsideDecls(baseLines, bIdx), outsideDecls(headLines, hIdx))
			out = append(out, p)
			continue
		}
		b, h := bByKey[key], hByKey[key]
		d := h
		if d == nil {
			d = b
		}
		p.Kind, p.Symbol = d.Kind, strptr(d.Symbol)
		p.ID = idOf(path, d.Kind, d.Symbol)
		// A new TestMain or init changes how every test in the package runs, so it never counts as new test code.
		p.noBase = b == nil && !(d.Kind == "func" && (d.Symbol == "TestMain" || d.Symbol == "init"))
		var bText, hText string
		if b != nil {
			p.Old = &[2]int{b.Start, b.End}
			bText = span(baseLines, b.Start, b.End)
		}
		if h != nil {
			p.New = &[2]int{h.Start, h.End}
			hText = span(headLines, h.Start, h.End)
		}
		p.ContentHash = contentHash(bText, hText)
		out = append(out, p)
	}
	return out, nil
}

// hunkPieces groups a file's hunks by the context git writes after the hunk header (the enclosing function or
// heading by git's rules for the file type): one chunk per distinct context; a hunk without context stands alone.
// The context is a source line, so it goes into the id only and the chunk's symbol stays null.
func hunkPieces(f *fileDiff, base, head []byte) []*piece {
	baseLines, headLines := splitLines(base), splitLines(head)
	byCtx := map[string]*piece{}
	type sides struct{ b, h []string }
	text := map[*piece]*sides{}
	var out []*piece
	for _, h := range f.Hunks {
		var p *piece
		if h.Context != "" {
			p = byCtx[h.Context]
		}
		if p == nil {
			p = &piece{Chunk: Chunk{Kind: "hunks", ID: idOf(f.path(), h.Context)}}
			if h.Context != "" {
				byCtx[h.Context] = p
			}
			text[p] = &sides{}
			out = append(out, p)
		}
		for _, l := range h.Lines {
			switch l.Op {
			case '+':
				p.Added++
			case '-':
				p.Deleted++
			}
		}
		p.Hunks = append(p.Hunks, hunkRange(h))
		if h.OldLines > 0 {
			p.Old = widen(p.Old, h.OldStart, h.OldStart+h.OldLines-1)
			text[p].b = append(text[p].b, span(baseLines, h.OldStart, h.OldStart+h.OldLines-1))
		}
		if h.NewLines > 0 {
			p.New = widen(p.New, h.NewStart, h.NewStart+h.NewLines-1)
			text[p].h = append(text[p].h, span(headLines, h.NewStart, h.NewStart+h.NewLines-1))
		}
	}
	for _, p := range out {
		p.ContentHash = contentHash(strings.Join(text[p].b, "\n"), strings.Join(text[p].h, "\n"))
	}
	return out
}

func widen(r *[2]int, start, end int) *[2]int {
	if r == nil {
		return &[2]int{start, end}
	}
	return &[2]int{min(r[0], start), max(r[1], end)}
}

func hunkRange(h hunk) HunkRange {
	return HunkRange{OldStart: h.OldStart, OldLines: h.OldLines, NewStart: h.NewStart, NewLines: h.NewLines}
}

func totals(chunks []Chunk) Totals {
	var t Totals
	for _, c := range chunks {
		n := c.Added + c.Deleted
		t.Lines.Changed += n
		switch c.Class {
		case ClassReview:
			t.Lines.Review += n
			t.Chunks.Review++
		case ClassFold:
			t.Lines.Fold += n
			t.Chunks.Fold++
		case ClassExclude:
			t.Lines.Exclude += n
			t.Chunks.Exclude++
		}
	}
	return t
}

// idOf hashes the parts with NUL between them.
func idOf(parts ...string) string {
	h := sha1.Sum([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(h[:])
}

// contentHash covers the span's text on both sides, so a change anywhere in it (a rebase included) changes it.
func contentHash(base, head string) string {
	h := sha1.Sum([]byte(base + "\x00" + head))
	return hex.EncodeToString(h[:])
}

func splitLines(b []byte) []string {
	if len(b) == 0 {
		return nil
	}
	lines := strings.Split(string(b), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// span is lines start..end (1-based, inclusive), clipped to the file.
func span(lines []string, start, end int) string {
	start = max(start, 1)
	end = min(end, len(lines))
	if start > end {
		return ""
	}
	return strings.Join(lines[start-1:end], "\n")
}

// outsideDecls is the text of every line in no declaration: the package clause, imports and loose comments.
func outsideDecls(lines []string, idx []int) string {
	var b strings.Builder
	for i, l := range lines {
		if idx[i+1] < 0 {
			b.WriteString(l)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

var langs = map[string]string{
	".go": "go", ".ts": "typescript", ".tsx": "typescript", ".js": "javascript", ".jsx": "javascript",
	".mjs": "javascript", ".cjs": "javascript", ".py": "python", ".pyi": "python", ".sh": "shell", ".bash": "shell",
	".yml": "yaml", ".yaml": "yaml", ".json": "json", ".md": "markdown", ".mdx": "markdown", ".sql": "sql",
	".tf": "terraform", ".hcl": "hcl", ".j2": "jinja", ".proto": "protobuf", ".rs": "rust", ".rb": "ruby",
	".css": "css", ".scss": "scss", ".html": "html", ".toml": "toml", ".ps1": "powershell", ".c": "c", ".h": "c",
	".java": "java", ".kt": "kotlin", ".swift": "swift", ".cs": "csharp", ".vue": "vue", ".xml": "xml",
}

func langOf(path string) *string {
	base := path[strings.LastIndex(path, "/")+1:]
	if base == "Makefile" {
		return strptr("make")
	}
	if base == "Dockerfile" || strings.HasPrefix(base, "Dockerfile.") {
		return strptr("dockerfile")
	}
	if i := strings.LastIndex(base, "."); i > 0 {
		if l, ok := langs[strings.ToLower(base[i:])]; ok {
			return strptr(l)
		}
	}
	return nil
}

func strptr(s string) *string { return &s }
