package db

import (
	"reflect"
	"testing"
)

func teamsCRUDCreate(t *testing.T, s *Store, name string) {
	t.Helper()
	if err := s.CreateTeam(name); err != nil {
		t.Fatalf("CreateTeam(%q): %v", name, err)
	}
}

func teamsCRUDAddMember(t *testing.T, s *Store, team, username string) {
	t.Helper()
	if err := s.AddTeamMembership(team, username); err != nil {
		t.Fatalf("AddTeamMembership(%q, %q): %v", team, username, err)
	}
}

func teamsCRUDSetSlack(t *testing.T, s *Store, githubUsername, slackUserID, timezone string) {
	t.Helper()
	if err := s.SetSlackMapping(githubUsername, slackUserID, timezone); err != nil {
		t.Fatalf("SetSlackMapping(%q, %q, %q): %v", githubUsername, slackUserID, timezone, err)
	}
}

func teamsCRUDListTeams(t *testing.T, s *Store) []string {
	t.Helper()
	teams, err := s.ListTeams()
	if err != nil {
		t.Fatalf("ListTeams: %v", err)
	}
	return teams
}

func teamsCRUDListMemberships(t *testing.T, s *Store) map[string][]string {
	t.Helper()
	got, err := s.ListTeamMemberships()
	if err != nil {
		t.Fatalf("ListTeamMemberships: %v", err)
	}
	return got
}

func teamsCRUDListSlackMappings(t *testing.T, s *Store) []SlackMapping {
	t.Helper()
	got, err := s.ListSlackMappings()
	if err != nil {
		t.Fatalf("ListSlackMappings: %v", err)
	}
	return got
}

// TestTeamsCRUDCreateAndListRoundTrip: CreateTeam then ListTeams returns the
// team; creating the same name twice is a silent no-op (ON CONFLICT DO
// NOTHING), never an error and never a duplicate row.
func TestTeamsCRUDCreateAndListRoundTrip(t *testing.T) {
	s := testStore(t)

	teamsCRUDCreate(t, s, "eng")
	if got := teamsCRUDListTeams(t, s); !reflect.DeepEqual(got, []string{"eng"}) {
		t.Fatalf("ListTeams after create = %v, want [eng]", got)
	}

	if err := s.CreateTeam("eng"); err != nil {
		t.Fatalf("CreateTeam(eng) second time: %v", err)
	}
	if got := teamsCRUDListTeams(t, s); !reflect.DeepEqual(got, []string{"eng"}) {
		t.Fatalf("ListTeams after duplicate create = %v, want [eng]", got)
	}
}

// TestTeamsCRUDListTeamsSortedAlphabetically: order comes from ORDER BY name,
// not insertion order.
func TestTeamsCRUDListTeamsSortedAlphabetically(t *testing.T) {
	s := testStore(t)

	teamsCRUDCreate(t, s, "zeta")
	teamsCRUDCreate(t, s, "alpha")
	teamsCRUDCreate(t, s, "middle")

	want := []string{"alpha", "middle", "zeta"}
	if got := teamsCRUDListTeams(t, s); !reflect.DeepEqual(got, want) {
		t.Fatalf("ListTeams = %v, want %v", got, want)
	}
}

// TestTeamsCRUDDeleteTeam: deleting removes the team; deleting a team that was
// never created is not an error (0 rows affected, no error returned).
func TestTeamsCRUDDeleteTeam(t *testing.T) {
	s := testStore(t)

	teamsCRUDCreate(t, s, "eng")
	teamsCRUDCreate(t, s, "ops")

	if err := s.DeleteTeam("eng"); err != nil {
		t.Fatalf("DeleteTeam(eng): %v", err)
	}
	if got := teamsCRUDListTeams(t, s); !reflect.DeepEqual(got, []string{"ops"}) {
		t.Fatalf("ListTeams after delete = %v, want [ops]", got)
	}

	if err := s.DeleteTeam("ghost"); err != nil {
		t.Fatalf("DeleteTeam(ghost) for never-created team: %v", err)
	}
}

// TestTeamsCRUDDeleteCascadesMemberships: team_memberships has a real ON
// DELETE CASCADE foreign key, so deleting the team removes its memberships at
// the SQL level — the Go code never touches team_memberships here.
func TestTeamsCRUDDeleteCascadesMemberships(t *testing.T) {
	s := testStore(t)

	teamsCRUDCreate(t, s, "eng")
	teamsCRUDAddMember(t, s, "eng", "alice")
	teamsCRUDAddMember(t, s, "eng", "bob")

	if err := s.DeleteTeam("eng"); err != nil {
		t.Fatalf("DeleteTeam(eng): %v", err)
	}
	if got := teamsCRUDListMemberships(t, s); len(got) != 0 {
		t.Fatalf("ListTeamMemberships after cascade = %v, want empty map", got)
	}
}

// TestTeamsCRUDMembershipsFullMap: overlapping and non-overlapping members
// across two teams, whole-map assertion; the duplicate (team, username) pair
// must not create a second row.
func TestTeamsCRUDMembershipsFullMap(t *testing.T) {
	s := testStore(t)

	teamsCRUDCreate(t, s, "eng")
	teamsCRUDCreate(t, s, "ops")
	teamsCRUDAddMember(t, s, "eng", "alice")
	teamsCRUDAddMember(t, s, "eng", "bob")
	teamsCRUDAddMember(t, s, "ops", "bob")
	teamsCRUDAddMember(t, s, "ops", "carol")

	teamsCRUDAddMember(t, s, "eng", "alice")

	want := map[string][]string{
		"eng": {"alice", "bob"},
		"ops": {"bob", "carol"},
	}
	if got := teamsCRUDListMemberships(t, s); !reflect.DeepEqual(got, want) {
		t.Fatalf("ListTeamMemberships = %v, want %v", got, want)
	}
}

