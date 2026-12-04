package db

import (
	"path/filepath"
	"testing"
)

// A range someone set for themselves outlives the admin's strike: promoting it while the strike (no end) is in force
// merged it into the strike's row, so lifting the strike mid-range lost the days they had set.
func TestAwayRangeOutlivesAStrike(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "r.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.AddNagAwayRange(NagAwayRange{Login: "bob", Start: "2026-11-23T05:00:00Z", Until: "2026-11-28T05:00:00Z", At: "2026-11-17T15:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	strike := NagOptOut{Login: "bob", Kind: "away", Until: "9999-12-31T00:00:00Z", At: "2026-11-20T15:00:00Z"}
	if err := s.SetNagOptOut(strike); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PromoteNagAwayRanges("2026-11-23T15:00:00Z"); err != nil {
		t.Fatal(err)
	}
	// The admin lifts the strike on 11/24 ({"away":false}: until = now).
	if err := s.SetNagOptOut(NagOptOut{Login: "bob", Kind: "away", Until: "2026-11-24T15:00:00Z", At: "2026-11-24T15:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	rs, err := s.ListNagAwayRanges("2026-11-24T16:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 1 || rs[0].Until != "2026-11-28T05:00:00Z" {
		t.Fatalf("bob's own range after the strike lifted: %+v", rs)
	}
	// The next tick moves it into nag_optouts, through its own end.
	if n, err := s.PromoteNagAwayRanges("2026-11-24T16:00:00Z"); err != nil || n != 1 {
		t.Fatalf("promoted %d, %v", n, err)
	}
	o, _ := s.ListNagOptOuts("2026-11-24T16:00:00Z")
	if len(o) != 1 || o[0].Until != "2026-11-28T05:00:00Z" {
		t.Fatalf("away after promotion: %+v", o)
	}
}
