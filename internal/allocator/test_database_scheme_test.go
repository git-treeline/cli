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
	cases := map[string]Verdict{
		// Scheme test names of a gone worktree. With database.name
		// {template}_{worktree} every one also reads as the development
		// database of a gone worktree (old_test, old_test_0, …): ambiguous.
		"bonnie_development_old_feature_test":   Ambiguous,
		"bonnie_development_old_feature_test_0": Ambiguous,
		"bonnie_development_old_feature_test-3": Ambiguous,
		// owned by a current worktree
		"bonnie_development_live_branch_test":   NotCandidate,
		"bonnie_development_live_branch_test_4": NotCandidate,
		// kept by a live allocation (name collision guard)
		"bonnie_development_kept_test_1": NotCandidate,
		// main checkout: never
		"bonnie_development":                   NotCandidate,
		"bonnie_test":                          NotCandidate,
		"bonnie_test_0":                        NotCandidate,
		"bonnie_development_test":              NotCandidate,
		"bonnie_development_test_2":            NotCandidate,
		"bonnie_development_bonnie_rails_test": NotCandidate,
		// not the scheme
		"bonnie_development_old_feature":         NotCandidate,
		"bonnie_development_old_feature_test_x":  NotCandidate,
		"bonnie_development_old_feature_testing": NotCandidate,
		"bonnie_development__test":               NotCandidate,
		"handmade_test":                          NotCandidate,
		"salt_development_old_test":              NotCandidate,
	}
	for db, want := range cases {
		if got := s.Classify(db, owned, keep); got != want {
			t.Errorf("Classify(%q) = %v, want %v", db, got, want)
		}
	}
}

// Finding: a living worktree's development database must never be read as
// another (gone) worktree's test database.
func TestTestDatabaseScheme_LiveDevDatabaseIsNeverACandidate(t *testing.T) {
	s, err := NewTestDatabaseScheme(schemeConfig(t, bonnieConfig), "bonnie-rails")
	if err != nil {
		t.Fatal(err)
	}
	// Worktrees fix-flaky-test and fix-flaky-test-2 exist; fix-flaky is gone.
	owned := map[string]bool{"fix_flaky_test": true, "fix_flaky_test_2": true}
	for _, db := range []string{"bonnie_development_fix_flaky_test", "bonnie_development_fix_flaky_test_2", "bonnie_development_fix_flaky_test_2_test"} {
		if got := s.Classify(db, owned, nil); got != NotCandidate {
			t.Errorf("Classify(%q) = %v: a living worktree's database listed", db, got)
		}
	}
	if !s.OwnedDevDatabase("bonnie_development_fix_flaky_test_2", owned) {
		t.Error("worker-suffixed name not read as the owned development database")
	}
}

func TestTestDatabaseScheme_UnambiguousSchemeIsOrphan(t *testing.T) {
	s, err := NewTestDatabaseScheme(schemeConfig(t, "project: app\ndatabase:\n  template: app_dev\n  name: \"{template}_{worktree}\"\n  extra:\n    test: \"test_{worktree}\"\n"), "app")
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Classify("test_gone_3", nil, nil); got != Orphan {
		t.Fatalf("Classify = %v", got)
	}
}

func TestTestDatabaseScheme_OwnTestName(t *testing.T) {
	s, err := NewTestDatabaseScheme(schemeConfig(t, bonnieConfig), "bonnie-rails")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, slug, primary string
		want                bool
	}{
		{"bonnie_development_feat_test", "feat", "bonnie_development_feat", true},
		{"bonnie_development_other_test", "feat", "bonnie_development_feat", false},
		{"bonnie_development_feat", "feat", "bonnie_development_feat", false},
		{"bonnie_development_test", "feat", "bonnie_development_feat", false},
		{"bonnie_test", "feat", "bonnie_development_feat", false},
		{"bonnie_development_bonnie_rails_test", "bonnie_rails", "bonnie_development_bonnie_rails", false},
		{"bonnie_development_feat_test", "", "bonnie_development_feat", false},
	}
	for _, c := range cases {
		if got := s.OwnTestName(c.name, c.slug, c.primary); got != c.want {
			t.Errorf("OwnTestName(%q, %q) = %v, want %v", c.name, c.slug, got, c.want)
		}
	}
	g := s.ReleaseGuard("fix_flaky", "bonnie_development_fix_flaky", map[string]bool{"fix_flaky_test": true})
	if g.RefuseName("bonnie_development_fix_flaky_test") != "" {
		t.Error("own test name refused")
	}
	for _, target := range []string{"bonnie_development_fix_flaky_test", "bonnie_development_fix_flaky_test_2"} {
		if g.RefuseTarget(target) == "" {
			t.Errorf("release would drop %q, the development database (or copy) of living fix-flaky-test", target)
		}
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
	// Shared or primary-equal test names identify no worktree, so release
	// and prune both refuse them.
	for _, extra := range []string{"\"{template}_test\"", "app_test", "\"{database}\""} {
		_, err = NewTestDatabaseScheme(schemeConfig(t, "project: app\ndatabase:\n  template: app_dev\n  extra:\n    test: "+extra+"\n"), "app")
		if !errors.Is(err, ErrNoTestScheme) {
			t.Errorf("extra.test %s: err = %v", extra, err)
		}
	}
	// A test database with no {worktree} anywhere names no worktree.
	_, err = NewTestDatabaseScheme(schemeConfig(t, "project: app\ndatabase:\n  template: app_dev\n  name: app_shared\n  extra:\n    test: app_shared_test\n"), "app")
	if !errors.Is(err, ErrNoTestScheme) {
		t.Fatalf("err = %v", err)
	}
}

