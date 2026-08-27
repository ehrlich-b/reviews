package server

import (
	"encoding/json"
	"reflect"
	"strconv"
	"testing"

	"github.com/ehrlich-b/reviews/internal/db"
)

// dashboardFixture builds a *db.PullRequest with sensible defaults. Timestamps
// are RFC3339 so that plain string comparison (used by groupByTicket for
// CreatedAt/UpdatedAt sorting) is lexicographically meaningful.
func dashboardFixture(repo string, number int, author string, mods ...func(*db.PullRequest)) *db.PullRequest {
	pr := &db.PullRequest{
		Repo:         repo,
		Number:       number,
		Author:       author,
		URL:          "https://example.com/" + repo + "/pull/" + strconv.Itoa(number),
		CreatedAt:    "2026-06-01T00:00:00Z",
		UpdatedAt:    "2026-06-01T00:00:00Z",
		TriageBucket: "needs_review",
	}
	for _, m := range mods {
		m(pr)
	}
	return pr
}

func withTicket(key string) func(*db.PullRequest) {
	return func(pr *db.PullRequest) { pr.TicketKey = &key }
}

func withBucket(b string) func(*db.PullRequest) {
	return func(pr *db.PullRequest) { pr.TriageBucket = b }
}

func withCreated(s string) func(*db.PullRequest) {
	return func(pr *db.PullRequest) { pr.CreatedAt = s }
}

func withUpdated(s string) func(*db.PullRequest) {
	return func(pr *db.PullRequest) { pr.UpdatedAt = s }
}

func withDiff(add, del int) func(*db.PullRequest) {
	return func(pr *db.PullRequest) { pr.Additions = add; pr.Deletions = del }
}

func withEngaged(users ...string) func(*db.PullRequest) {
	return func(pr *db.PullRequest) {
		b, _ := json.Marshal(users)
		s := string(b)
		pr.EngagedUsers = &s
	}
}

func withReviewStatus(s string) func(*db.PullRequest) {
	return func(pr *db.PullRequest) { pr.ReviewStatus = &s }
}

func withDraft() func(*db.PullRequest) {
	return func(pr *db.PullRequest) { pr.Draft = true }
}

func prNumbers(prs []*db.PullRequest) []int {
	var nums []int
	for _, p := range prs {
		nums = append(nums, p.Number)
	}
	return nums
}

func wantPRNumbers(t *testing.T, got []*db.PullRequest, want []int) {
	t.Helper()
	if gotNums := prNumbers(got); !reflect.DeepEqual(gotNums, want) {
		t.Errorf("PR numbers = %v, want %v", gotNums, want)
	}
}

func wantGroup(t *testing.T, g ticketGroup, key string, repos, authors []string, adds, dels int, last, oldest string, prNums []int) {
	t.Helper()
	if g.TicketKey != key {
		t.Errorf("group key = %q, want %q", g.TicketKey, key)
	}
	if !reflect.DeepEqual(g.Repos, repos) {
		t.Errorf("group %q repos = %v, want %v", key, g.Repos, repos)
	}
	if !reflect.DeepEqual(g.Authors, authors) {
		t.Errorf("group %q authors = %v, want %v", key, g.Authors, authors)
	}
	if g.Additions != adds || g.Deletions != dels {
		t.Errorf("group %q diff = +%d/-%d, want +%d/-%d", key, g.Additions, g.Deletions, adds, dels)
	}
	if g.LastActivity != last {
		t.Errorf("group %q LastActivity = %q, want %q", key, g.LastActivity, last)
	}
	if g.OldestCreatedAt != oldest {
		t.Errorf("group %q OldestCreatedAt = %q, want %q", key, g.OldestCreatedAt, oldest)
	}
	if gotNums := prNumbers(g.PRs); !reflect.DeepEqual(gotNums, prNums) {
		t.Errorf("group %q PR order = %v, want %v", key, gotNums, prNums)
	}
}

