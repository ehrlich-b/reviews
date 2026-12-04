package nag

import (
	"bufio"
	"fmt"
	"io"
	"strings"
	"time"
)

// Posted is the #reviews gate: the PRs someone asked to have reviewed in the review channel, each with when it
// was first posted there. Only a PR posted at or after Since is planned.
type Posted struct {
	Since time.Time
	At    map[string]time.Time // "owner/repo#123" -> first posted
}

// Allows reports whether the PR keyed "owner/repo#123" was posted at or after Since. Keys compare in lower case,
// as GitHub's names do.
func (p Posted) Allows(key string) bool {
	at, ok := p.At[strings.ToLower(key)]
	return ok && !at.Before(p.Since)
}

// ParsePosted reads one PR per line, "owner/repo#123 2026-11-12T14:05:00Z", the time when it was first posted.
// Blank lines and lines starting with # are skipped; a PR listed twice keeps its earliest time.
func ParsePosted(r io.Reader) (map[string]time.Time, error) {
	out := map[string]time.Time{}
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 2 || !strings.Contains(f[0], "/") || !strings.Contains(f[0], "#") {
			return nil, fmt.Errorf("posted line %d: want \"owner/repo#123 RFC3339-time\", got %q", n, line)
		}
		at, err := time.Parse(time.RFC3339, f[1])
		if err != nil {
			return nil, fmt.Errorf("posted line %d: %w", n, err)
		}
		key := strings.ToLower(f[0])
		if old, ok := out[key]; !ok || at.Before(old) {
			out[key] = at
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("posted: %w", err)
	}
	return out, nil
}
