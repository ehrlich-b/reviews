package nag

import (
	"strings"
	"testing"
	"time"
)

func TestPostedGate(t *testing.T) {
	at, err := ParsePosted(strings.NewReader(`# #reviews, from the reader
acme/catalog#1 2026-11-11T20:00:00Z
acme/catalog#2 2026-11-12T15:00:00Z
acme/catalog#2 2026-11-12T14:00:00Z

acme/bolt#3 2026-11-13T09:00:00-05:00
`))
	if err != nil {
		t.Fatal(err)
	}
	p := Posted{Since: time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC), At: at}
	for key, want := range map[string]bool{
		"acme/catalog#1": false, // posted before the launch date: backlog
		"acme/catalog#2": true,
		"acme/bolt#3":    true,
		"acme/catalog#4": false, // never posted
	} {
		if got := p.Allows(key); got != want {
			t.Errorf("Allows(%s) = %v, want %v", key, got, want)
		}
	}
	if got := at["acme/catalog#2"]; !got.Equal(time.Date(2026, 11, 12, 14, 0, 0, 0, time.UTC)) {
		t.Errorf("a PR posted twice keeps its first time, got %v", got)
	}
	for _, bad := range []string{"acme/catalog#1", "catalog#1 2026-11-12T00:00:00Z", "acme/catalog#1 yesterday"} {
		if _, err := ParsePosted(strings.NewReader(bad)); err == nil {
			t.Errorf("ParsePosted(%q) accepted a bad line", bad)
		}
	}
}