func TestGroupByTicket(t *testing.T) {
	// Input order is deliberately scrambled: group order within the result must
	// be by OldestCreatedAt ascending, PR order within a group by diff-size
	// ascending, tied by CreatedAt ascending.
	prs := []*db.PullRequest{
		dashboardFixture("org/repo1", 11, "bob", withCreated("2026-06-05T00:00:00Z"), withUpdated("2026-06-06T00:00:00Z"), withDiff(10, 0)), // repo1#11
		dashboardFixture("org/repo2", 22, "carol", withTicket("TICK-2"), withCreated("2026-06-10T00:00:00Z"), withUpdated("2026-06-11T00:00:00Z"), withDiff(2, 2)),
		dashboardFixture("org/repo1", 10, "alice", withCreated("2026-06-01T00:00:00Z"), withUpdated("2026-06-02T00:00:00Z"), withDiff(5, 5)), // repo1#10
		dashboardFixture("org/repo1", 20, "alice", withTicket("TICK-1"), withCreated("2026-06-02T00:00:00Z"), withUpdated("2026-06-03T00:00:00Z"), withDiff(1, 2)),
		dashboardFixture("org/repo1", 24, "dave", withTicket("TICK-1"), withCreated("2026-06-04T00:00:00Z"), withUpdated("2026-06-04T00:00:00Z"), withDiff(0, 1)),
		dashboardFixture("org/repo3", 23, "carol", withTicket("TICK-2"), withCreated("2026-06-08T00:00:00Z"), withUpdated("2026-06-09T00:00:00Z"), withDiff(2, 2)),
		dashboardFixture("org/repo2", 21, "alice", withTicket("TICK-1"), withCreated("2026-06-03T00:00:00Z"), withUpdated("2026-06-05T00:00:00Z"), withDiff(3, 4)),
	}

	groups := groupByTicket(prs)
	if len(groups) != 4 {
		t.Fatalf("got %d groups, want 4", len(groups))
	}

	// Group order by OldestCreatedAt ascending: repo1#10 (06-01), TICK-1
	// (06-02), repo1#11 (06-05), TICK-2 (06-08).
	wantGroup(t, groups[0], "repo1#10", []string{"repo1"}, []string{"alice"}, 5, 5, "2026-06-02T00:00:00Z", "2026-06-01T00:00:00Z", []int{10})
	wantGroup(t, groups[1], "TICK-1", []string{"repo1", "repo2"}, []string{"alice", "dave"}, 4, 7, "2026-06-05T00:00:00Z", "2026-06-02T00:00:00Z", []int{24, 20, 21})
	wantGroup(t, groups[2], "repo1#11", []string{"repo1"}, []string{"bob"}, 10, 0, "2026-06-06T00:00:00Z", "2026-06-05T00:00:00Z", []int{11})
	// TICK-2 PRs 22/23 have identical diff size (4); CreatedAt tie-break must
	// put 23 (created 06-08) before 22 (created 06-10) despite input order.
	wantGroup(t, groups[3], "TICK-2", []string{"repo2", "repo3"}, []string{"carol"}, 4, 4, "2026-06-11T00:00:00Z", "2026-06-08T00:00:00Z", []int{23, 22})
}