const wildlifeConfig = "project: wildlife_platform\ndatabase:\n  adapter: postgresql\n  template: wildlife_platform_development\n  name: \"{template}_{worktree}\"\n  extra:\n    test: \"{project}_test_{worktree}\"\n"

// Finding (live, 0.63.0): the parallel_tests gem names worker copies by
// appending TEST_ENV_NUMBER with no separator, so trunk-develop's copy
// wildlife_platform_test_trunk_develop2 was read as the test database of an
// unowned worktree trunk_develop2 and listed as an orphan.
func TestTestDatabaseScheme_ParallelTestsCopies(t *testing.T) {
	s, err := NewTestDatabaseScheme(schemeConfig(t, wildlifeConfig), "wildlife_platform")
	if err != nil {
		t.Fatal(err)
	}
	owned := map[string]bool{"trunk_develop": true, "lush_orchard_8f94": true, "swift_ridge": true, "swift_ridge2": true}
	cases := map[string]Verdict{
		"wildlife_platform_test_trunk_develop":      NotCandidate,
		"wildlife_platform_test_trunk_develop2":     NotCandidate,
		"wildlife_platform_test_trunk_develop4":     NotCandidate,
		"wildlife_platform_test_lush_orchard_8f94":  NotCandidate,
		"wildlife_platform_test_lush_orchard_8f942": NotCandidate,
		"wildlife_platform_test_swift_ridge2":       NotCandidate,
		"wildlife_platform_test_swift_ridge23":      NotCandidate,
		"wildlife_platform_test":                    NotCandidate,
		"wildlife_platform_test2":                   NotCandidate,
		"wildlife_platform_test_wildlife_platform2": NotCandidate,
		// A gone worktree's test database and its copies.
		"wildlife_platform_test_old_thing":   Orphan,
		"wildlife_platform_test_old_thing2":  Orphan,
		"wildlife_platform_test_old_thing_3": Orphan,
		// --first-is-1 copies are kept too; 0 and leading zeros are not copies.
		"wildlife_platform_test_trunk_develop1":  NotCandidate,
		"wildlife_platform_test_trunk_develop0":  Orphan,
		"wildlife_platform_test_trunk_develop02": Orphan,
	}
	for db, want := range cases {
		if got := s.Classify(db, owned, nil); got != want {
			t.Errorf("Classify(%q) = %v, want %v", db, got, want)
		}
	}
	// A copy of an orphan is listed under a literal-suffix scheme too.
	b, err := NewTestDatabaseScheme(schemeConfig(t, bonnieConfig), "bonnie-rails")
	if err != nil {
		t.Fatal(err)
	}
	if got := b.Classify("bonnie_development_old_test2", nil, nil); got != Ambiguous {
		t.Errorf("Classify(bonnie_development_old_test2) = %v, want Ambiguous", got)
	}
	for _, db := range []string{"bonnie_development_test2", "bonnie_test3", "bonnie_development_live_test2"} {
		if got := b.Classify(db, map[string]bool{"live": true}, nil); got != NotCandidate {
			t.Errorf("Classify(%q) = %v, want NotCandidate", db, got)
		}
	}
}

func TestTestDatabaseScheme_ReleaseGuardParallelTestsCopies(t *testing.T) {
	s, err := NewTestDatabaseScheme(schemeConfig(t, wildlifeConfig), "wildlife_platform")
	if err != nil {
		t.Fatal(err)
	}
	both := map[string]bool{"swift_ridge": true, "swift_ridge2": true}
	g := s.ReleaseGuard("swift_ridge", "wildlife_platform_development_swift_ridge", both)
	for target, refuse := range map[string]bool{
		"wildlife_platform_test_swift_ridge":   false,
		"wildlife_platform_test_swift_ridge3":  false,
		"wildlife_platform_test_swift_ridge2":  true, // living swift-ridge2's own
		"wildlife_platform_test_swift_ridge22": true, // and its copy
	} {
		if got := g.RefuseTarget(target) != ""; got != refuse {
			t.Errorf("releasing swift-ridge: RefuseTarget(%q) refused=%v, want %v", target, got, refuse)
		}
	}
	// Without swift-ridge2 the copy is swift-ridge's to drop.
	alone := s.ReleaseGuard("swift_ridge", "wildlife_platform_development_swift_ridge", map[string]bool{"swift_ridge": true})
	if reason := alone.RefuseTarget("wildlife_platform_test_swift_ridge2"); reason != "" {
		t.Errorf("copy refused without a swift-ridge2 worktree: %s", reason)
	}
	// Releasing swift-ridge2 still drops its own exact name.
	own := s.ReleaseGuard("swift_ridge2", "wildlife_platform_development_swift_ridge2", both)
	if reason := own.RefuseTarget("wildlife_platform_test_swift_ridge2"); reason != "" {
		t.Errorf("own test database refused: %s", reason)
	}
	if own.RefuseTarget("wildlife_platform_test_swift_ridge") == "" {
		t.Error("releasing swift-ridge2 would drop swift-ridge's database")
	}
}
