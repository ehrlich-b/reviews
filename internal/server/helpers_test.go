package server

import (
	"strings"
	"testing"
	"time"
)

func TestReltime(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name string
		iso  string
		want string
	}{
		{"empty", "", ""},
		{"unparseable_passes_through", "not-a-rfc3339-time", "not-a-rfc3339-time"},
		{"under_a_minute", now.Add(-30 * time.Second).Format(time.RFC3339), "just now"},
		{"exactly_one_minute", now.Add(-time.Minute).Format(time.RFC3339), "1m ago"},
		{"two_minutes", now.Add(-2 * time.Minute).Format(time.RFC3339), "2m ago"},
		{"fifty_nine_minutes", now.Add(-59 * time.Minute).Format(time.RFC3339), "59m ago"},
		{"exactly_one_hour", now.Add(-time.Hour).Format(time.RFC3339), "1h ago"},
		{"five_hours", now.Add(-5 * time.Hour).Format(time.RFC3339), "5h ago"},
		{"twenty_three_hours", now.Add(-23 * time.Hour).Format(time.RFC3339), "23h ago"},
		{"exactly_one_day", now.Add(-24 * time.Hour).Format(time.RFC3339), "1d ago"},
		{"two_days", now.Add(-50 * time.Hour).Format(time.RFC3339), "2d ago"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := reltime(tt.iso); got != tt.want {
				t.Errorf("reltime(%q) = %q, want %q", tt.iso, got, tt.want)
			}
		})
	}
}

func TestShortRepo(t *testing.T) {
	tests := []struct {
		name string
		repo string
		want string
	}{
		{"owner_slash_repo", "owner/repo", "repo"},
		{"nested_path_kept", "owner/a/b", "a/b"},
		{"no_slash_unchanged", "norepo", "norepo"},
		{"empty", "", ""},
		{"only_slash", "/", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := shortRepo(tt.repo); got != tt.want {
				t.Errorf("shortRepo(%q) = %q, want %q", tt.repo, got, tt.want)
			}
		})
	}
}

func TestCiClassAndCiLabel(t *testing.T) {
	s := func(v string) *string { return &v }
	tests := []struct {
		name      string
		status    *string
		wantClass string
		wantLabel string
	}{
		{"nil", nil, "", ""},
		{"success", s("success"), "ci-pass", "CI pass"},
		{"failure", s("failure"), "ci-fail", "CI fail"},
		{"error_same_as_failure", s("error"), "ci-fail", "CI fail"},
		{"pending", s("pending"), "ci-pending", "CI pending"},
		{"unrecognized", s("cancelled"), "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ciClass(tt.status); got != tt.wantClass {
				t.Errorf("ciClass(%v) = %q, want %q", tt.status, got, tt.wantClass)
			}
			if got := ciLabel(tt.status); got != tt.wantLabel {
				t.Errorf("ciLabel(%v) = %q, want %q", tt.status, got, tt.wantLabel)
			}
		})
	}
}

