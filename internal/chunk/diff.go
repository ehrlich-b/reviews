package chunk

import (
	"fmt"
	"strconv"
	"strings"
)

// fileDiff is one file of a git unified diff.
type fileDiff struct {
	OldPath, NewPath string // "" on the side that doesn't exist
	Status           byte   // 'A' added, 'D' deleted, 'M' modified, 'R' renamed, 'C' copied
	OldMode, NewMode string
	Binary           bool
	Submodule        bool // a gitlink (mode 160000): its "lines" are commit ids, and it has no file to read
	Hunks            []hunk
}

type hunk struct {
	OldStart, OldLines, NewStart, NewLines int
	Context                                string // the text after the second @@, trimmed
	Lines                                  []diffLine
}

// diffLine is one line of a hunk. Old and New are its line numbers on each side, 0 where it has none.
type diffLine struct {
	Op       byte // '+', '-' or ' '
	Old, New int
}

// path is the file's path at head, or at base for a deleted file.
func (f *fileDiff) path() string {
	if f.Status == 'D' {
		return f.OldPath
	}
	return f.NewPath
}

// changed counts the file's added and deleted lines.
func (f *fileDiff) changed() (added, deleted int) {
	for _, h := range f.Hunks {
		for _, l := range h.Lines {
			switch l.Op {
			case '+':
				added++
			case '-':
				deleted++
			}
		}
	}
	return added, deleted
}

// parseDiff reads the output of git diff (any prefix-free or a/ b/ prefixed form git writes by default).
func parseDiff(text string) ([]*fileDiff, error) {
	lines := strings.Split(text, "\n")
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	var files []*fileDiff
	var cur *fileDiff
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		switch {
		case strings.HasPrefix(line, "diff --git "):
			old, nw, err := gitHeaderPaths(strings.TrimPrefix(line, "diff --git "))
			if err != nil {
				return nil, fmt.Errorf("diff line %d: %w", i+1, err)
			}
			cur = &fileDiff{OldPath: old, NewPath: nw, Status: 'M'}
			files = append(files, cur)
		case cur == nil:
			// Anything before the first file header (a commit message, a blank line) is not part of the diff.
			continue
		case strings.HasPrefix(line, "@@ "):
			h, err := parseHunkHeader(line)
			if err != nil {
				return nil, fmt.Errorf("diff line %d: %w", i+1, err)
			}
			next, err := readHunk(lines, i+1, &h)
			if err != nil {
				return nil, fmt.Errorf("diff line %d: %s: %w", i+1, cur.path(), err)
			}
			cur.Hunks = append(cur.Hunks, h)
			i = next - 1
		case strings.HasPrefix(line, "old mode "):
			cur.OldMode = strings.TrimPrefix(line, "old mode ")
			cur.Submodule = cur.Submodule || cur.OldMode == "160000"
		case strings.HasPrefix(line, "new mode "):
			cur.NewMode = strings.TrimPrefix(line, "new mode ")
			cur.Submodule = cur.Submodule || cur.NewMode == "160000"
		case strings.HasPrefix(line, "deleted file mode "):
			cur.Status, cur.OldMode, cur.NewPath = 'D', strings.TrimPrefix(line, "deleted file mode "), ""
			cur.Submodule = cur.OldMode == "160000"
		case strings.HasPrefix(line, "new file mode "):
			cur.Status, cur.NewMode, cur.OldPath = 'A', strings.TrimPrefix(line, "new file mode "), ""
			cur.Submodule = cur.NewMode == "160000"
		case strings.HasPrefix(line, "rename from "), strings.HasPrefix(line, "copy from "):
			p, err := unquote(line[strings.Index(line, " from ")+6:])
			if err != nil {
				return nil, fmt.Errorf("diff line %d: %w", i+1, err)
			}
			cur.OldPath = p
			cur.Status = 'R'
			if strings.HasPrefix(line, "copy") {
				cur.Status = 'C'
			}
		case strings.HasPrefix(line, "rename to "), strings.HasPrefix(line, "copy to "):
			p, err := unquote(line[strings.Index(line, " to ")+4:])
			if err != nil {
				return nil, fmt.Errorf("diff line %d: %w", i+1, err)
			}
			cur.NewPath = p
		case strings.HasPrefix(line, "Binary files "):
			cur.Binary = true
		case line == "GIT binary patch":
			cur.Binary = true
			// Skip the patch body up to the next file.
			for i+1 < len(lines) && !strings.HasPrefix(lines[i+1], "diff --git ") {
				i++
			}
		case strings.HasPrefix(line, "--- "):
			p, err := sidePath(strings.TrimPrefix(line, "--- "), "a/")
			if err != nil {
				return nil, fmt.Errorf("diff line %d: %w", i+1, err)
			}
			if p == "" {
				cur.Status, cur.OldPath = 'A', ""
			} else {
				cur.OldPath = p
			}
		case strings.HasPrefix(line, "+++ "):
			p, err := sidePath(strings.TrimPrefix(line, "+++ "), "b/")
			if err != nil {
				return nil, fmt.Errorf("diff line %d: %w", i+1, err)
			}
			if p == "" {
				cur.Status, cur.NewPath = 'D', ""
			} else {
				cur.NewPath = p
			}
		case strings.HasPrefix(line, "index "):
			// "index a..b 100644": the mode is unchanged and needs no chunk; 160000 is a submodule.
			if f := strings.Fields(line); len(f) == 3 && f[2] == "160000" {
				cur.Submodule = true
			}
		default:
			// similarity index, dissimilarity index and anything git adds later carry nothing the chunker uses.
		}
	}
	for _, f := range files {
		if f.path() == "" {
			return nil, fmt.Errorf("diff: a file with no path")
		}
	}
	return files, nil
}