// TestTeamsCRUDRemoveMembership: removes one member from one team without
// touching another member of that team or any other team; removing a
// membership that was never added is not an error.
func TestTeamsCRUDRemoveMembership(t *testing.T) {
	s := testStore(t)

	teamsCRUDCreate(t, s, "eng")
	teamsCRUDCreate(t, s, "ops")
	teamsCRUDAddMember(t, s, "eng", "alice")
	teamsCRUDAddMember(t, s, "eng", "bob")
	teamsCRUDAddMember(t, s, "ops", "alice")

	if err := s.RemoveTeamMembership("eng", "alice"); err != nil {
		t.Fatalf("RemoveTeamMembership(eng, alice): %v", err)
	}
	want := map[string][]string{
		"eng": {"bob"},
		"ops": {"alice"},
	}
	if got := teamsCRUDListMemberships(t, s); !reflect.DeepEqual(got, want) {
		t.Fatalf("ListTeamMemberships = %v, want %v", got, want)
	}

	if err := s.RemoveTeamMembership("eng", "ghost"); err != nil {
		t.Fatalf("RemoveTeamMembership(eng, ghost) for never-added membership: %v", err)
	}
}

// TestTeamsCRUDZeroMemberTeamAbsentFromList: ListTeamMemberships selects only
// from team_memberships (never joins teams), so a team with zero members does
// not appear as a key with an empty slice — it is simply absent.
func TestTeamsCRUDZeroMemberTeamAbsentFromList(t *testing.T) {
	s := testStore(t)

	teamsCRUDCreate(t, s, "empty")
	if got := teamsCRUDListTeams(t, s); !reflect.DeepEqual(got, []string{"empty"}) {
		t.Fatalf("ListTeams = %v, want [empty]", got)
	}

	got := teamsCRUDListMemberships(t, s)
	if _, ok := got["empty"]; ok {
		t.Fatalf("ListTeamMemberships contains key %q for zero-member team: %v", "empty", got)
	}
	if len(got) != 0 {
		t.Fatalf("ListTeamMemberships = %v, want empty map", got)
	}
}

// TestTeamsCRUDSlackMappingUpsert: a second SetSlackMapping for the same
// GitHub username overwrites in place, leaving exactly one row with the new
// values.
func TestTeamsCRUDSlackMappingUpsert(t *testing.T) {
	s := testStore(t)

	teamsCRUDSetSlack(t, s, "alice", "U111", "America/New_York")
	want := []SlackMapping{{GithubUsername: "alice", SlackUserID: "U111", Timezone: "America/New_York"}}
	if got := teamsCRUDListSlackMappings(t, s); !reflect.DeepEqual(got, want) {
		t.Fatalf("ListSlackMappings after create = %v, want %v", got, want)
	}

	teamsCRUDSetSlack(t, s, "alice", "U222", "Europe/London")
	want = []SlackMapping{{GithubUsername: "alice", SlackUserID: "U222", Timezone: "Europe/London"}}
	if got := teamsCRUDListSlackMappings(t, s); !reflect.DeepEqual(got, want) {
		t.Fatalf("ListSlackMappings after upsert = %v, want %v", got, want)
	}
}

// TestTeamsCRUDRemoveSlackMapping: removes one mapping without affecting
// another; removing a mapping that doesn't exist is not an error.
func TestTeamsCRUDRemoveSlackMapping(t *testing.T) {
	s := testStore(t)

	teamsCRUDSetSlack(t, s, "alice", "U111", "America/New_York")
	teamsCRUDSetSlack(t, s, "bob", "U222", "America/New_York")

	if err := s.RemoveSlackMapping("alice"); err != nil {
		t.Fatalf("RemoveSlackMapping(alice): %v", err)
	}
	want := []SlackMapping{{GithubUsername: "bob", SlackUserID: "U222", Timezone: "America/New_York"}}
	if got := teamsCRUDListSlackMappings(t, s); !reflect.DeepEqual(got, want) {
		t.Fatalf("ListSlackMappings after remove = %v, want %v", got, want)
	}

	if err := s.RemoveSlackMapping("ghost"); err != nil {
		t.Fatalf("RemoveSlackMapping(ghost) for nonexistent mapping: %v", err)
	}
}

// TestTeamsCRUDSlackMappingsSorted: ORDER BY github_username, inserted out of
// order.
func TestTeamsCRUDSlackMappingsSorted(t *testing.T) {
	s := testStore(t)

	teamsCRUDSetSlack(t, s, "zed", "U333", "America/New_York")
	teamsCRUDSetSlack(t, s, "alpha", "U111", "America/New_York")
	teamsCRUDSetSlack(t, s, "middle", "U222", "America/New_York")

	want := []SlackMapping{
		{GithubUsername: "alpha", SlackUserID: "U111", Timezone: "America/New_York"},
		{GithubUsername: "middle", SlackUserID: "U222", Timezone: "America/New_York"},
		{GithubUsername: "zed", SlackUserID: "U333", Timezone: "America/New_York"},
	}
	if got := teamsCRUDListSlackMappings(t, s); !reflect.DeepEqual(got, want) {
		t.Fatalf("ListSlackMappings = %v, want %v", got, want)
	}
}