func TestDeref(t *testing.T) {
	s := func(v string) *string { return &v }
	tests := []struct {
		name string
		in   *string
		want string
	}{
		{"nil", nil, ""},
		{"value", s("hello"), "hello"},
		{"empty_string", s(""), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := deref(tt.in); got != tt.want {
				t.Errorf("deref(%v) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestPluralize(t *testing.T) {
	tests := []struct {
		name     string
		n        int
		singular string
		want     string
	}{
		{"one", 1, "PR", "1 PR"},
		{"zero_pluralizes", 0, "PR", "0 PRs"},
		{"two", 2, "PR", "2 PRs"},
		{"negative_pluralizes", -1, "PR", "-1 PRs"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := pluralize(tt.n, tt.singular); got != tt.want {
				t.Errorf("pluralize(%d, %q) = %q, want %q", tt.n, tt.singular, got, tt.want)
			}
		})
	}
}

func TestLoc(t *testing.T) {
	tests := []struct {
		name      string
		additions int
		deletions int
		want      string
	}{
		{"both_zero", 0, 0, ""},
		{"additions_only", 10, 0, "+10/-0"},
		{"both_nonzero", 10, 5, "+10/-5"},
		{"deletions_only", 0, 3, "+0/-3"},
		{"zero_total_negative_deletions", 3, -3, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := loc(tt.additions, tt.deletions); got != tt.want {
				t.Errorf("loc(%d, %d) = %q, want %q", tt.additions, tt.deletions, got, tt.want)
			}
		})
	}
}

func TestUserInJSONList(t *testing.T) {
	s := func(v string) *string { return &v }
	alice := `["alice","bob"]`
	tests := []struct {
		name string
		list *string
		user string
		want bool
	}{
		{"nil_list", nil, "alice", false},
		{"nil_list_empty_user", nil, "", false},
		{"empty_user_guarded_even_if_list_has_empty", s(`[""]`), "", false},
		{"not_json", s("not json"), "alice", false},
		{"wrong_shape_number", s("42"), "alice", false},
		{"wrong_shape_object", s(`{"a":1}`), "alice", false},
		{"contains_user", s(alice), "alice", true},
		{"contains_other_user", s(alice), "bob", true},
		{"missing_user", s(alice), "carol", false},
		{"empty_list", s(`[]`), "alice", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := userInJSONList(tt.list, tt.user); got != tt.want {
				t.Errorf("userInJSONList(%v, %q) = %v, want %v", tt.list, tt.user, got, tt.want)
			}
		})
	}
}

func TestApprovedBy(t *testing.T) {
	s := func(v string) *string { return &v }
	if !approvedBy(s(`["alice"]`), "alice") {
		t.Errorf("approvedBy with matching approver = false, want true")
	}
	if approvedBy(s(`["alice"]`), "bob") {
		t.Errorf("approvedBy with non-matching approver = true, want false")
	}
	if approvedBy(nil, "alice") {
		t.Errorf("approvedBy with nil list = true, want false")
	}
}

func TestViewerEngaged(t *testing.T) {
	s := func(v string) *string { return &v }
	if !viewerEngaged(s(`["alice"]`), "alice") {
		t.Errorf("viewerEngaged with matching user = false, want true")
	}
	if viewerEngaged(s(`["alice"]`), "bob") {
		t.Errorf("viewerEngaged with non-matching user = true, want false")
	}
	if viewerEngaged(nil, "alice") {
		t.Errorf("viewerEngaged with nil list = true, want false")
	}
}

func TestEmitGaugeAndEmitCounter(t *testing.T) {
	tests := []struct {
		name   string
		kind   string
		nameIn string
		help   string
		want   string
	}{
		{"gauge", "gauge", "foo_metric", "Foo help", "# HELP foo_metric Foo help\n# TYPE foo_metric gauge\n"},
		{"counter", "counter", "bar_metric", "Bar help", "# HELP bar_metric Bar help\n# TYPE bar_metric counter\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var b strings.Builder
			if tt.kind == "gauge" {
				emitGauge(&b, tt.nameIn, tt.help)
			} else {
				emitCounter(&b, tt.nameIn, tt.help)
			}
			if got := b.String(); got != tt.want {
				t.Errorf("emit result = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestEscapeLabel(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"empty", "", ""},
		{"plain", "simple", "simple"},
		{"backslash", `a\b`, `a\\b`},
		{"double_quote", `a"b`, `a\"b`},
		{"newline", "a\nb", `a\nb`},
		// Order regression: with backslash replaced before quote (as the real
		// implementation does) input `\"` yields `\\\"`. If quote were escaped
		// first, the resulting backslash would then be doubled, giving `\\\\"`.
		{"backslash_then_quote_order", `\"`, `\\\"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := escapeLabel(tt.in); got != tt.want {
				t.Errorf("escapeLabel(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}