// readHunk reads h's lines from lines[start:] and returns the index after the hunk.
func readHunk(lines []string, start int, h *hunk) (int, error) {
	oldLeft, newLeft := h.OldLines, h.NewLines
	oldNo, newNo := h.OldStart, h.NewStart
	i := start
	for oldLeft > 0 || newLeft > 0 {
		if i >= len(lines) {
			return i, fmt.Errorf("hunk @@ -%d,%d +%d,%d @@ ends early", h.OldStart, h.OldLines, h.NewStart, h.NewLines)
		}
		line := lines[i]
		i++
		op := byte(' ')
		if line != "" {
			op = line[0]
		}
		switch op {
		case ' ':
			if oldLeft == 0 || newLeft == 0 {
				return i, fmt.Errorf("hunk has more context lines than its header says")
			}
			h.Lines = append(h.Lines, diffLine{Op: ' ', Old: oldNo, New: newNo})
			oldNo++
			newNo++
			oldLeft--
			newLeft--
		case '-':
			if oldLeft == 0 {
				return i, fmt.Errorf("hunk has more deleted lines than its header says")
			}
			h.Lines = append(h.Lines, diffLine{Op: '-', Old: oldNo})
			oldNo++
			oldLeft--
		case '+':
			if newLeft == 0 {
				return i, fmt.Errorf("hunk has more added lines than its header says")
			}
			h.Lines = append(h.Lines, diffLine{Op: '+', New: newNo})
			newNo++
			newLeft--
		case '\\':
			// "\ No newline at end of file"
		default:
			return i, fmt.Errorf("unexpected line in hunk (starts with %q)", string(op))
		}
	}
	for i < len(lines) && strings.HasPrefix(lines[i], `\`) {
		i++
	}
	return i, nil
}

// parseHunkHeader reads "@@ -a,b +c,d @@ context".
func parseHunkHeader(line string) (hunk, error) {
	var h hunk
	rest := strings.TrimPrefix(line, "@@ ")
	end := strings.Index(rest, " @@")
	if end < 0 {
		return h, fmt.Errorf("bad hunk header")
	}
	ranges := strings.Fields(rest[:end])
	if len(ranges) != 2 || !strings.HasPrefix(ranges[0], "-") || !strings.HasPrefix(ranges[1], "+") {
		return h, fmt.Errorf("bad hunk header ranges")
	}
	var err error
	if h.OldStart, h.OldLines, err = parseRange(ranges[0][1:]); err != nil {
		return h, err
	}
	if h.NewStart, h.NewLines, err = parseRange(ranges[1][1:]); err != nil {
		return h, err
	}
	h.Context = strings.TrimSpace(rest[end+3:])
	return h, nil
}

func parseRange(s string) (start, n int, err error) {
	a, b, found := strings.Cut(s, ",")
	if start, err = strconv.Atoi(a); err != nil {
		return 0, 0, fmt.Errorf("bad hunk range %q", s)
	}
	n = 1
	if found {
		if n, err = strconv.Atoi(b); err != nil {
			return 0, 0, fmt.Errorf("bad hunk range %q", s)
		}
	}
	if start < 0 || n < 0 {
		return 0, 0, fmt.Errorf("bad hunk range %q", s)
	}
	return start, n, nil
}

// sidePath reads the path of a ---/+++ line: "" for /dev/null, else without its a/ or b/ prefix.
func sidePath(s, prefix string) (string, error) {
	s = strings.TrimRight(s, "\t")
	if s == "/dev/null" {
		return "", nil
	}
	p, err := unquote(s)
	if err != nil {
		return "", err
	}
	return strings.TrimPrefix(p, prefix), nil
}

// gitHeaderPaths reads "a/OLD b/NEW" from a diff --git line. Unquoted paths may hold spaces, so an unquoted pair is
// split where both halves name the same path; a pair that differs (a rename) is settled by the rename lines.
func gitHeaderPaths(s string) (string, string, error) {
	if strings.HasPrefix(s, `"`) {
		end := closingQuote(s)
		if end < 0 {
			return "", "", fmt.Errorf("bad quoted path")
		}
		old, err := unquote(s[:end+1])
		if err != nil {
			return "", "", err
		}
		nw, err := unquote(strings.TrimPrefix(s[end+1:], " "))
		if err != nil {
			return "", "", err
		}
		return strings.TrimPrefix(old, "a/"), strings.TrimPrefix(nw, "b/"), nil
	}
	if strings.HasSuffix(s, `"`) {
		at := strings.LastIndex(s, ` "`)
		if at < 0 {
			return "", "", fmt.Errorf("bad quoted path")
		}
		nw, err := unquote(s[at+1:])
		if err != nil {
			return "", "", err
		}
		return strings.TrimPrefix(s[:at], "a/"), strings.TrimPrefix(nw, "b/"), nil
	}
	if n := len(s); n%2 == 1 {
		half := (n - 1) / 2
		if s[half] == ' ' && strings.TrimPrefix(s[:half], "a/") == strings.TrimPrefix(s[half+1:], "b/") {
			return strings.TrimPrefix(s[:half], "a/"), strings.TrimPrefix(s[half+1:], "b/"), nil
		}
	}
	// Different paths: take the last " b/" as the split; the rename lines or ---/+++ lines correct it.
	if at := strings.LastIndex(s, " b/"); at >= 0 {
		return strings.TrimPrefix(s[:at], "a/"), s[at+3:], nil
	}
	return "", "", fmt.Errorf("cannot read the paths of a diff --git line")
}

func closingQuote(s string) int {
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '"':
			return i
		}
	}
	return -1
}

// unquote undoes git's C-style path quoting; an unquoted path is returned as it is.
func unquote(s string) (string, error) {
	if len(s) < 2 || s[0] != '"' || s[len(s)-1] != '"' {
		return s, nil
	}
	s = s[1 : len(s)-1]
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != '\\' {
			b.WriteByte(c)
			continue
		}
		i++
		if i >= len(s) {
			return "", fmt.Errorf("bad quoted path")
		}
		switch s[i] {
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case 'a':
			b.WriteByte('\a')
		case 'b':
			b.WriteByte('\b')
		case 'f':
			b.WriteByte('\f')
		case 'r':
			b.WriteByte('\r')
		case 'v':
			b.WriteByte('\v')
		case '"', '\\':
			b.WriteByte(s[i])
		default:
			if i+3 > len(s) {
				return "", fmt.Errorf("bad quoted path")
			}
			v, err := strconv.ParseUint(s[i:i+3], 8, 8)
			if err != nil {
				return "", fmt.Errorf("bad quoted path")
			}
			b.WriteByte(byte(v))
			i += 2
		}
	}
	return b.String(), nil
}