func TestBuildDashboardBucketRoutingPriority(t *testing.T) {
	prs := []*db.PullRequest{
		dashboardFixture("org/unknownrepo", 99, "nobody", withBucket("mystery")),
		dashboardFixture("org/vrepo", 1, "viewer1", withTicket("VR-1")),
		dashboardFixture("org/vrepo", 2, "viewer1", withTicket("VR-2"), withBucket("approved")),
		dashboardFixture("org/vrepo", 3, "viewer1", withTicket("VR-3"), withBucket("author_court"), withReviewStatus("changes_requested")),
		dashboardFixture("org/erepo", 4, "helper", withTicket("ER-1"), withEngaged("viewer1")),
		dashboardFixture("org/teamrepo", 5, "someone_else", withTicket("NR-1"), withUpdated("2026-06-06T00:00:00Z")),
		dashboardFixture("org/teamrepo", 6, "someone_else", withTicket("AC-1"), withBucket("author_court"), withUpdated("2026-06-07T00:00:00Z")),
		dashboardFixture("org/teamrepo", 7, "other1", withBucket("approved"), withUpdated("2026-05-01T00:00:00Z")),
		dashboardFixture("org/teamrepo", 8, "other1", withBucket("approved"), withUpdated("2026-06-08T00:00:00Z")),
		dashboardFixture("org/draftrepo", 9, "other2", withBucket("skipped"), withDraft()),
		dashboardFixture("org/skiprepo", 10, "other2", withBucket("skipped")),
	}

	data := buildDashboard("viewer1", prs, 7, 11, "2026-06-01T00:00:00Z", nil, nil, "", nil)

	t.Run("YourBuckets", func(t *testing.T) {
		if data.YourPRsCount != 3 {
			t.Errorf("YourPRsCount = %d, want 3", data.YourPRsCount)
		}
		wantPRNumbers(t, data.YourApproved, []int{2})
		wantPRNumbers(t, data.YourChanges, []int{3})
		// PR 1 is viewer-authored AND has bucket needs_review -> routing priority
		// puts it only in YourWaiting, never in NeedsReview.
		wantPRNumbers(t, data.YourWaiting, []int{1})
		for _, g := range data.NeedsReview {
			if len(g.PRs) != 0 {
				for _, p := range g.PRs {
					if p.Number == 1 || p.Number == 4 {
						t.Errorf("viewer/engaged PR %d leaked into NeedsReview group %q", p.Number, g.TicketKey)
					}
				}
			}
		}
	})

	t.Run("EngagedExclusivity", func(t *testing.T) {
		// PR 4 is engaged AND has bucket needs_review but is not viewer-authored
		// -> engaged wins, lands only in Engaged, not NeedsReview.
		wantPRNumbers(t, data.Engaged, []int{4})
		for _, g := range data.NeedsReview {
			for _, p := range g.PRs {
				if p.Number == 4 {
					t.Errorf("engaged PR 4 leaked into NeedsReview group %q", g.TicketKey)
				}
			}
		}
	})

	t.Run("TriageSections", func(t *testing.T) {
		if len(data.NeedsReview) != 1 {
			t.Fatalf("len(NeedsReview) = %d, want 1", len(data.NeedsReview))
		}
		wantGroup(t, data.NeedsReview[0], "NR-1", []string{"teamrepo"}, []string{"someone_else"}, 0, 0, "2026-06-06T00:00:00Z", "2026-06-01T00:00:00Z", []int{5})
		if len(data.AuthorsCourt) != 1 {
			t.Fatalf("len(AuthorsCourt) = %d, want 1", len(data.AuthorsCourt))
		}
		wantGroup(t, data.AuthorsCourt[0], "AC-1", []string{"teamrepo"}, []string{"someone_else"}, 0, 0, "2026-06-07T00:00:00Z", "2026-06-01T00:00:00Z", []int{6})
	})

	t.Run("OthersSectionsUnchangedBySort", func(t *testing.T) {
		// PR 7 (older) precedes PR 8 (newer) in the input; OthersApproved must
		// preserve input order, not be re-sorted descending by UpdatedAt.
		wantPRNumbers(t, data.OthersApproved, []int{7, 8})
		wantPRNumbers(t, data.OthersDrafts, []int{9})
		wantPRNumbers(t, data.OthersSkipped, []int{10})
	})

	t.Run("UnrecognizedBucketDropped", func(t *testing.T) {
		// PR 99 has TriageBucket "mystery" -> routed nowhere, contributes nothing.
		var total int
		total += len(data.YourApproved) + len(data.YourChanges) + len(data.YourWaiting)
		total += len(data.Engaged) + len(data.OthersDrafts) + len(data.OthersApproved) + len(data.OthersSkipped)
		for _, g := range data.NeedsReview {
			total += len(g.PRs)
		}
		for _, g := range data.AuthorsCourt {
			total += len(g.PRs)
		}
		if total != len(prs)-1 {
			t.Errorf("displayed PR total = %d, want %d (unrecognized-bucket PR should be excluded)", total, len(prs)-1)
		}
		if data.NeedsReviewCount != 1 {
			t.Errorf("NeedsReviewCount = %d, want 1", data.NeedsReviewCount)
		}
		for _, r := range data.AllRepos {
			if r == "unknownrepo" {
				t.Errorf("repo %q from dropped PR leaked into AllRepos", r)
			}
		}
	})
}

func TestBuildDashboardEngagedSortsByUpdatedAtDesc(t *testing.T) {
	prs := []*db.PullRequest{
		dashboardFixture("org/r", 3, "c", withEngaged("viewer1"), withUpdated("2026-06-02T00:00:00Z")),
		dashboardFixture("org/r", 1, "a", withEngaged("viewer1"), withUpdated("2026-06-01T00:00:00Z")),
		dashboardFixture("org/r", 2, "b", withEngaged("viewer1"), withUpdated("2026-06-03T00:00:00Z")),
	}
	data := buildDashboard("viewer1", prs, 1, 3, "2026-06-01T00:00:00Z", nil, nil, "", nil)
	wantPRNumbers(t, data.Engaged, []int{2, 3, 1})
}

