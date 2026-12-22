package allocator

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/git-treeline/cli/internal/config"
)

func schemeConfig(t *testing.T, yml string) *config.ProjectConfig {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, config.ProjectConfigFile), []byte(yml), 0o600); err != nil {
		t.Fatal(err)
	}
	return config.LoadProjectConfigReadOnlyQuiet(dir)
}

const bonnieConfig = "project: bonnie\ndatabase:\n  adapter: postgresql\n  template: bonnie_development\n  name: \"{template}_{worktree}\"\n  extra:\n    test: \"{database}_test\"\n"

func TestTestDatabaseScheme_PositiveIdentification(t *testing.T) {
	s, err := NewTestDatabaseScheme(schemeConfig(t, bonnieConfig), "bonnie-rails")
	if err != nil {
		t.Fatal(err)
	}
	owned := map[string]bool{"live_branch": true}
	keep := map[string]bool{"bonnie_development_kept_test": true}
	cases := map[string]bool{
		// orphans: scheme name, unowned slug, plus both worker-copy forms
		"bonnie_development_old_feature_test":   true,
		"bonnie_development_old_feature_test_0": true,
		"bonnie_development_old_feature_test-3": true,
		"bonnie_development_x2_test_12":         true,
		// owned by a current worktree
		"bonnie_development_live_branch_test":   false,
		"bonnie_development_live_branch_test_4": false,
		// kept by a live allocation (name collision guard)
		"bonnie_development_kept_test_1": false,
		// main checkout: never
		"bonnie_development":                   false,
		"bonnie_test":                          false,
		"bonnie_test_0":                        false,
		"bonnie_development_test":              false,
		"bonnie_development_test_2":            false,
		"bonnie_development_bonnie_rails_test": false,
		// not the scheme
		"bonnie_development_old_feature":         false,
		"bonnie_development_old_feature_test_x":  false,
		"bonnie_development_old_feature_testing": false,
		"bonnie_development__test":               false,
		"handmade_test":                          false,
		"salt_development_old_test":              false,
	}
	for db, want := range cases {
		if got := s.Orphan(db, owned, keep); got != want {
			t.Errorf("Orphan(%q) = %v, want %v", db, got, want)
		}
	}
}

func TestTestDatabaseScheme_AmbiguousWorkerSuffixNeedsEveryReadingUnowned(t *testing.T) {
	// With {worktree} last, test_feat_2 reads as slug feat_2 or as worker 2
	// of slug feat. Either owner protects it.
	s, err := NewTestDatabaseScheme(schemeConfig(t, "project: app\ndatabase:\n  template: app_dev\n  extra:\n    test: \"test_{worktree}\"\n"), "app")
	if err != nil {
		t.Fatal(err)
	}
	if s.Orphan("test_feat_2", map[string]bool{"feat": true}, nil) {
		t.Fatal("worker copy of an owned slug's database treated as orphan")
	}
	if s.Orphan("test_feat_2", map[string]bool{"feat_2": true}, nil) {
		t.Fatal("owned slug feat_2 treated as orphan")
	}
	if !s.Orphan("test_feat_2", nil, nil) {
		t.Fatal("unowned scheme name not identified")
	}
}

func TestTestDatabaseScheme_RefusesWithoutDeclaredTestDatabase(t *testing.T) {
	_, err := NewTestDatabaseScheme(schemeConfig(t, "project: app\ndatabase:\n  template: app_dev\n  extra:\n    queue: \"{database}_queue\"\n"), "app")
	if !errors.Is(err, ErrNoTestScheme) {
		t.Fatalf("err = %v", err)
	}
	_, err = NewTestDatabaseScheme(schemeConfig(t, "project: app\ndatabase:\n  extra:\n    test: \"{database}_test\"\n"), "app")
	if err == nil {
		t.Fatal("scheme without a template accepted")
	}
	// A test database with no {worktree} anywhere names no worktree.
	_, err = NewTestDatabaseScheme(schemeConfig(t, "project: app\ndatabase:\n  template: app_dev\n  name: app_shared\n  extra:\n    test: app_shared_test\n"), "app")
	if !errors.Is(err, ErrNoTestScheme) {
		t.Fatalf("err = %v", err)
	}
}
