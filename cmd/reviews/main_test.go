package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestDefaultDBPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	got := defaultDBPath()
	want := filepath.Join(home, ".reviews", "reviews.db")
	if got != want {
		t.Fatalf("defaultDBPath() = %q, want %q", got, want)
	}
}

func writeConfig(t *testing.T, contents string) {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}
	dir := filepath.Join(home, ".reviews")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(contents), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
}

func TestLoadConfig(t *testing.T) {
	t.Run("no config file returns nil", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)

		if got := loadConfig(); got != nil {
			t.Fatalf("loadConfig() = %v, want nil", got)
		}
	})

	t.Run("valid org returns single element", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		writeConfig(t, `{"org":"acme"}`)

		got := loadConfig()
		want := []string{"acme"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("loadConfig() = %v, want %v", got, want)
		}
	})

	t.Run("empty org treated as absent", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		writeConfig(t, `{"org":""}`)

		if got := loadConfig(); got != nil {
			t.Fatalf("loadConfig() = %v, want nil", got)
		}
	})

	t.Run("missing org key treated as absent", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		writeConfig(t, `{}`)

		if got := loadConfig(); got != nil {
			t.Fatalf("loadConfig() = %v, want nil", got)
		}
	})

	t.Run("invalid json returns nil without panic", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		writeConfig(t, `not json`)

		if got := loadConfig(); got != nil {
			t.Fatalf("loadConfig() = %v, want nil", got)
		}
	})
}

func TestParseOrgs(t *testing.T) {
	t.Run("no config and env unset returns nil", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("GITHUB_ORGS", "")

		if got := parseOrgs(); got != nil {
			t.Fatalf("parseOrgs() = %v, want nil", got)
		}
	})

	t.Run("no config parses messy env var", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("GITHUB_ORGS", "acme,, bar ,")

		got := parseOrgs()
		want := []string{"acme", "bar"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("parseOrgs() = %v, want %v", got, want)
		}
	})

	t.Run("config file wins over env var", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		writeConfig(t, `{"org":"acme"}`)
		t.Setenv("GITHUB_ORGS", "should-not-win")

		got := parseOrgs()
		want := []string{"acme"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("parseOrgs() = %v, want %v (config should beat env)", got, want)
		}
	})

	t.Run("empty config falls through to env var", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		writeConfig(t, `{"org":""}`)
		t.Setenv("GITHUB_ORGS", "envorg")

		got := parseOrgs()
		want := []string{"envorg"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("parseOrgs() = %v, want %v", got, want)
		}
	})
}
