// SPDX-License-Identifier: BSD-2-Clause

package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/zalando/go-keyring"
)

func writeTemp(t *testing.T, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadValid(t *testing.T) {
	path := writeTemp(t, `
default_trackers = ["gh"]

[trackers.gh]
type = "github"
url = "https://api.github.com"
orgs = ["myorg"]

[trackers.rhbz]
type = "bugzilla"
url = "https://bugzilla.redhat.com"
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Trackers) != 2 {
		t.Errorf("expected 2 trackers, got %d", len(cfg.Trackers))
	}
}

func TestLoadUnknownKey(t *testing.T) {
	path := writeTemp(t, `
[trackers.gh]
type = "github"
url = "https://api.github.com"
orgs = ["myorg"]
bogus = "x"
`)
	if _, err := Load(path); err == nil {
		t.Fatal("expected error for unknown key")
	}
}

func TestValidateGithubRequiresScope(t *testing.T) {
	cfg := &Config{Trackers: map[string]TrackerConfig{
		"gh": {Type: "github", URL: "https://api.github.com"},
	}}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected error for github tracker without orgs/repos")
	}
}

func TestValidateGitlabRequiresScope(t *testing.T) {
	cfg := &Config{Trackers: map[string]TrackerConfig{
		"gl": {Type: "gitlab", URL: "https://gitlab.com"},
	}}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected error for gitlab tracker without groups/projects")
	}
}

func TestValidateJiraRequiresFlavor(t *testing.T) {
	cfg := &Config{Trackers: map[string]TrackerConfig{
		"jw": {Type: "jira", URL: "https://example.atlassian.net"},
	}}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected error for jira tracker without flavor")
	}
}

func TestValidateUnknownDefaultTracker(t *testing.T) {
	cfg := &Config{
		DefaultTrackers: []string{"nope"},
		Trackers:        map[string]TrackerConfig{},
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected error for default_trackers referring to undefined tracker")
	}
}

func TestValidateUnknownType(t *testing.T) {
	cfg := &Config{Trackers: map[string]TrackerConfig{
		"x": {Type: "roundup", URL: "https://bugs.example.org"},
	}}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected error for unknown tracker type")
	}
}

func TestValidateDebbugs(t *testing.T) {
	for _, typ := range []string{"debbugs", "bts"} {
		// Scope is optional: no packages, user or udd required.
		cfg := &Config{Trackers: map[string]TrackerConfig{
			"debian": {Type: typ, URL: "https://bugs.debian.org"},
		}}
		if err := cfg.Validate(); err != nil {
			t.Errorf("%s: unexpected error: %v", typ, err)
		}
	}
}

func TestValidateDebbugsRequiresURL(t *testing.T) {
	cfg := &Config{Trackers: map[string]TrackerConfig{
		"debian": {Type: "bts"},
	}}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected error for debbugs tracker without url")
	}
}

func TestValidateDebbugsUDDRequiresUser(t *testing.T) {
	cfg := &Config{Trackers: map[string]TrackerConfig{
		"debian": {Type: "debbugs", URL: "https://bugs.debian.org", UDD: true},
	}}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected error for udd = true without user")
	}
	cfg.Trackers["debian"] = TrackerConfig{
		Type: "debbugs", URL: "https://bugs.debian.org", UDD: true, User: "me@debian.org",
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("unexpected error for udd = true with user: %v", err)
	}
}

func TestLoadDebbugs(t *testing.T) {
	path := writeTemp(t, `
[trackers.debian]
type = "bts"
url = "https://bugs.debian.org"
user = "me@debian.org"
packages = ["linux", "src:apt"]
udd = true
udd_ignore_sponsor = false
ignore_pending = true
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	tc := cfg.Trackers["debian"]
	if tc.Type != "bts" || tc.User != "me@debian.org" {
		t.Errorf("got %+v", tc)
	}
	if len(tc.Packages) != 2 || tc.Packages[1] != "src:apt" {
		t.Errorf("packages: got %v", tc.Packages)
	}
	if !tc.UDD || !tc.IgnorePending {
		t.Errorf("udd/ignore_pending not decoded: %+v", tc)
	}
	if tc.UDDIgnoreSponsor == nil || *tc.UDDIgnoreSponsor {
		t.Errorf("udd_ignore_sponsor: got %v, want false", tc.UDDIgnoreSponsor)
	}
}

func TestResolveCredentialEnv(t *testing.T) {
	t.Setenv("BUGREP_TEST_TOKEN", "secret")
	v, err := ResolveCredential("BUGREP_TEST_TOKEN", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if v != "secret" {
		t.Errorf("got %q, want %q", v, "secret")
	}
}

func TestResolveCredentialEnvMissing(t *testing.T) {
	_ = os.Unsetenv("BUGREP_TEST_TOKEN_UNSET")
	if _, err := ResolveCredential("BUGREP_TEST_TOKEN_UNSET", nil, "", ""); err == nil {
		t.Fatal("expected error for unset environment variable")
	}
}

func TestResolveCredentialCmd(t *testing.T) {
	v, err := ResolveCredential("", []string{"echo", "hello"}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if v != "hello" {
		t.Errorf("got %q, want %q", v, "hello")
	}
}

func TestResolveCredentialKeyring(t *testing.T) {
	t.Cleanup(func() { keyringGet = keyring.Get })
	var gotService, gotAccount string
	keyringGet = func(service, account string) (string, error) {
		gotService, gotAccount = service, account
		return "secret-value", nil
	}

	v, err := ResolveCredential("", nil, "bugrep/redmine", "")
	if err != nil {
		t.Fatal(err)
	}
	if v != "secret-value" {
		t.Errorf("got %q, want %q", v, "secret-value")
	}
	if gotService != "bugrep" || gotAccount != "redmine" {
		t.Errorf("got service=%q account=%q, want service=%q account=%q", gotService, gotAccount, "bugrep", "redmine")
	}
}

func TestResolveCredentialKeyringNoSlashDefaultsService(t *testing.T) {
	t.Cleanup(func() { keyringGet = keyring.Get })
	var gotService, gotAccount string
	keyringGet = func(service, account string) (string, error) {
		gotService, gotAccount = service, account
		return "x", nil
	}

	if _, err := ResolveCredential("", nil, "redmine", ""); err != nil {
		t.Fatal(err)
	}
	if gotService != "bugrep" || gotAccount != "redmine" {
		t.Errorf("got service=%q account=%q, want service=%q account=%q", gotService, gotAccount, "bugrep", "redmine")
	}
}

func TestResolveCredentialKeyringError(t *testing.T) {
	t.Cleanup(func() { keyringGet = keyring.Get })
	keyringGet = func(service, account string) (string, error) {
		return "", keyring.ErrNotFound
	}
	if _, err := ResolveCredential("", nil, "bugrep/redmine", ""); err == nil {
		t.Fatal("expected error when the keyring item isn't found")
	}
}

func TestResolveCredentialLiteral(t *testing.T) {
	v, err := ResolveCredential("", nil, "", "literal-value")
	if err != nil {
		t.Fatal(err)
	}
	if v != "literal-value" {
		t.Errorf("got %q, want %q", v, "literal-value")
	}
}

func TestValidateConcurrency(t *testing.T) {
	for _, c := range []struct {
		value   int
		wantErr bool
	}{{-1, true}, {0, false}, {1, false}, {4, false}, {16, false}, {17, true}} {
		cfg := &Config{Trackers: map[string]TrackerConfig{
			"bz": {Type: "bugzilla", URL: "https://bugzilla.example.org", Concurrency: c.value},
		}}
		if err := cfg.Validate(); (err != nil) != c.wantErr {
			t.Errorf("concurrency = %d: err = %v, wantErr %v", c.value, err, c.wantErr)
		}
	}
}

func TestWorkers(t *testing.T) {
	if got := (TrackerConfig{}).Workers(); got != 4 {
		t.Errorf("unset concurrency: Workers() = %d, want 4", got)
	}
	if got := (TrackerConfig{Concurrency: 1}).Workers(); got != 1 {
		t.Errorf("concurrency = 1: Workers() = %d, want 1", got)
	}
}