func TestBuildDashboardJiraEnrichment(t *testing.T) {
	prs := []*db.PullRequest{
		dashboardFixture("org/one", 1, "alice", withTicket("JIRA-1"), withCreated("2026-06-01T00:00:00Z")),
		dashboardFixture("org/one", 2, "bob", withCreated("2026-06-02T00:00:00Z")), // synthetic group, no match
		dashboardFixture("org/two", 3, "alice", withTicket("JIRA-2"), withBucket("author_court"), withCreated("2026-06-01T00:00:00Z")),
	}
	epicKey, epicSummary := "EP-9", "The big epic"
	jiraIssues := map[string]*db.JiraIssue{
		"JIRA-1": {Key: "JIRA-1", Summary: "Do the thing", Status: "In Progress", EpicKey: &epicKey, EpicSummary: &epicSummary},
		"JIRA-2": {Key: "JIRA-2", Summary: "Second", Status: "Done"},
	}

	data := buildDashboard("viewer1", prs, 2, 3, "2026-06-01T00:00:00Z", nil, nil, "", jiraIssues)

	t.Run("MatchedGroup", func(t *testing.T) {
		if data.NeedsReview[0].TicketKey != "JIRA-1" {
			t.Fatalf("NeedsReview[0] key = %q, want JIRA-1", data.NeedsReview[0].TicketKey)
		}
		g := data.NeedsReview[0]
		if g.JiraSummary != "Do the thing" || g.JiraStatus != "In Progress" ||
			g.EpicKey != "EP-9" || g.EpicSummary != "The big epic" {
			t.Errorf("JIRA-1 enrichment = (%q,%q,%q,%q), want full fields", g.JiraSummary, g.JiraStatus, g.EpicKey, g.EpicSummary)
		}
	})

	t.Run("UnmatchedGroupStaysZero", func(t *testing.T) {
		if data.NeedsReview[1].TicketKey != "one#2" {
			t.Fatalf("NeedsReview[1] key = %q, want synthetic one#2", data.NeedsReview[1].TicketKey)
		}
		g := data.NeedsReview[1]
		if g.JiraSummary != "" || g.JiraStatus != "" || g.EpicKey != "" || g.EpicSummary != "" {
			t.Errorf("synthetic group enrichment = (%q,%q,%q,%q), want all zero", g.JiraSummary, g.JiraStatus, g.EpicKey, g.EpicSummary)
		}
	})

	t.Run("AuthorsCourtEnriched", func(t *testing.T) {
		g := data.AuthorsCourt[0]
		if g.JiraSummary != "Second" || g.JiraStatus != "Done" || g.EpicKey != "" || g.EpicSummary != "" {
			t.Errorf("JIRA-2 enrichment = (%q,%q,%q,%q), want (Second,Done,,)", g.JiraSummary, g.JiraStatus, g.EpicKey, g.EpicSummary)
		}
	})

	t.Run("NilMapSkipsEnrichment", func(t *testing.T) {
		data := buildDashboard("viewer1", prs, 2, 3, "2026-06-01T00:00:00Z", nil, nil, "", nil)
		for _, g := range data.NeedsReview {
			if g.JiraSummary != "" || g.JiraStatus != "" || g.EpicKey != "" || g.EpicSummary != "" {
				t.Errorf("nil jiraIssues enriched group %q: (%q,%q,%q,%q)", g.TicketKey, g.JiraSummary, g.JiraStatus, g.EpicKey, g.EpicSummary)
			}
		}
	})
}

func TestBuildDashboardCountsSumPRsNotGroups(t *testing.T) {
	prs := []*db.PullRequest{
		dashboardFixture("org/x", 1, "a", withTicket("MULTI-1")),
		dashboardFixture("org/x", 2, "b", withTicket("MULTI-1")),
		dashboardFixture("org/y", 3, "c", withTicket("MULTI-2")),
		dashboardFixture("org/x", 4, "d", withTicket("AC-1"), withBucket("author_court")),
		dashboardFixture("org/x", 5, "e", withTicket("AC-1"), withBucket("author_court")),
	}
	data := buildDashboard("viewer1", prs, 2, 5, "2026-06-01T00:00:00Z", nil, nil, "", nil)

	if len(data.NeedsReview) != 2 {
		t.Fatalf("len(NeedsReview) = %d, want 2 groups", len(data.NeedsReview))
	}
	if data.NeedsReviewCount != 3 { // MULTI-1 has 2 PRs, MULTI-2 has 1
		t.Errorf("NeedsReviewCount = %d, want 3 (sum of PRs, not groups)", data.NeedsReviewCount)
	}
	if len(data.AuthorsCourt) != 1 {
		t.Fatalf("len(AuthorsCourt) = %d, want 1 group", len(data.AuthorsCourt))
	}
	if data.AuthorsCourtCount != 2 {
		t.Errorf("AuthorsCourtCount = %d, want 2 (sum of PRs, not groups)", data.AuthorsCourtCount)
	}
}

