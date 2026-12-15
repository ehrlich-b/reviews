package db

import (
	"path/filepath"
	"testing"
)

// A version before 027 could delete a team and leave its members behind. They must not count as a team once it runs.
func TestMembersOfDeletedTeamsAreCleared(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reviews.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`PRAGMA foreign_keys=OFF`, `INSERT INTO teams (name) VALUES ('here')`,
		`INSERT INTO team_memberships (team_name, username) VALUES ('gone', 'bob'), ('here', 'alice')`,
		`DROP TABLE identities`, `DROP TABLE sign_in_requests`, `DELETE FROM schema_migrations WHERE version = '027_identities.sql'`} {
		s.db.SetMaxOpenConns(1)
		if _, err := s.db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	s.Close()
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if teams, err := s.ListTeamMemberships(); err != nil || len(teams) != 1 || len(teams["here"]) != 1 {
		t.Errorf("%v %v", teams, err)
	}
}
