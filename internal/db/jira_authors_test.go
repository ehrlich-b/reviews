package db

import (
	"reflect"
	"testing"
)

func jiraAuthorsInsertPR(t *testing.T, s *Store, number int, author string) {
	t.Helper()
	pr := basePR("org/repo", number)
	pr.Author = author
	mustUpsert(t, s, pr)
}

func jiraAuthorsIssue(t *testing.T, s *Store, key, summary, status string, epicKey, epicSummary *string, syncedAt string) {
	t.Helper()
	if err := s.UpsertJiraIssue(key, summary, status, epicKey, epicSummary, syncedAt); err != nil {
		t.Fatalf("UpsertJiraIssue(%s): %v", key, err)
	}
}

func TestJiraAuthorsUpsertJiraIssueRoundTrip(t *testing.T) {
	s := testStore(t)

	epicKey := "SLIDE-EPIC-1"
	epicSummary := "Big epic"

	t.Run("with epic fields set", func(t *testing.T) {
		jiraAuthorsIssue(t, s, "SLIDE-1", "Do the thing", "In Progress", &epicKey, &epicSummary, "2025-01-01T00:00:00Z")
	})

	t.Run("with nil epic fields", func(t *testing.T) {
		jiraAuthorsIssue(t, s, "SLIDE-2", "No epic", "Done", nil, nil, "2025-01-01T00:00:00Z")
	})

	t.Run("returns both issues with every field intact", func(t *testing.T) {
		got, err := s.GetJiraIssues([]string{"SLIDE-1", "SLIDE-2"})
		if err != nil {
			t.Fatalf("GetJiraIssues: %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("got %d issues, want 2", len(got))
		}

		withEpic := got["SLIDE-1"]
		if withEpic == nil {
			t.Fatal("SLIDE-1 missing from result")
		}
		if withEpic.Key != "SLIDE-1" || withEpic.Summary != "Do the thing" || withEpic.Status != "In Progress" {
			t.Errorf("SLIDE-1 base = %+v", withEpic)
		}
		if withEpic.EpicKey == nil || *withEpic.EpicKey != epicKey {
			t.Errorf("SLIDE-1 EpicKey = %v, want %q", withEpic.EpicKey, epicKey)
		}
		if withEpic.EpicSummary == nil || *withEpic.EpicSummary != epicSummary {
			t.Errorf("SLIDE-1 EpicSummary = %v, want %q", withEpic.EpicSummary, epicSummary)
		}

		noEpic := got["SLIDE-2"]
		if noEpic == nil {
			t.Fatal("SLIDE-2 missing from result")
		}
		if noEpic.Key != "SLIDE-2" || noEpic.Summary != "No epic" || noEpic.Status != "Done" {
			t.Errorf("SLIDE-2 base = %+v", noEpic)
		}
		if noEpic.EpicKey != nil {
			t.Errorf("SLIDE-2 EpicKey = %q, want nil (not empty string)", *noEpic.EpicKey)
		}
		if noEpic.EpicSummary != nil {
			t.Errorf("SLIDE-2 EpicSummary = %q, want nil (not empty string)", *noEpic.EpicSummary)
		}
	})
}

func TestJiraAuthorsUpsertJiraIssueOverwriteNilsOutEpic(t *testing.T) {
	s := testStore(t)

	epicKey := "SLIDE-EPIC-1"
	epicSummary := "Big epic"
	jiraAuthorsIssue(t, s, "SLIDE-1", "v1", "To Do", &epicKey, &epicSummary, "2025-01-01T00:00:00Z")

	t.Run("second upsert with nil epic fields overwrites", func(t *testing.T) {
		jiraAuthorsIssue(t, s, "SLIDE-1", "v2", "In Review", nil, nil, "2025-01-02T00:00:00Z")
	})

	t.Run("overwrite reflected on read", func(t *testing.T) {
		got, err := s.GetJiraIssues([]string{"SLIDE-1"})
		if err != nil {
			t.Fatalf("GetJiraIssues: %v", err)
		}
		if len(got) != 1 {
			t.Fatalf("got %d issues, want 1", len(got))
		}
		issue := got["SLIDE-1"]
		if issue.Summary != "v2" || issue.Status != "In Review" {
			t.Errorf("summary/status = %q/%q, want v2/In Review", issue.Summary, issue.Status)
		}
		if issue.EpicKey != nil {
			t.Errorf("EpicKey = %q, want nil (SQL must be plain SET, not COALESCE)", *issue.EpicKey)
		}
		if issue.EpicSummary != nil {
			t.Errorf("EpicSummary = %q, want nil (SQL must be plain SET, not COALESCE)", *issue.EpicSummary)
		}
	})

	t.Run("third upsert re-populates epic fields", func(t *testing.T) {
		key2 := "SLIDE-EPIC-2"
		summary2 := "Second epic"
		jiraAuthorsIssue(t, s, "SLIDE-1", "v3", "Done", &key2, &summary2, "2025-01-03T00:00:00Z")

		got, err := s.GetJiraIssues([]string{"SLIDE-1"})
		if err != nil {
			t.Fatalf("GetJiraIssues: %v", err)
		}
		issue := got["SLIDE-1"]
		if issue.EpicKey == nil || *issue.EpicKey != key2 {
			t.Errorf("EpicKey = %v, want %q", issue.EpicKey, key2)
		}
		if issue.EpicSummary == nil || *issue.EpicSummary != summary2 {
			t.Errorf("EpicSummary = %v, want %q", issue.EpicSummary, summary2)
		}
	})
}

func TestJiraAuthorsGetJiraIssuesEmptyKeys(t *testing.T) {
	s := testStore(t)

	t.Run("nil keys", func(t *testing.T) {
		got, err := s.GetJiraIssues(nil)
		if err != nil {
			t.Fatalf("GetJiraIssues(nil): %v", err)
		}
		if got != nil {
			t.Fatalf("got %v, want nil map", got)
		}
	})

	t.Run("empty slice", func(t *testing.T) {
		got, err := s.GetJiraIssues([]string{})
		if err != nil {
			t.Fatalf("GetJiraIssues([]): %v", err)
		}
		if got != nil {
			t.Fatalf("got %v, want nil map", got)
		}
	})
}

func TestJiraAuthorsGetJiraIssuesMixedKeys(t *testing.T) {
	s := testStore(t)
	jiraAuthorsIssue(t, s, "SLIDE-1", "s1", "Done", nil, nil, "2025-01-01T00:00:00Z")
	jiraAuthorsIssue(t, s, "SLIDE-2", "s2", "Done", nil, nil, "2025-01-01T00:00:00Z")

	got, err := s.GetJiraIssues([]string{"SLIDE-1", "MISSING-9", "SLIDE-2", "OTHER-0"})
	if err != nil {
		t.Fatalf("GetJiraIssues: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d issues %v, want 2 (only existing keys)", len(got), got)
	}
	for _, key := range []string{"SLIDE-1", "SLIDE-2"} {
		if _, ok := got[key]; !ok {
			t.Errorf("key %q missing from result", key)
		}
	}
	for key := range got {
		if key != "SLIDE-1" && key != "SLIDE-2" {
			t.Errorf("unexpected key %q in result", key)
		}
	}
}

func TestJiraAuthorsKnownAuthorsRoundTrip(t *testing.T) {
	s := testStore(t)

	t.Run("add and list sorted without duplicates", func(t *testing.T) {
		for _, name := range []string{"zeta", "alpha", "mid"} {
			if err := s.AddKnownAuthor(name); err != nil {
				t.Fatalf("AddKnownAuthor(%s): %v", name, err)
			}
		}
		if err := s.AddKnownAuthor("alpha"); err != nil {
			t.Fatalf("AddKnownAuthor(alpha) again: %v", err)
		}

		got, err := s.ListKnownAuthors()
		if err != nil {
			t.Fatalf("ListKnownAuthors: %v", err)
		}
		want := []string{"alpha", "mid", "zeta"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("known authors = %v, want %v", got, want)
		}
	})
}

func TestJiraAuthorsAddKnownAuthorEmptyIsNoop(t *testing.T) {
	s := testStore(t)

	t.Run("empty string is a no-op", func(t *testing.T) {
		if err := s.AddKnownAuthor(""); err != nil {
			t.Fatalf("AddKnownAuthor(\"\"): %v", err)
		}
		got, err := s.ListKnownAuthors()
		if err != nil {
			t.Fatalf("ListKnownAuthors: %v", err)
		}
		if len(got) != 0 {
			t.Errorf("known authors = %v, want empty (empty string must not insert)", got)
		}
	})

	t.Run("empty string does not disturb existing entries", func(t *testing.T) {
		if err := s.AddKnownAuthor("bob"); err != nil {
			t.Fatalf("AddKnownAuthor(bob): %v", err)
		}
		if err := s.AddKnownAuthor(""); err != nil {
			t.Fatalf("AddKnownAuthor(\"\"): %v", err)
		}
		got, err := s.ListKnownAuthors()
		if err != nil {
			t.Fatalf("ListKnownAuthors: %v", err)
		}
		want := []string{"bob"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("known authors = %v, want %v", got, want)
		}
	})
}

func TestJiraAuthorsListPRAuthors(t *testing.T) {
	s := testStore(t)

	for i, author := range []string{"carol", "alice", "bob"} {
		jiraAuthorsInsertPR(t, s, i+1, author)
	}
	jiraAuthorsInsertPR(t, s, 4, "alice")

	got, err := s.ListPRAuthors()
	if err != nil {
		t.Fatalf("ListPRAuthors: %v", err)
	}
	want := []string{"alice", "bob", "carol"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("pr authors = %v, want %v", got, want)
	}
}

func TestJiraAuthorsListUncategorizedAuthors(t *testing.T) {
	s := testStore(t)

	authors := map[string]int{
		"alice": 3,
		"bob":   2,
		"carol": 4,
		"dave":  1,
	}
	next := 1
	for author, count := range authors {
		for i := 0; i < count; i++ {
			jiraAuthorsInsertPR(t, s, next, author)
			next++
		}
	}

	if err := s.CreateTeam("core"); err != nil {
		t.Fatalf("CreateTeam(core): %v", err)
	}
	if err := s.CreateTeam("platform"); err != nil {
		t.Fatalf("CreateTeam(platform): %v", err)
	}
	if err := s.AddTeamMembership("core", "bob"); err != nil {
		t.Fatalf("AddTeamMembership(core, bob): %v", err)
	}
	if err := s.AddTeamMembership("platform", "carol"); err != nil {
		t.Fatalf("AddTeamMembership(platform, carol): %v", err)
	}

	got, err := s.ListUncategorizedAuthors()
	if err != nil {
		t.Fatalf("ListUncategorizedAuthors: %v", err)
	}
	want := []UncategorizedAuthor{
		{Username: "alice", PRCount: 3},
		{Username: "dave", PRCount: 1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("uncategorized = %+v, want %+v", got, want)
	}
}

func TestJiraAuthorsListUncategorizedAuthorsAllOnTeams(t *testing.T) {
	s := testStore(t)

	jiraAuthorsInsertPR(t, s, 1, "alice")
	jiraAuthorsInsertPR(t, s, 2, "alice")
	if err := s.CreateTeam("core"); err != nil {
		t.Fatalf("CreateTeam(core): %v", err)
	}
	if err := s.AddTeamMembership("core", "alice"); err != nil {
		t.Fatalf("AddTeamMembership(core, alice): %v", err)
	}

	got, err := s.ListUncategorizedAuthors()
	if err != nil {
		t.Fatalf("ListUncategorizedAuthors: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("uncategorized = %+v, want empty slice", got)
	}
}