func TestBuildDashboardRepoPillsClusterByOwner(t *testing.T) {
	prs := []*db.PullRequest{
		dashboardFixture("alpha/aa", 1, "a", withTicket("K-1"), withCreated("2026-06-01T00:00:00Z")),
		dashboardFixture("alpha/bb", 2, "b", withTicket("K-2"), withCreated("2026-06-02T00:00:00Z")),
		dashboardFixture("beta/cc", 3, "c", withTicket("K-3"), withCreated("2026-06-03T00:00:00Z")),
		dashboardFixture("beta/dd", 4, "d", withTicket("K-4"), withCreated("2026-06-04T00:00:00Z")),
	}
	data := buildDashboard("viewer1", prs, 4, 4, "2026-06-01T00:00:00Z", nil, nil, "", nil)

	if want := []string{"aa", "bb", "cc", "dd"}; !reflect.DeepEqual(data.AllRepos, want) {
		t.Errorf("AllRepos = %v, want %v", data.AllRepos, want)
	}
	want := []repoGroup{
		{Owner: "alpha", Repos: []string{"aa", "bb"}},
		{Owner: "beta", Repos: []string{"cc", "dd"}},
	}
	if !reflect.DeepEqual(data.RepoGroups, want) {
		t.Errorf("RepoGroups = %+v, want %+v", data.RepoGroups, want)
	}
}

func TestBuildDashboardTeamIndexes(t *testing.T) {
	// Team/AuthorTeam construction is independent of PRs - feed an empty slice.
	teams := []string{"alpha", "beta", "gamma"}
	memberships := map[string][]string{
		"alpha": {"u1", "u2"},
		"beta":  {"u2"},
		"gamma": {"u3"},
	}
	data := buildDashboard("viewer1", nil, 0, 0, "2026-06-01T00:00:00Z", teams, memberships, "", nil)

	wantTeams := []teamInfo{
		{Name: "alpha", Members: []string{"u1", "u2"}},
		{Name: "beta", Members: []string{"u2"}},
		{Name: "gamma", Members: []string{"u3"}},
	}
	if !reflect.DeepEqual(data.Teams, wantTeams) {
		t.Errorf("Teams = %+v, want %+v", data.Teams, wantTeams)
	}
	// u2 belongs to two teams -> inverse index lists both, in team order.
	if got := data.AuthorTeams["u1"]; !reflect.DeepEqual(got, []string{"alpha"}) {
		t.Errorf("AuthorTeams[u1] = %v, want [alpha]", got)
	}
	if got := data.AuthorTeams["u2"]; !reflect.DeepEqual(got, []string{"alpha", "beta"}) {
		t.Errorf("AuthorTeams[u2] = %v, want [alpha beta]", got)
	}
	if got := data.AuthorTeams["u3"]; !reflect.DeepEqual(got, []string{"gamma"}) {
		t.Errorf("AuthorTeams[u3] = %v, want [gamma]", got)
	}
}

func TestBuildDashboardPassThroughParams(t *testing.T) {
	prs := []*db.PullRequest{
		dashboardFixture("org/x", 1, "viewer1"),
		dashboardFixture("org/x", 2, "other"),
	}
	data := buildDashboard("viewer1", prs, 42, 99, "2026-07-04T12:00:00Z", nil, nil, "https://jira.example/", nil)

	if data.Viewer != "viewer1" {
		t.Errorf("Viewer = %q, want viewer1", data.Viewer)
	}
	if data.TotalPRs != 99 { // deliberately != len(prs)
		t.Errorf("TotalPRs = %d, want 99 (param passed through, not recomputed)", data.TotalPRs)
	}
	if data.TotalRepos != 42 {
		t.Errorf("TotalRepos = %d, want 42 (param passed through)", data.TotalRepos)
	}
	if data.LastSync != "2026-07-04T12:00:00Z" {
		t.Errorf("LastSync = %q, want 2026-07-04T12:00:00Z", data.LastSync)
	}
	if data.JiraBaseURL != "https://jira.example/" {
		t.Errorf("JiraBaseURL = %q, want https://jira.example/", data.JiraBaseURL)
	}
}
