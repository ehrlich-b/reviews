package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// A malformed NAG_HOLIDAYS refuses to start: the process reading the site settings exits non-zero
// and says why; a well-formed list starts.
func TestMalformedHolidaysRefuseToStart(t *testing.T) {
	if os.Getenv("REVIEWS_TEST_SITE_IDENTITY") == "1" {
		siteIdentity()
		os.Exit(0)
	}
	start := func(v string) (string, error) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestMalformedHolidaysRefuseToStart$")
		cmd.Env = append(os.Environ(), "REVIEWS_TEST_SITE_IDENTITY=1", "NAG_HOLIDAYS="+v)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	for _, bad := range []string{"2026-12-24,2026-12-32", "12/24/2026", "2026-12-24 2026-12-25"} {
		out, err := start(bad)
		if err == nil || !strings.Contains(out, "NAG_HOLIDAYS") || !strings.Contains(out, "refusing to start") {
			t.Fatalf("NAG_HOLIDAYS=%q started: %v\n%s", bad, err, out)
		}
	}
	if out, err := start("2026-12-24,2026-12-25"); err != nil || !strings.Contains(out, "2 company holidays: 2026-12-24,2026-12-25") {
		t.Fatalf("good list: %v\n%s", err, out)
	}
	if out, err := start(""); err != nil {
		t.Fatalf("empty: %v\n%s", err, out)
	}
}
