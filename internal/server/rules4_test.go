package server

import (
	"fmt"
	reviewsync "github.com/ehrlich-b/reviews/internal/sync"
	"testing"

	"github.com/ehrlich-b/reviews/internal/db"
)

// Sizes come from the stored Gitea files where the mirror has them, generated files left out with today's list, and
// the review group of a merged PR from the ticket in its mirrored title.
func TestNagSizesFromStoredFiles(t *testing.T) {
	s, _ := bootedServer(t, liveSettings())
	pull := `{"number":7,"title":"[#321] [ABC-641] Gate billing","body":"> Mirror of GitHub [acme/catalog#321](https://github.com/acme/catalog/pull/321) by @dave\n","user":{"login":"` + reviewsync.BridgeName + `"}}`
	files := `[{"filename":"billing/plans.go","additions":100,"deletions":20},{"filename":"billing/mocks/service.go","additions":900,"deletions":0},` +
		`{"filename":"go.sum","additions":40,"deletions":0},{"filename":"api/x.pb.go","additions":3000,"deletions":10}]`
	if err := s.store.UpsertGiteaPR(db.GiteaPR{Repo: "acme/catalog", Idx: 7, Pull: pull, Additions: 4060, Deletions: 30, Files: files}); err != nil {
		t.Fatal(err)
	}
	z, err := s.nagSizes(nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := z.lines("acme/catalog", 321); got != 120 {
		t.Fatalf("lines %d, want 120 (billing/plans.go only)", got)
	}
	if z.group["acme/catalog#321"] != "ABC-641" || len(z.files["acme/catalog#321"]) != 1 {
		t.Fatalf("group %q files %v", z.group["acme/catalog#321"], z.files["acme/catalog#321"])
	}
}

// A PR with two stored Gitea rows keeps the files of the one that has them.
func TestNagSizesKeepRowWithFiles(t *testing.T) {
	s, _ := bootedServer(t, liveSettings())
	pull := `{"number":%d,"title":"[#900] [ABC-1] x","body":"> Mirror of GitHub [acme/catalog#900](https://github.com/acme/catalog/pull/900) by @alice\n","user":{"login":"` + reviewsync.BridgeName + `"}}`
	if err := s.store.UpsertGiteaPR(db.GiteaPR{Repo: "acme/catalog", Idx: 1, Pull: fmt.Sprintf(pull, 1), Files: `[{"filename":"a.go","additions":300,"deletions":0}]`}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.UpsertGiteaPR(db.GiteaPR{Repo: "acme/catalog", Idx: 2, Pull: fmt.Sprintf(pull, 2), Files: `[]`}); err != nil {
		t.Fatal(err)
	}
	z, err := s.nagSizes(nil, nil, nil)
	if err != nil || z.lines("acme/catalog", 900) != 300 {
		t.Fatalf("lines %d %v", z.lines("acme/catalog", 900), err)
	}
}

// History's no-ticket groups match the #reviews reader's lower-cased repo names to the policy repo's own spelling.
func TestNagSizesPostedGroupsIgnoreRepoCase(t *testing.T) {
	s, _ := bootedServer(t, liveSettings())
	s.policyRepos = []string{"Acme/Catalog"}
	posted := []db.ReviewsPosted{{Repo: "acme/catalog", Number: 1, TS: "5.5"}, {Repo: "acme/catalog", Number: 2, TS: "5.5"}}
	z, err := s.nagSizes(nil, posted, nil)
	if err != nil || z.group["Acme/Catalog#1"] != "posted:5.5" || z.group["Acme/Catalog#2"] != "posted:5.5" {
		t.Fatalf("groups %v %v", z.group, err)
	}
}

// A mirrored row with files wins over a native row for the same PR that has none.
func TestNagSizesPreferRowWithFilesOverNative(t *testing.T) {
	s, _ := bootedServer(t, liveSettings())
	if err := s.store.UpsertGiteaPR(db.GiteaPR{Repo: "acme/catalog", Idx: 1, Pull: `{"number":1,"title":"x","user":{"login":"bob"}}`, Files: `[]`}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.UpsertGiteaActivity([]db.GiteaActivity{{Repo: "acme/catalog", Idx: 1, Key: "s1", Kind: "ship", State: "901", At: "2026-11-01T00:00:00Z"}}); err != nil {
		t.Fatal(err)
	}
	mirror := `{"number":2,"title":"[#901] x","body":"> Mirror of GitHub [acme/catalog#901](https://github.com/acme/catalog/pull/901) by @bob\n","user":{"login":"` + reviewsync.BridgeName + `"}}`
	if err := s.store.UpsertGiteaPR(db.GiteaPR{Repo: "acme/catalog", Idx: 2, Pull: mirror, Files: `[{"filename":"a.go","additions":250,"deletions":0}]`}); err != nil {
		t.Fatal(err)
	}
	z, err := s.nagSizes(nil, nil, nil)
	if err != nil || z.lines("acme/catalog", 901) != 250 {
		t.Fatalf("lines %d %v", z.lines("acme/catalog", 901), err)
	}
}
