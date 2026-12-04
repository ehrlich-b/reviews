package server

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRiskTiers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "last-run.json")
	write := func(body string) {
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"prs":[{"repo":"catalog","github":2256,"tier":"high"},{"repo":"cms","github":1844,"tier":"standard-self"},
		{"repo":"connect","github":2148,"tier":null},{"repo":"bolt","github":null,"gitea":11,"tier":"low"}]}`)
	r := &riskTiers{path: path}
	for _, c := range []struct {
		repo string
		n    int
		want string
	}{{"acme/catalog", 2256, "high"}, {"acme/cms", 1844, "standard"}, {"acme/connect", 2148, ""}, {"acme/bolt", 11, ""}} {
		if got := r.tier(c.repo, c.n); got != c.want {
			t.Errorf("%s#%d = %q, want %q", c.repo, c.n, got, c.want)
		}
	}
	if (&riskTiers{}).tier("acme/catalog", 2256) != "" {
		t.Error("no path should hide every badge")
	}
}
