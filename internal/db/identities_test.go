package db

import (
	"path/filepath"
	"testing"
)

// An older version could delete a team and leave its members behind. They must not count as a team once 028 ran.
func TestMembersOfDeletedTeamsAreCleared(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reviews.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`PRAGMA foreign_keys=OFF`, `INSERT INTO teams (name) VALUES ('here')`,
		`INSERT INTO team_memberships (team_name, username) VALUES ('gone', 'bob'), ('here', 'alice')`,
		`DROP TRIGGER teams_delete_members`, `DELETE FROM schema_migrations WHERE version = '028_team_members.sql'`} {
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

// After a rollback an older version deletes a team, with foreign keys off on its connection. 028 doesn't run again at the next
// upgrade, so the members have to be gone by then.
func TestAnOlderVersionDeletesATeam(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reviews.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	s.db.SetMaxOpenConns(1)
	for _, q := range []string{`PRAGMA foreign_keys=OFF`, `INSERT INTO teams (name) VALUES ('going'), ('here')`,
		`INSERT INTO team_memberships (team_name, username) VALUES ('going', 'bob'), ('here', 'alice')`, `DELETE FROM teams WHERE name = 'going'`} {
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
