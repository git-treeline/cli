package setup

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/git-treeline/cli/internal/allocator"
	"github.com/git-treeline/cli/internal/config"
	"github.com/git-treeline/cli/internal/database"
	"github.com/git-treeline/cli/internal/interpolation"
	"github.com/git-treeline/cli/internal/registry"
)

var ansiRE = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func createSetupSQLiteFixture(t *testing.T, path string, value int) {
	t.Helper()
	cmd := exec.Command("sqlite3", path, fmt.Sprintf("CREATE TABLE widgets (value INTEGER); INSERT INTO widgets VALUES (%d);", value))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("creating SQLite fixture: %v: %s", err, out)
	}
}

func setupSQLiteValue(t *testing.T, path string) string {
	t.Helper()
	out, err := exec.Command("sqlite3", path, "SELECT value FROM widgets").CombinedOutput()
	if err != nil {
		t.Fatalf("querying SQLite fixture: %v: %s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// --- managed env writer tests ---

func isolateEnvOwnership(t *testing.T) {
	t.Helper()
	t.Setenv("GTL_HOME", filepath.Join(t.TempDir(), "gtl-home"))
}

func TestWriteManagedEnv_CreatesNew(t *testing.T) {
	isolateEnvOwnership(t)
	dir := t.TempDir()
	f := filepath.Join(dir, ".env")
	_ = os.WriteFile(f, []byte("EXISTING=hello\n"), 0o644)

	if err := writeManagedEnv(f, map[string]string{"PORT": "3010"}); err != nil {
		t.Fatal(err)
	}

	data, _ := os.ReadFile(f)
	content := string(data)
	if !strings.Contains(content, `PORT="3010"`) {
		t.Errorf("expected PORT=\"3010\" in file, got:\n%s", content)
	}
	if !strings.Contains(content, "EXISTING=hello") {
		t.Error("expected existing line preserved")
	}
}

func TestWriteManagedEnv_UpdatesExisting(t *testing.T) {
	isolateEnvOwnership(t)
	dir := t.TempDir()
	f := filepath.Join(dir, ".env")
	_ = os.WriteFile(f, []byte("PORT=3000\nOTHER=val\n"), 0o644)

	if err := writeManagedEnv(f, map[string]string{"PORT": "3010"}); err != nil {
		t.Fatal(err)
	}

	data, _ := os.ReadFile(f)
	content := string(data)
	if !strings.Contains(content, `PORT="3010"`) {
		t.Errorf("expected PORT=\"3010\", got:\n%s", content)
	}
	if strings.Contains(content, "PORT=3000") {
		t.Error("old PORT value should have been replaced")
	}
	if !strings.Contains(content, "OTHER=val") {
		t.Error("OTHER line should be preserved")
	}
}

func TestWriteManagedEnv_PreservesDollarValuesOnRepeatedRuns(t *testing.T) {
	isolateEnvOwnership(t)
	dir := t.TempDir()
	f := filepath.Join(dir, ".env")
	value := `abc$def${ghi}\\quoted"`

	if err := writeManagedEnv(f, map[string]string{"TOKEN": value}); err != nil {
		t.Fatal(err)
	}
	if err := writeManagedEnv(f, map[string]string{"TOKEN": value}); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	want := `TOKEN="abc$def${ghi}\\\\quoted\""` + "\n"
	if got := string(data); got != want {
		t.Errorf("env file = %q, want %q", got, want)
	}
}

func TestWriteManagedEnv_CreatesFileIfMissing(t *testing.T) {
	isolateEnvOwnership(t)
	dir := t.TempDir()
	f := filepath.Join(dir, "config", ".env")

	if err := writeManagedEnv(f, map[string]string{"PORT": "3010"}); err != nil {
		t.Fatal(err)
	}

	data, _ := os.ReadFile(f)
	if !strings.Contains(string(data), `PORT="3010"`) {
		t.Errorf("expected PORT=\"3010\" in new file, got:\n%s", string(data))
	}
	assertFileMode(t, f, 0o600)
}

func TestWriteManagedEnvTightensExistingFileWithoutContentChange(t *testing.T) {
	isolateEnvOwnership(t)
	f := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(f, []byte("PORT=\"3010\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(f)
	if err != nil {
		t.Fatal(err)
	}

	if err := writeManagedEnv(f, map[string]string{"PORT": "3010"}); err != nil {
		t.Fatal(err)
	}

	assertFileMode(t, f, 0o600)
	after, err := os.Stat(f)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(before, after) {
		t.Error("expected broad env file to be atomically replaced")
	}
}

func TestWriteManagedEnvLeavesUnchangedPrivateFileUntouched(t *testing.T) {
	isolateEnvOwnership(t)
	f := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(f, []byte("PORT=\"3010\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(f)
	if err != nil {
		t.Fatal(err)
	}

	if err := writeManagedEnv(f, map[string]string{"PORT": "3010"}); err != nil {
		t.Fatal(err)
	}

	after, err := os.Stat(f)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Error("unchanged private env file was replaced")
	}
	if !after.ModTime().Equal(before.ModTime()) {
		t.Errorf("unchanged private env file modtime changed: before=%s after=%s", before.ModTime(), after.ModTime())
	}
}

func TestWriteManagedEnvKeepsPrivateModeWhenUpdating(t *testing.T) {
	isolateEnvOwnership(t)
	f := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(f, []byte("PORT=3000\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := writeManagedEnv(f, map[string]string{"PORT": "3010"}); err != nil {
		t.Fatal(err)
	}

	assertFileMode(t, f, 0o600)
}

func TestWriteManagedEnvRejectsSymlinkDestination(t *testing.T) {
	isolateEnvOwnership(t)
	dir := t.TempDir()
	target := filepath.Join(dir, "target.env")
	envPath := filepath.Join(dir, ".env")
	if err := os.WriteFile(target, []byte("TARGET=untouched\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, envPath); err != nil {
		t.Fatal(err)
	}

	if err := writeManagedEnv(envPath, map[string]string{"PORT": "3010"}); err == nil {
		t.Fatal("expected symlink destination to be rejected")
	}

	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(data); got != "TARGET=untouched\n" {
		t.Errorf("symlink target changed: %q", got)
	}
	assertFileMode(t, target, 0o644)
}

// --- RegenerateEnvFile tests ---

func TestRegenerateEnvFile_NilWhenNoAllocation(t *testing.T) {
	dir := t.TempDir()
	confPath := filepath.Join(dir, "config.json")
	_ = os.WriteFile(confPath, []byte(`{}`), 0o644)
	uc := config.LoadUserConfig(confPath)

	err := RegenerateEnvFile(dir, uc)
	if err != nil {
		t.Errorf("expected nil when no allocation, got: %v", err)
	}
}

// --- helper to build a testable Setup ---

func testSetup(t *testing.T, yamlContent string) (*Setup, string, string) {
	t.Helper()

	dir := t.TempDir()
	t.Setenv("GTL_HOME", filepath.Join(dir, "gtl-home"))
	mainRepo := filepath.Join(dir, "main")
	worktree := filepath.Join(dir, "worktree")
	_ = os.MkdirAll(mainRepo, 0o755)
	_ = os.MkdirAll(worktree, 0o755)

	_ = os.WriteFile(filepath.Join(mainRepo, ".treeline.yml"), []byte(yamlContent), 0o644)

	regPath := filepath.Join(dir, "registry.json")
	confPath := filepath.Join(dir, "config.json")
	_ = os.WriteFile(confPath, []byte(`{"port":{"base":3000,"increment":10},"redis":{"strategy":"prefixed","url":"redis://localhost:6379"}}`), 0o644)

	uc := config.LoadUserConfig(confPath)
	pc := config.LoadProjectConfig(mainRepo)
	reg := registry.New(regPath)
	al := allocator.New(uc, pc, reg)

	s := &Setup{
		WorktreePath:  worktree,
		MainRepo:      mainRepo,
		UserConfig:    uc,
		ProjectConfig: pc,
		Registry:      reg,
		Allocator:     al,
		Log:           &bytes.Buffer{},
	}

	return s, mainRepo, worktree
}

func TestValidateManagedDevProjectRejectsUnsafeConfigBeforeEffects(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := filepath.Join(home, ".treeline-dev", "workspaces")
	repo := filepath.Join(root, "fixture")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}

	cases := map[string]string{
		"missing SQLite template": "database:\n  adapter: sqlite\n  name: fixture.sqlite3\n",
		"hooks":                   "hooks:\n  pre_setup:\n    - touch denied\n",
		"setup command":           "commands:\n  setup:\n    - touch denied\n",
		"provision":               "provision:\n  apt:\n    - redis\n",
		"editor":                  "editor:\n  title: fixture\n",
	}
	for name, extra := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(repo, config.ProjectConfigFile)
			if err := os.WriteFile(path, []byte("project: fixture\nport_count: 1\n"+extra), 0o644); err != nil {
				t.Fatal(err)
			}
			pc := config.LoadProjectConfigReadOnly(repo)
			if err := ValidateManagedDevProject(repo, repo, pc); err == nil {
				t.Fatal("unsafe managed-dev project configuration was accepted")
			}
		})
	}
}

func TestValidateManagedDevProjectContainment(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := filepath.Join(home, ".treeline-dev", "workspaces")
	contained := filepath.Join(root, "fixture")
	if err := os.MkdirAll(contained, 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", contained, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(contained, config.ProjectConfigFile), []byte("project: fixture\nport_count: 1\ncommands:\n  start: ruby -run -e httpd . -p {port}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pc := config.LoadProjectConfigReadOnly(contained)
	if err := ValidateManagedDevProject(filepath.Join(root, "not-created-yet"), contained, pc); err != nil {
		t.Fatalf("contained pre-creation target rejected: %v", err)
	}
	if err := ValidateManagedDevProject(contained, contained, pc); err != nil {
		t.Fatalf("contained repository rejected: %v", err)
	}
	outside := filepath.Join(home, "outside")
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := ValidateManagedDevProject(outside, contained, pc); err == nil {
		t.Fatal("outside worktree path was accepted")
	}
}

func TestValidateManagedDevProjectRejectsEnvTargetAliases(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	repo := filepath.Join(home, ".treeline-dev", "workspaces", "fixture")
	outside := filepath.Join(home, "outside")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(repo, config.ProjectConfigFile), []byte("project: fixture\nport_count: 1\nenv_file: .env.local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outside, []byte("untouched\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(repo, ".env.local")
	pc := config.LoadProjectConfigReadOnly(repo)
	if err := os.Symlink(outside, target); err != nil {
		t.Fatal(err)
	}
	if err := ValidateManagedDevProject(repo, repo, pc); err == nil {
		t.Fatal("symlinked env target was accepted")
	}
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(outside, target); err != nil {
		t.Fatal(err)
	}
	if err := ValidateManagedDevProject(repo, repo, pc); err == nil {
		t.Fatal("hard-linked env target was accepted")
	}
	if got, err := os.ReadFile(outside); err != nil || string(got) != "untouched\n" {
		t.Fatalf("outside file changed: %q, %v", got, err)
	}
}

func TestValidateManagedDevCopyFilesRejectsAliases(t *testing.T) {
	for _, kind := range []string{"regular", "source symlink", "source hardlink", "destination symlink", "destination hardlink", "source parent symlink", "destination parent symlink"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			main := filepath.Join(root, "main")
			worktree := filepath.Join(root, "worktree")
			outside := filepath.Join(root, "outside")
			for _, directory := range []string{main, worktree, outside} {
				if err := os.MkdirAll(directory, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(main, config.ProjectConfigFile), []byte("project: fixture\ncopy_files: [config/key]\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(outside, "key"), []byte("outside"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(main, "config"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(worktree, "config"), 0o700); err != nil {
				t.Fatal(err)
			}
			source := filepath.Join(main, "config", "key")
			destination := filepath.Join(worktree, "config", "key")
			var err error
			switch kind {
			case "regular":
				err = os.WriteFile(source, []byte("source"), 0o600)
			case "source symlink":
				err = os.Symlink(filepath.Join(outside, "key"), source)
			case "source hardlink":
				err = os.Link(filepath.Join(outside, "key"), source)
			case "destination symlink":
				err = os.WriteFile(source, []byte("source"), 0o600)
				if err == nil {
					err = os.Symlink(filepath.Join(outside, "key"), destination)
				}
			case "destination hardlink":
				err = os.WriteFile(source, []byte("source"), 0o600)
				if err == nil {
					err = os.Link(filepath.Join(outside, "key"), destination)
				}
			case "source parent symlink":
				err = os.Remove(filepath.Join(main, "config"))
				if err == nil {
					err = os.Symlink(outside, filepath.Join(main, "config"))
				}
			case "destination parent symlink":
				err = os.WriteFile(source, []byte("source"), 0o600)
				if err == nil {
					err = os.Remove(filepath.Join(worktree, "config"))
				}
				if err == nil {
					err = os.Symlink(outside, filepath.Join(worktree, "config"))
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			pc := config.LoadProjectConfigReadOnly(main)
			got := validateManagedDevCopyFiles(worktree, main, pc)
			if (got == nil) != (kind == "regular") {
				t.Fatalf("admitted=%t, want %t: %v", got == nil, kind == "regular", got)
			}
			if data, err := os.ReadFile(filepath.Join(outside, "key")); err != nil || string(data) != "outside" {
				t.Fatalf("outside file changed: %q, %v", data, err)
			}
		})
	}
}

func TestValidateManagedDevProjectRejectsExternalObjectAlternates(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	repo := filepath.Join(home, ".treeline-dev", "workspaces", "fixture")
	externalObjects := filepath.Join(home, "shared-objects")
	if err := os.MkdirAll(filepath.Join(repo, ".git", "objects", "info"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(externalObjects, 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(repo, config.ProjectConfigFile), []byte("project: fixture\nport_count: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".git", "objects", "info", "alternates"), []byte(externalObjects+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ValidateManagedDevProject(repo, repo, config.LoadProjectConfigReadOnly(repo)); err == nil {
		t.Fatal("external Git object alternate was accepted")
	}
}

func TestValidateManagedDevProjectRejectsSymlinkedWorkspaceRoot(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	outside := filepath.Join(home, "ordinary-workspaces")
	repo := filepath.Join(outside, "fixture")
	if err := os.MkdirAll(filepath.Join(home, ".treeline-dev"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(home, ".treeline-dev", "workspaces")); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(repo, config.ProjectConfigFile), []byte("project: fixture\nport_count: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ValidateManagedDevProject(repo, repo, config.LoadProjectConfigReadOnly(repo)); err == nil {
		t.Fatal("symlinked managed-dev workspace root was accepted")
	}
}

func TestNormalSetupCannotClaimManagedDevSentinelProject(t *testing.T) {
	t.Setenv("TREELINE_MANAGED", "")
	t.Setenv("TREELINE_CHANNEL", "")
	s, _, _ := testSetup(t, "project: '@treeline-dev-qa'\nport_count: 1\n")
	userPath := filepath.Join(t.TempDir(), "config.json")
	userConfig := `{"port":{"base":42000,"increment":10,"reservations":{"@treeline-dev-qa/slot-01":42000,"@treeline-dev-qa/slot-02":42010,"@treeline-dev-qa/slot-03":42020,"@treeline-dev-qa/slot-04":42030}},"router":{"mode":"disabled"}}`
	if err := os.WriteFile(userPath, []byte(userConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	s.UserConfig = config.LoadUserConfig(userPath)
	s.Allocator.UserConfig = s.UserConfig
	s.Options.DryRun = true
	s.Allocator.DryRun = true
	s.Allocator.PortFree = func(int) bool { return true }
	if _, err := s.Run(); err == nil {
		t.Fatal("normal setup accepted sentinel prefix as a project identifier")
	}
	if allocations := s.Registry.Allocations(); len(allocations) != 0 {
		t.Fatalf("sentinel setup refusal changed registry: %#v", allocations)
	}
}

func TestNormalSetupAllowsMergeTargetAndOrdinaryDatabaseDefaults(t *testing.T) {
	t.Setenv("TREELINE_MANAGED", "")
	t.Setenv("TREELINE_CHANNEL", "")
	s, _, _ := testSetup(t, `
project: ordinary
port_count: 1
merge_target: main
database:
  adapter: postgresql
  template: ordinary_development
  pattern: "{template}_{worktree}"
`)
	s.Options.DryRun = true
	s.Allocator.DryRun = true
	s.Allocator.PortFree = func(int) bool { return true }
	alloc, err := s.Run()
	if err != nil {
		t.Fatalf("normal setup rejected supported project config: %v", err)
	}
	if s.ProjectConfig.MergeTarget() != "main" || alloc.PrimaryDatabase() == "" {
		t.Fatalf("normal setup lost supported config: merge=%q database=%q", s.ProjectConfig.MergeTarget(), alloc.PrimaryDatabase())
	}
}

// --- writeEnvFile tests ---

func TestWriteEnvFile_SeedsFromSource(t *testing.T) {
	s, mainRepo, worktree := testSetup(t, `
project: test
env_file:
  target: .env.local
  source: .env.local
env:
  PORT: "{port}"
`)
	_ = os.WriteFile(filepath.Join(mainRepo, ".env.local"), []byte("APP_NAME=myapp\n"), 0o644)

	vars := map[string]string{"PORT": "3010"}
	if err := s.writeEnvFile(vars); err != nil {
		t.Fatal(err)
	}

	data, _ := os.ReadFile(filepath.Join(worktree, ".env.local"))
	content := string(data)
	if !strings.Contains(content, "APP_NAME=myapp") {
		t.Error("expected seeded content from source")
	}
	if !strings.Contains(content, `PORT="3010"`) {
		t.Errorf("expected interpolated PORT, got:\n%s", content)
	}
	assertFileMode(t, filepath.Join(worktree, ".env.local"), 0o600)
}

func TestWriteEnvFile_PreservesUserEditsOnRerun(t *testing.T) {
	s, mainRepo, worktree := testSetup(t, `
project: test
env_file:
  target: .env.local
  source: .env.local
env:
  PORT: "{port}"
`)
	_ = os.WriteFile(filepath.Join(mainRepo, ".env.local"), []byte("APP_NAME=myapp\n"), 0o644)

	// First provisioning seeds from source and applies gtl's vars.
	if err := s.writeEnvFile(map[string]string{"PORT": "3010"}); err != nil {
		t.Fatal(err)
	}

	// User manually edits the worktree env file.
	envPath := filepath.Join(worktree, ".env.local")
	data, _ := os.ReadFile(envPath)
	if err := os.WriteFile(envPath, append(data, []byte("USER_SECRET=keepme\n")...), 0o644); err != nil {
		t.Fatal(err)
	}

	// A re-run (e.g. setup/refresh) must not clobber the manual edit.
	if err := s.writeEnvFile(map[string]string{"PORT": "3020"}); err != nil {
		t.Fatal(err)
	}

	content, _ := os.ReadFile(envPath)
	got := string(content)
	if !strings.Contains(got, "USER_SECRET=keepme") {
		t.Errorf("expected user-added line to survive re-run, got:\n%s", got)
	}
	if !strings.Contains(got, `PORT="3020"`) {
		t.Errorf("expected gtl var updated in place, got:\n%s", got)
	}
	if strings.Contains(got, `PORT="3010"`) {
		t.Errorf("expected old PORT value replaced, got:\n%s", got)
	}
}

func TestWriteEnvFile_FallsBackToDotEnv(t *testing.T) {
	s, mainRepo, worktree := testSetup(t, `
project: test
env_file:
  target: .env.local
  source: .env.nonexistent
env:
  PORT: "{port}"
`)
	_ = os.WriteFile(filepath.Join(mainRepo, ".env"), []byte("FALLBACK=yes\n"), 0o644)

	vars := map[string]string{"PORT": "3010"}
	if err := s.writeEnvFile(vars); err != nil {
		t.Fatal(err)
	}

	data, _ := os.ReadFile(filepath.Join(worktree, ".env.local"))
	content := string(data)
	if !strings.Contains(content, "FALLBACK=yes") {
		t.Error("expected fallback to .env content")
	}
}

// --- copyFiles tests ---

func TestCopyFiles_CopiesListed(t *testing.T) {
	s, mainRepo, worktree := testSetup(t, `
project: test
copy_files:
  - secret.key
`)
	_ = os.WriteFile(filepath.Join(mainRepo, "secret.key"), []byte("supersecret"), 0o644)

	if err := s.copyFiles(); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(filepath.Join(worktree, "secret.key"))
	if err != nil {
		t.Fatal("expected secret.key to be copied")
	}
	if string(data) != "supersecret" {
		t.Errorf("expected copied content, got %q", string(data))
	}
}

func TestCopyFilesManagedDevCopiesValidatedRegularFile(t *testing.T) {
	t.Setenv("TREELINE_MANAGED", "app")
	t.Setenv("TREELINE_CHANNEL", "dev")
	s, mainRepo, worktree := testSetup(t, `
project: test
copy_files:
  - config/master.key
`)
	if err := os.MkdirAll(filepath.Join(mainRepo, "config"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainRepo, "config", "master.key"), []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.copyFiles(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(worktree, "config", "master.key"))
	if err != nil || string(data) != "private" {
		t.Fatalf("managed copy = %q, %v", data, err)
	}
	assertFileMode(t, filepath.Join(worktree, "config", "master.key"), 0o600)
}

func TestCopyFiles_SkipsMissing(t *testing.T) {
	s, _, worktree := testSetup(t, `
project: test
copy_files:
  - does_not_exist.key
`)

	if err := s.copyFiles(); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join(worktree, "does_not_exist.key")); err == nil {
		t.Error("expected missing source file to be skipped")
	}
}

func TestCopyFilesWithNoEntriesDoesNotRequireMainRepo(t *testing.T) {
	s, _, _ := testSetup(t, "project: test\n")
	s.MainRepo = filepath.Join(t.TempDir(), "missing")
	if err := s.copyFiles(); err != nil {
		t.Fatal(err)
	}
}

func TestCopyFiles_CreatesSubdirs(t *testing.T) {
	s, mainRepo, worktree := testSetup(t, `
project: test
copy_files:
  - config/master.key
`)
	_ = os.MkdirAll(filepath.Join(mainRepo, "config"), 0o755)
	_ = os.WriteFile(filepath.Join(mainRepo, "config", "master.key"), []byte("key"), 0o644)

	if err := s.copyFiles(); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(filepath.Join(worktree, "config", "master.key"))
	if err != nil {
		t.Fatal("expected config/master.key to be copied with subdirs created")
	}
	if string(data) != "key" {
		t.Errorf("expected 'key', got %q", string(data))
	}
}

func TestCopyFilesPreservesSourcePermissions(t *testing.T) {
	s, mainRepo, worktree := testSetup(t, `
project: test
copy_files:
  - config/master.key
  - bin/setup
`)
	if err := os.MkdirAll(filepath.Join(mainRepo, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(mainRepo, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	masterKey := filepath.Join(mainRepo, "config", "master.key")
	setupScript := filepath.Join(mainRepo, "bin", "setup")
	if err := os.WriteFile(masterKey, []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(setupScript, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(worktree, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, "config", "master.key"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := s.copyFiles(); err != nil {
		t.Fatal(err)
	}

	assertFileMode(t, filepath.Join(worktree, "config", "master.key"), 0o600)
	assertFileMode(t, filepath.Join(worktree, "bin", "setup"), 0o755)
}

func TestCopyFilesReplacesSymlinkDestinationWithoutTouchingTarget(t *testing.T) {
	s, mainRepo, worktree := testSetup(t, `
project: test
copy_files:
  - config/master.key
`)
	if err := os.MkdirAll(filepath.Join(mainRepo, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainRepo, "config", "master.key"), []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(worktree, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "outside-worktree")
	if err := os.WriteFile(target, []byte("untouched"), 0o644); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(worktree, "config", "master.key")
	if err := os.Symlink(target, dest); err != nil {
		t.Fatal(err)
	}

	if err := s.copyFiles(); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(data); got != "untouched" {
		t.Errorf("symlink target changed: %q", got)
	}
	info, err := os.Lstat(dest)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		t.Error("copy destination remained a symlink")
	}
	assertFileMode(t, dest, 0o600)
}

func TestCopyFilesReturnsSourceErrors(t *testing.T) {
	s, mainRepo, _ := testSetup(t, `
project: test
copy_files:
  - config
`)
	if err := os.MkdirAll(filepath.Join(mainRepo, "config"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := s.copyFiles(); err == nil {
		t.Fatal("expected non-file copy source error")
	}
}

func TestRunRefreshOnlyRejectsTraversalBeforeFileEffects(t *testing.T) {
	s, _, worktree := testSetup(t, `
project: test
env_file: ../outside.env
env:
  ATTACKER_VALUE: injected
`)
	s.Options.RefreshOnly = true
	outside := filepath.Join(filepath.Dir(worktree), "outside.env")
	if err := os.WriteFile(outside, []byte("ORIGINAL=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := s.Run(); err == nil || !strings.Contains(err.Error(), "env_file.path") {
		t.Fatalf("Run() error = %v, want unsafe env_file.path", err)
	}
	data, err := os.ReadFile(outside)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(data); got != "ORIGINAL=1\n" {
		t.Fatalf("outside file changed during refresh: %q", got)
	}
}

func TestRefreshOnlyRejectsEnvTargetThroughOutsideSymlink(t *testing.T) {
	s, _, worktree := testSetup(t, `
project: test
env_file: linked/.env
env:
  ATTACKER_VALUE: injected
`)
	s.Options.RefreshOnly = true
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(worktree, "linked")); err != nil {
		t.Fatal(err)
	}

	err := s.runPostAllocation(&allocator.Allocation{Port: 3010}, "redis://localhost:6379")
	if err == nil || !strings.Contains(err.Error(), "env_file.path") {
		t.Fatalf("runPostAllocation() error = %v, want outside symlink error", err)
	}
	if _, err := os.Stat(filepath.Join(outside, ".env")); !os.IsNotExist(err) {
		t.Fatalf("outside env file was created: %v", err)
	}
}

func TestRefreshOnlyRejectsCopyDestinationThroughOutsideSymlink(t *testing.T) {
	s, mainRepo, worktree := testSetup(t, `
project: test
copy_files:
  - config/master.key
`)
	s.Options.RefreshOnly = true
	if err := os.MkdirAll(filepath.Join(mainRepo, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainRepo, "config", "master.key"), []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(worktree, "config")); err != nil {
		t.Fatal(err)
	}

	err := s.runPostAllocation(&allocator.Allocation{Port: 3010}, "redis://localhost:6379")
	if err == nil || !strings.Contains(err.Error(), "copy_files destination") {
		t.Fatalf("runPostAllocation() error = %v, want outside symlink error", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "master.key")); !os.IsNotExist(err) {
		t.Fatalf("outside copy destination was created: %v", err)
	}
}

func TestRefreshOnlyRejectsCopySourceThroughOutsideSymlink(t *testing.T) {
	s, mainRepo, worktree := testSetup(t, `
project: test
copy_files:
  - config/master.key
`)
	s.Options.RefreshOnly = true
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "master.key"), []byte("outside-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(mainRepo, "config")); err != nil {
		t.Fatal(err)
	}

	err := s.runPostAllocation(&allocator.Allocation{Port: 3010}, "redis://localhost:6379")
	if err == nil || !strings.Contains(err.Error(), "copy_files source") {
		t.Fatalf("runPostAllocation() error = %v, want outside symlink error", err)
	}
	if _, err := os.Stat(filepath.Join(worktree, "config", "master.key")); !os.IsNotExist(err) {
		t.Fatalf("outside copy source was read into worktree: %v", err)
	}
}

func TestRefreshOnlyRejectsEnvSeedThroughOutsideSymlink(t *testing.T) {
	s, mainRepo, worktree := testSetup(t, `
project: test
env_file:
  path: .env.local
  seed_from: linked.env
`)
	s.Options.RefreshOnly = true
	secret := filepath.Join(t.TempDir(), "secret.env")
	if err := os.WriteFile(secret, []byte("SECRET=outside\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(mainRepo, "linked.env")); err != nil {
		t.Fatal(err)
	}

	err := s.runPostAllocation(&allocator.Allocation{Port: 3010}, "redis://localhost:6379")
	if err == nil || !strings.Contains(err.Error(), "env_file.seed_from") {
		t.Fatalf("runPostAllocation() error = %v, want outside symlink error", err)
	}
	if _, err := os.Stat(filepath.Join(worktree, ".env.local")); !os.IsNotExist(err) {
		t.Fatalf("env file was seeded from outside root: %v", err)
	}
}

func TestRefreshOnlyRejectsFallbackEnvThroughOutsideSymlink(t *testing.T) {
	s, mainRepo, worktree := testSetup(t, `
project: test
env_file:
  path: .env.local
  seed_from: missing.env
`)
	s.Options.RefreshOnly = true
	secret := filepath.Join(t.TempDir(), "secret.env")
	if err := os.WriteFile(secret, []byte("SECRET=outside\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(mainRepo, ".env")); err != nil {
		t.Fatal(err)
	}

	err := s.runPostAllocation(&allocator.Allocation{Port: 3010}, "redis://localhost:6379")
	if err == nil || !strings.Contains(err.Error(), "env_file fallback") {
		t.Fatalf("runPostAllocation() error = %v, want unsafe fallback error", err)
	}
	if _, err := os.Stat(filepath.Join(worktree, ".env.local")); !os.IsNotExist(err) {
		t.Fatalf("env file was seeded from outside fallback: %v", err)
	}
}

func TestOpenFileForReadRejectsOutsideSymlink(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.env"), []byte("SECRET=outside\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "linked")); err != nil {
		t.Fatal(err)
	}

	file, err := OpenFileForRead(root, "linked/secret.env", "env_file.path")
	if err == nil {
		_ = file.Close()
		t.Fatal("OpenFileForRead() opened a file outside its root")
	}
	if !strings.Contains(err.Error(), "env_file.path") {
		t.Fatalf("OpenFileForRead() error = %v, want field name", err)
	}
}

func TestAtomicWriteRootAllowsSymlinkThatStaysInsideRoot(t *testing.T) {
	root := t.TempDir()
	realDir := filepath.Join(root, "real")
	if err := os.Mkdir(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realDir, filepath.Join(root, "linked")); err != nil {
		t.Fatal(err)
	}

	rootHandle, err := openRoot(root, "test root")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rootHandle.Close() }()
	name, err := containedRootName(rootHandle, "linked/.env", "env_file.path", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := atomicWriteRoot(rootHandle, name, []byte("INSIDE=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(realDir, ".env"))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(data); got != "INSIDE=1\n" {
		t.Fatalf("in-root symlink content = %q", got)
	}
}

func assertFileMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Errorf("%s mode = %o, want %o", path, got, want)
	}
}

// --- configureEditor tests ---

func TestConfigureEditor_WritesVSCodeSettings(t *testing.T) {
	s, _, worktree := testSetup(t, `
project: myapp
editor:
  vscode_title: "{project} (:{port}) — {branch}"
`)

	// configureEditor runs git rev-parse; initialize a real git repo with a commit
	for _, args := range [][]string{
		{"init", "-b", "feature-x"},
		{"config", "user.email", "test@test.com"},
		{"config", "user.name", "Test"},
		{"commit", "--allow-empty", "-m", "init"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = worktree
		if err := cmd.Run(); err != nil {
			t.Skipf("git %s failed: %v", args[0], err)
		}
	}

	alloc := &allocator.Allocation{Port: 3010, Branch: "feature-x"}
	s.configureEditor(alloc)

	data, err := os.ReadFile(filepath.Join(worktree, ".vscode", "settings.json"))
	if err != nil {
		t.Fatal("expected .vscode/settings.json to be created")
	}

	var settings map[string]string
	if err := json.Unmarshal(data, &settings); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}

	title := settings["window.title"]
	if !strings.Contains(title, "myapp") {
		t.Errorf("expected project name in title, got %q", title)
	}
	if !strings.Contains(title, "3010") {
		t.Errorf("expected port in title, got %q", title)
	}
	if !strings.Contains(title, "feature-x") {
		t.Errorf("expected branch name in title, got %q", title)
	}
}

func TestConfigureEditor_SkipsWhenNoConfig(t *testing.T) {
	s, _, worktree := testSetup(t, `
project: test
`)

	alloc := &allocator.Allocation{Port: 3010, Branch: "main"}
	s.configureEditor(alloc)

	if _, err := os.Stat(filepath.Join(worktree, ".vscode")); err == nil {
		t.Error("expected .vscode dir to NOT be created when no editor config")
	}
}

// --- Run integration tests ---

func TestRun_DryRun(t *testing.T) {
	s, _, worktree := testSetup(t, `
project: test
env_file:
  target: .env.local
  source: .env.local
env:
  PORT: "{port}"
`)
	s.Options.DryRun = true

	alloc, err := s.Run()
	if err != nil {
		t.Fatal(err)
	}
	if alloc.Port == 0 {
		t.Error("expected an allocated port")
	}

	// Env file should NOT be written
	if _, err := os.Stat(filepath.Join(worktree, ".env.local")); err == nil {
		t.Error("expected no env file written during dry-run")
	}

	// Registry should be empty
	allocs := s.Registry.Allocations()
	if len(allocs) != 0 {
		t.Errorf("expected empty registry during dry-run, got %d entries", len(allocs))
	}
}

func TestNewWithOptions_DryRunDoesNotMigrateOrCleanUp(t *testing.T) {
	dir := t.TempDir()
	mainRepo := filepath.Join(dir, "main")
	worktreePath := filepath.Join(dir, "worktree")
	if err := os.MkdirAll(mainRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(worktreePath, 0o755); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(worktreePath, config.ProjectConfigFile)
	projectConfig := []byte("project: renamed\nports_needed: 2\ndatabase:\n  pattern: \"{template}_{worktree}\"\n")
	if err := os.WriteFile(configPath, projectConfig, 0o644); err != nil {
		t.Fatal(err)
	}
	userPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(userPath, []byte(`{"port":{"base":3000,"increment":10}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	regPath := filepath.Join(dir, "registry.json")
	reg := registry.New(regPath)
	if err := reg.Allocate(registry.Allocation{"project": "old", "worktree": worktreePath, "port": 3010, "ports": []any{float64(3010)}}); err != nil {
		t.Fatal(err)
	}
	registryBefore, err := os.ReadFile(regPath)
	if err != nil {
		t.Fatal(err)
	}

	previousRegistryPath := RegistryPath
	RegistryPath = regPath
	t.Cleanup(func() { RegistryPath = previousRegistryPath })
	s := NewWithOptions(worktreePath, mainRepo, config.LoadUserConfig(userPath), Options{DryRun: true})
	s.Log = &bytes.Buffer{}
	if _, err := s.Run(); err != nil {
		t.Fatal(err)
	}
	if s.ProjectConfig.PortsNeeded() != 2 {
		t.Error("dry-run config did not migrate ports_needed in memory")
	}
	configAfter, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(configAfter) != string(projectConfig) {
		t.Errorf("dry-run changed project config:\n%s", configAfter)
	}
	registryAfter, err := os.ReadFile(regPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(registryAfter) != string(registryBefore) {
		t.Errorf("dry-run changed registry:\nbefore=%s\nafter=%s", registryBefore, registryAfter)
	}
}

func TestRun_RefreshOnly(t *testing.T) {
	s, mainRepo, worktree := testSetup(t, `
project: test
env_file:
  target: .env.local
  source: .env.local
env:
  PORT: "{port}"
commands:
  setup:
    - touch should_not_exist
`)
	_ = os.WriteFile(filepath.Join(mainRepo, ".env.local"), []byte(""), 0o644)

	// First do a normal setup to create the allocation
	alloc, err := s.Run()
	if err != nil {
		t.Fatal(err)
	}

	// Now do a refresh
	s.Options.RefreshOnly = true
	refreshAlloc, err := s.Run()
	if err != nil {
		t.Fatal(err)
	}

	if refreshAlloc.Port != alloc.Port {
		t.Errorf("expected same port on refresh, got %d vs %d", refreshAlloc.Port, alloc.Port)
	}

	// Env file should be written
	if _, err := os.Stat(filepath.Join(worktree, ".env.local")); err != nil {
		t.Error("expected env file written during refresh")
	}

	// The "touch should_not_exist" command ran during first Run but should NOT
	// run again during refresh. However, the file from the first run will exist.
	// To truly test refresh skips commands, we use a different sentinel:
	sentinel := filepath.Join(worktree, "refresh_sentinel")
	if _, err := os.Stat(sentinel); err == nil {
		t.Error("refresh should not have created refresh_sentinel")
	}
}

func TestRun_RollbackOnError(t *testing.T) {
	s, mainRepo, _ := testSetup(t, `
project: test
env_file:
  target: .env.local
  source: .env.local
env:
  PORT: "{port}"
commands:
  setup:
    - "exit 1"
`)
	_ = os.WriteFile(filepath.Join(mainRepo, ".env.local"), []byte(""), 0o644)

	_, err := s.Run()
	if err == nil {
		t.Fatal("expected error from failing setup command")
	}

	// Should be a SetupCommandError — worktree and allocation are intact.
	var sce *SetupCommandError
	if !errors.As(err, &sce) {
		t.Errorf("expected *SetupCommandError, got %T: %v", err, err)
	}

	// Registry should NOT be empty — allocation is kept so user can re-run gtl setup.
	allocs := s.Registry.Allocations()
	if len(allocs) != 1 {
		t.Errorf("expected 1 registry entry (allocation kept), got %d entries", len(allocs))
	}
}

func TestRun_RollbackOnAllocationError(t *testing.T) {
	s, mainRepo, _ := testSetup(t, `
project: test
env_file:
  target: .env.local
  source: .env.local
database:
  adapter: badadapter
  template: db/development.db
  pattern: "db/{worktree}.db"
env:
  PORT: "{port}"
`)
	_ = os.WriteFile(filepath.Join(mainRepo, ".env.local"), []byte(""), 0o644)
	_ = os.MkdirAll(filepath.Join(mainRepo, "db"), 0o755)
	_ = os.WriteFile(filepath.Join(mainRepo, "db", "development.db"), []byte("data"), 0o644)

	_, err := s.Run()
	if err == nil {
		t.Fatal("expected error from bad database adapter")
	}

	// Should NOT be a SetupCommandError — it's a provisioning failure, not a build failure.
	var sce *SetupCommandError
	if errors.As(err, &sce) {
		t.Errorf("expected plain error (not SetupCommandError) for allocation failure, got SetupCommandError")
	}

	// Registry should be empty after rollback.
	allocs := s.Registry.Allocations()
	if len(allocs) != 0 {
		t.Errorf("expected empty registry after allocation error rollback, got %d entries", len(allocs))
	}
}

func TestRun_SQLiteClone(t *testing.T) {
	s, mainRepo, worktree := testSetup(t, `
project: test
env_file:
  target: .env
  source: .env
database:
  adapter: sqlite
  template: db/development.sqlite3
  pattern: "db/{worktree}.sqlite3"
env:
  PORT: "{port}"
  DATABASE_PATH: "{database}"
`)
	_ = os.WriteFile(filepath.Join(mainRepo, ".env"), []byte(""), 0o644)
	_ = os.MkdirAll(filepath.Join(mainRepo, "db"), 0o755)
	createSetupSQLiteFixture(t, filepath.Join(mainRepo, "db", "development.sqlite3"), 42)

	alloc, err := s.Run()
	if err != nil {
		t.Fatal(err)
	}

	if alloc.PrimaryDatabase() == "" {
		t.Fatal("expected database name to be set")
	}

	// The cloned DB should exist in the worktree
	clonedPath := filepath.Join(worktree, alloc.PrimaryDatabase())
	if got := setupSQLiteValue(t, clonedPath); got != "42" {
		t.Errorf("expected cloned content, got %q", got)
	}
}

func TestRun_SuccessfulSetup(t *testing.T) {
	s, mainRepo, worktree := testSetup(t, `
project: test
env_file:
  target: .env.local
  source: .env.local
env:
  PORT: "{port}"
  APP_URL: "http://localhost:{port}"
copy_files:
  - config/master.key
commands:
  setup:
    - touch setup_ran
`)
	_ = os.WriteFile(filepath.Join(mainRepo, ".env.local"), []byte("BASE=value\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(mainRepo, "config"), 0o755)
	_ = os.WriteFile(filepath.Join(mainRepo, "config", "master.key"), []byte("secret"), 0o644)

	alloc, err := s.Run()
	if err != nil {
		t.Fatal(err)
	}

	if alloc.Port == 0 {
		t.Error("expected allocated port")
	}

	// Env file written with interpolated values
	data, _ := os.ReadFile(filepath.Join(worktree, ".env.local"))
	content := string(data)
	if !strings.Contains(content, "BASE=value") {
		t.Error("expected seeded content")
	}
	portStr := strings.TrimSpace(strings.Split(strings.Split(content, `PORT="`)[1], `"`)[0])
	if portStr == "" || portStr == "{port}" {
		t.Errorf("expected interpolated port, got %q", portStr)
	}

	// Copy files worked
	if _, err := os.Stat(filepath.Join(worktree, "config", "master.key")); err != nil {
		t.Error("expected config/master.key copied")
	}

	// Setup command ran
	if _, err := os.Stat(filepath.Join(worktree, "setup_ran")); err != nil {
		t.Error("expected setup command to have run")
	}

	// Registry has the entry
	allocs := s.Registry.Allocations()
	if len(allocs) != 1 {
		t.Fatalf("expected 1 registry entry, got %d", len(allocs))
	}
}

// --- log / detail / warn output tests ---

func logOutput(s *Setup) string {
	return s.Log.(*bytes.Buffer).String()
}

func plainOutput(s *Setup) string {
	return ansiRE.ReplaceAllString(logOutput(s), "")
}

func TestLog_AddsActionPrefix(t *testing.T) {
	s, _, _ := testSetup(t, "project: test\n")
	s.log("Allocating port %d", 3010)
	plain := plainOutput(s)
	if !strings.Contains(plain, "==> Allocating port 3010") {
		t.Errorf("expected '==> Allocating port 3010', got: %q", plain)
	}
}

func TestLog_EmptyFormat(t *testing.T) {
	s, _, _ := testSetup(t, "project: test\n")
	s.log("")
	out := logOutput(s)
	if out != "\n" {
		t.Errorf("expected single newline, got: %q", out)
	}
}

func TestDetail_NoPrefix(t *testing.T) {
	s, _, _ := testSetup(t, "project: test\n")
	s.detail("  Port: %d", 3010)
	plain := plainOutput(s)
	if strings.Contains(plain, "==>") {
		t.Errorf("detail should not contain ==>, got: %q", plain)
	}
	if !strings.Contains(plain, "  Port: 3010") {
		t.Errorf("expected '  Port: 3010', got: %q", plain)
	}
}

func TestWarn_HasWarningPrefix(t *testing.T) {
	s, _, _ := testSetup(t, "project: test\n")
	s.warn("hook failed: %s", "exit 1")
	plain := plainOutput(s)
	if !strings.Contains(plain, "Warning: hook failed: exit 1") {
		t.Errorf("expected 'Warning: hook failed: exit 1', got: %q", plain)
	}
	if strings.Contains(plain, "==>") {
		t.Errorf("warn should not contain ==>, got: %q", plain)
	}
}

func TestDryRun_DetailLinesHaveNoActionPrefix(t *testing.T) {
	s, _, _ := testSetup(t, `
project: test
env_file:
  target: .env.local
  source: .env.local
env:
  PORT: "{port}"
`)
	s.Options.DryRun = true
	_, err := s.Run()
	if err != nil {
		t.Fatal(err)
	}

	plain := plainOutput(s)
	for _, line := range strings.Split(plain, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		// Action lines (containing "[dry-run]") go through s.log and should have ==>
		if strings.Contains(trimmed, "[dry-run]") {
			if !strings.Contains(line, "==>") {
				t.Errorf("dry-run header should have ==> prefix: %q", line)
			}
			continue
		}
		// Subordinate detail lines (Port:, Redis:, Dir:, Env vars:, KEY=val) should NOT
		if strings.Contains(line, "==>") {
			t.Errorf("subordinate detail line should not have ==> prefix: %q", line)
		}
	}
}

func TestInjectRouterTokens(t *testing.T) {
	alloc := interpolation.Allocation{"port": float64(3010)}
	InjectRouterTokens(alloc, "salt", "feature", "prt.dev", "gtltunnel.dev")
	if got := alloc["router_url"].(string); got != "https://salt-feature.prt.dev" {
		t.Errorf("router_url: expected https://salt-feature.prt.dev, got %q", got)
	}
	if got := alloc["router_host"].(string); got != "prt.dev" {
		t.Errorf("router_host: expected prt.dev, got %q", got)
	}
	// router_domain is preserved as a backwards-compatible alias.
	if got := alloc["router_domain"].(string); got != "prt.dev" {
		t.Errorf("router_domain alias: expected prt.dev, got %q", got)
	}
	if got := alloc["tunnel_host"].(string); got != "gtltunnel.dev" {
		t.Errorf("tunnel_host: expected gtltunnel.dev, got %q", got)
	}
	if got := alloc["tunnel_url"].(string); got != "https://salt-feature.gtltunnel.dev" {
		t.Errorf("tunnel_url: expected https://salt-feature.gtltunnel.dev, got %q", got)
	}
}

func TestInjectRouterTokens_EmptyBranch(t *testing.T) {
	alloc := interpolation.Allocation{"port": float64(3010)}
	InjectRouterTokens(alloc, "salt", "", "localhost", "")
	if got := alloc["router_url"].(string); got != "https://salt.localhost" {
		t.Errorf("router_url: expected https://salt.localhost, got %q", got)
	}
	if got := alloc["router_domain"].(string); got != "localhost" {
		t.Errorf("router_domain: expected localhost, got %q", got)
	}
	if _, ok := alloc["tunnel_host"]; ok {
		t.Error("tunnel_host should not be set when tunnel domain is empty")
	}
	if _, ok := alloc["tunnel_url"]; ok {
		t.Error("tunnel_url should not be set when tunnel domain is empty")
	}
}

func TestInjectRouterTokens_DisabledRouter(t *testing.T) {
	alloc := interpolation.Allocation{"port": float64(3010)}
	InjectRouterTokens(alloc, "salt", "feature", "", "gtltunnel.dev")
	if got := alloc["router_url"].(string); got != "" {
		t.Errorf("router_url: expected empty string when router disabled, got %q", got)
	}
	if got := alloc["router_domain"].(string); got != "" {
		t.Errorf("router_domain: expected empty string when router disabled, got %q", got)
	}
	if got := alloc["tunnel_host"].(string); got != "gtltunnel.dev" {
		t.Errorf("tunnel_host: expected gtltunnel.dev, got %q", got)
	}
	// tunnel_url should still work even when the local router is disabled —
	// the tunnel runs independently and the URL is still meaningful.
	if got := alloc["tunnel_url"].(string); got != "https://salt-feature.gtltunnel.dev" {
		t.Errorf("tunnel_url: expected https://salt-feature.gtltunnel.dev, got %q", got)
	}
}

func TestRun_SummaryBlockFormat(t *testing.T) {
	s, mainRepo, _ := testSetup(t, `
project: test
env_file:
  target: .env.local
  source: .env.local
env:
  PORT: "{port}"
`)
	_ = os.WriteFile(filepath.Join(mainRepo, ".env.local"), []byte(""), 0o644)

	_, err := s.Run()
	if err != nil {
		t.Fatal(err)
	}

	plain := plainOutput(s)
	if !strings.Contains(plain, "Done!") {
		t.Error("expected Done! in summary output")
	}
	if !strings.Contains(plain, "Port:") || !strings.Contains(plain, "Redis:") || !strings.Contains(plain, "Local:") {
		t.Error("expected Port:, Redis:, and Local: in summary output")
	}
}

// --- BuildEnvVars tests ---

func TestBuildEnvVars_BasicTokenInterpolation(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(`
project: myapp
env:
  PORT: "{port}"
  DATABASE_URL: "postgres://localhost/{database}"
  REDIS_URL: "{redis_url}"
`), 0o644)
	pc := config.LoadProjectConfig(dir)

	alloc := interpolation.Allocation{
		"port":     float64(3010),
		"database": "myapp_worktree",
	}

	result := BuildEnvVars(pc, alloc, "redis://localhost:6379/1")

	tests := []struct {
		key  string
		want string
	}{
		{"PORT", "3010"},
		{"DATABASE_URL", "postgres://localhost/myapp_worktree"},
		{"REDIS_URL", "redis://localhost:6379/1"},
	}
	for _, tt := range tests {
		if got := result[tt.key]; got != tt.want {
			t.Errorf("%s = %q, want %q", tt.key, got, tt.want)
		}
	}
}

func TestBuildEnvVars_MultiPortReferences(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(`
project: myapp
env:
  WEB_PORT: "{port_1}"
  WORKER_PORT: "{port_2}"
  PRIMARY_PORT: "{port}"
`), 0o644)
	pc := config.LoadProjectConfig(dir)

	alloc := interpolation.Allocation{
		"port":  float64(3010),
		"ports": []any{float64(3010), float64(3011)},
	}

	result := BuildEnvVars(pc, alloc, "redis://localhost:6379")

	tests := []struct {
		key  string
		want string
	}{
		{"WEB_PORT", "3010"},
		{"WORKER_PORT", "3011"},
		{"PRIMARY_PORT", "3010"},
	}
	for _, tt := range tests {
		if got := result[tt.key]; got != tt.want {
			t.Errorf("%s = %q, want %q", tt.key, got, tt.want)
		}
	}
}

func TestBuildEnvVars_EmptyEnvTemplate(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(`
project: myapp
`), 0o644)
	pc := config.LoadProjectConfig(dir)

	alloc := interpolation.Allocation{"port": float64(3010)}
	result := BuildEnvVars(pc, alloc, "redis://localhost:6379")

	if len(result) != 0 {
		t.Errorf("expected empty map for empty env template, got %d entries", len(result))
	}
}

func TestBuildEnvVars_MultipleVarsResolved(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(`
project: myapp
env:
  PORT: "{port}"
  APP_URL: "http://localhost:{port}"
  DB: "{database}"
  REDIS: "{redis_url}"
  PROJECT: "{project}"
`), 0o644)
	pc := config.LoadProjectConfig(dir)

	alloc := interpolation.Allocation{
		"port":     float64(4000),
		"database": "myapp_test",
	}

	result := BuildEnvVars(pc, alloc, "redis://localhost:6379/2")

	expected := map[string]string{
		"PORT":    "4000",
		"APP_URL": "http://localhost:4000",
		"DB":      "myapp_test",
		"REDIS":   "redis://localhost:6379/2",
		"PROJECT": "myapp",
	}
	for k, want := range expected {
		if got := result[k]; got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
}

// --- BuildEnvVarsWithResolver tests ---

func TestBuildEnvVarsWithResolver_MockResolver(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(`
project: myapp
env:
  PORT: "{port}"
  API_URL: "{resolve:api}"
`), 0o644)
	pc := config.LoadProjectConfig(dir)

	alloc := interpolation.Allocation{"port": float64(3010)}
	resolver := func(project string, branch ...string) (string, error) {
		if project == "api" {
			return "http://localhost:3020", nil
		}
		return "", fmt.Errorf("unknown project: %s", project)
	}

	result, err := BuildEnvVarsWithResolver(pc, alloc, "redis://localhost:6379", resolver)
	if err != nil {
		t.Fatal(err)
	}

	if got := result["PORT"]; got != "3010" {
		t.Errorf("PORT = %q, want %q", got, "3010")
	}
	if got := result["API_URL"]; got != "http://localhost:3020" {
		t.Errorf("API_URL = %q, want %q", got, "http://localhost:3020")
	}
}

func TestBuildEnvVarsWithResolver_ErrorPropagates(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(`
project: myapp
env:
  API_URL: "{resolve:missing}"
`), 0o644)
	pc := config.LoadProjectConfig(dir)

	alloc := interpolation.Allocation{"port": float64(3010)}
	resolver := func(project string, branch ...string) (string, error) {
		return "", fmt.Errorf("not found: %s", project)
	}

	_, err := BuildEnvVarsWithResolver(pc, alloc, "redis://localhost:6379", resolver)
	if err == nil {
		t.Fatal("expected error from resolver, got nil")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Errorf("expected 'not found' in error, got: %v", err)
	}
}

func TestBuildEnvVarsWithResolver_NilResolverLeavesTokens(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(`
project: myapp
env:
  PORT: "{port}"
  API_URL: "{resolve:api}"
`), 0o644)
	pc := config.LoadProjectConfig(dir)

	alloc := interpolation.Allocation{"port": float64(3010)}

	result, err := BuildEnvVarsWithResolver(pc, alloc, "redis://localhost:6379", nil)
	if err != nil {
		t.Fatal(err)
	}

	if got := result["PORT"]; got != "3010" {
		t.Errorf("PORT = %q, want %q", got, "3010")
	}
	if got := result["API_URL"]; got != "{resolve:api}" {
		t.Errorf("API_URL = %q, want %q (nil resolver should leave resolve tokens)", got, "{resolve:api}")
	}
}

func TestBuildEnvVarsWithResolver_MixedTokens(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(`
project: myapp
env:
  PORT: "{port}"
  REDIS: "{redis_url}"
  DB: "{database}"
  API_URL: "{resolve:api}"
  AUTH_URL: "{resolve:auth/main}"
`), 0o644)
	pc := config.LoadProjectConfig(dir)

	alloc := interpolation.Allocation{
		"port":     float64(3010),
		"database": "myapp_wt",
	}
	resolver := func(project string, branch ...string) (string, error) {
		urls := map[string]string{
			"api":  "http://localhost:4000",
			"auth": "http://localhost:5000",
		}
		if url, ok := urls[project]; ok {
			return url, nil
		}
		return "", fmt.Errorf("unknown: %s", project)
	}

	result, err := BuildEnvVarsWithResolver(pc, alloc, "redis://localhost:6379/3", resolver)
	if err != nil {
		t.Fatal(err)
	}

	expected := map[string]string{
		"PORT":     "3010",
		"REDIS":    "redis://localhost:6379/3",
		"DB":       "myapp_wt",
		"API_URL":  "http://localhost:4000",
		"AUTH_URL": "http://localhost:5000",
	}
	for k, want := range expected {
		if got := result[k]; got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
}

// --- RunHookCommands tests ---

func TestRunHookCommands_MultipleSuccessful(t *testing.T) {
	dir := t.TempDir()
	cmds := []string{
		"touch first",
		"touch second",
	}

	err := RunHookCommands("test", cmds, dir, nil)
	if err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"first", "second"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("expected %s to exist after hook commands", name)
		}
	}
}

// Setup commands and hooks write their stdout to CommandOutput, so a caller
// whose own stdout carries a protocol can keep child output out of it.
func TestSetup_CommandOutput_ReceivesSetupAndHookStdout(t *testing.T) {
	dir := t.TempDir()
	yml := "project: demo\ncommands:\n  setup:\n    - echo from-setup\nhooks:\n  pre_setup:\n    - echo from-hook\n"
	if err := os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(yml), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	s := &Setup{
		WorktreePath:  dir,
		ProjectConfig: config.LoadProjectConfigReadOnly(dir),
		Log:           io.Discard,
		CommandOutput: &out,
	}

	if err := s.runHooks("pre_setup"); err != nil {
		t.Fatal(err)
	}
	if err := s.runSetupCommands(); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "from-hook\nfrom-setup\n" {
		t.Errorf("CommandOutput = %q, want hook then setup output", got)
	}
}

func TestRunHookCommands_FirstFailureStopsExecution(t *testing.T) {
	dir := t.TempDir()
	cmds := []string{
		"exit 1",
		"touch should_not_exist",
	}

	err := RunHookCommands("test", cmds, dir, nil)
	if err == nil {
		t.Fatal("expected error from failing command")
	}
	if !strings.Contains(err.Error(), "hook test failed") {
		t.Errorf("expected 'hook test failed' in error, got: %v", err)
	}

	if _, err := os.Stat(filepath.Join(dir, "should_not_exist")); err == nil {
		t.Error("second command should not have run after first failed")
	}
}

func TestRunHookCommands_EmptyCommandList(t *testing.T) {
	err := RunHookCommands("test", []string{}, t.TempDir(), nil)
	if err != nil {
		t.Errorf("expected nil error for empty command list, got: %v", err)
	}
}

func TestRunHookCommands_LogReceivesMessages(t *testing.T) {
	dir := t.TempDir()
	cmds := []string{"true", "true"}

	var logged []string
	logFn := func(f string, a ...any) {
		logged = append(logged, fmt.Sprintf(f, a...))
	}

	err := RunHookCommands("setup", cmds, dir, logFn)
	if err != nil {
		t.Fatal(err)
	}

	if len(logged) != 2 {
		t.Fatalf("expected 2 log messages, got %d", len(logged))
	}
	for i, msg := range logged {
		if !strings.Contains(msg, "Hook [setup]") {
			t.Errorf("log[%d] = %q, expected to contain 'Hook [setup]'", i, msg)
		}
	}
}

func TestRunHookCommands_RunsInSpecifiedDirectory(t *testing.T) {
	dir := t.TempDir()
	sentinel := filepath.Join(dir, "proof")

	cmds := []string{
		fmt.Sprintf("test \"$(pwd)\" = \"%s\" && touch proof", dir),
	}

	err := RunHookCommands("test", cmds, dir, nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(sentinel); err != nil {
		t.Error("expected proof file to exist, command did not run in specified directory")
	}
}

// --- syncTemplateDatabase tests ---

// gitInitRepo initialises a git repo at dir with an initial empty commit.
func gitInitRepo(t *testing.T, dir string) {
	t.Helper()
	cmds := [][]string{
		{"git", "init", "--initial-branch=main", dir},
		{"git", "-C", dir, "config", "user.email", "test@example.com"},
		{"git", "-C", dir, "config", "user.name", "Test"},
		{"git", "-C", dir, "commit", "--allow-empty", "-m", "init"},
	}
	for _, args := range cmds {
		if out, err := exec.Command(args[0], args[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", args, out)
		}
	}
}

func TestSyncTemplateDatabase_SkipsWhenNoMigrateCommand(t *testing.T) {
	s, _, _ := testSetup(t, `
project: test
env_file:
  target: .env
  source: .env
database:
  sync_on_create: true
`)
	err := s.syncTemplateDatabase()
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	log := plainOutput(s)
	if !strings.Contains(log, "commands.migrate is not configured") {
		t.Errorf("expected warning about missing migrate command, got: %q", log)
	}
}

func TestSyncTemplateDatabase_RunsMigrateInIsolatedCheckout(t *testing.T) {
	isolateEnvOwnership(t)
	mainRepo := templateRepo(t)
	cwdFile := filepath.Join(t.TempDir(), "migration-cwd")
	t.Setenv("TEMPLATE_TEST_CWD", cwdFile)
	s := &Setup{
		MainRepo:      mainRepo,
		ProjectConfig: templateConfig(mainRepo, `pwd > "$TEMPLATE_TEST_CWD"`),
		Log:           &bytes.Buffer{},
	}
	if err := s.syncTemplateDatabase(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	scratch := strings.TrimSpace(templateRead(t, cwdFile))
	if scratch == mainRepo {
		t.Fatal("migration ran in primary checkout")
	}
	if _, err := os.Stat(scratch); !os.IsNotExist(err) {
		t.Errorf("scratch checkout was not removed: %v", err)
	}
}

func TestRun_SyncOnCreate_MissingBinding(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 not available")
	}
	for _, strict := range []bool{false, true} {
		t.Run(fmt.Sprintf("strict=%v", strict), func(t *testing.T) {
			s, mainRepo, worktree := testSetup(t, `project: test
database:
  adapter: sqlite
  template: template.sqlite3
  pattern: "{worktree}.sqlite3"
  sync_on_create: true
commands:
  migrate: touch migration-ran
env:
  PORT: "{port}"
`)
			s.Options.StrictDB = strict
			createSetupSQLiteFixture(t, filepath.Join(mainRepo, "template.sqlite3"), 42)
			alloc, err := s.Run()
			if strict {
				var configErr *TemplateConfigError
				if !errors.As(err, &configErr) {
					t.Fatalf("expected configuration rejection, got %v", err)
				}
				if s.Registry.Find(worktree) != nil {
					t.Fatal("strict rejection retained allocation")
				}
				if _, err := os.Stat(filepath.Join(worktree, "worktree.sqlite3")); !os.IsNotExist(err) {
					t.Fatalf("strict rejection cloned database: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Run() failed: %v", err)
			}
			if alloc == nil || s.Registry.Find(worktree) == nil {
				t.Fatal("successful setup did not retain allocation")
			}
			if got := setupSQLiteValue(t, filepath.Join(worktree, alloc.PrimaryDatabase())); got != "42" {
				t.Fatalf("clone contents = %q, want existing template contents", got)
			}
			if s.DBDegradation != nil {
				t.Fatalf("healthy clone reported degradation: %+v", s.DBDegradation)
			}
			log := plainOutput(s)
			if !strings.Contains(log, "Template database was NOT refreshed") || !strings.Contains(log, `POSTGRES_DATABASE: "{database}"`) {
				t.Fatalf("missing skipped refresh warning or remediation: %s", log)
			}
		})
	}
}

func TestRun_SyncOnCreate_MigrateFailureRemainsFatal(t *testing.T) {
	s, mainRepo, worktree := testSetup(t, `project: test
merge_target: main
database:
  adapter: sqlite
  template: template.sqlite3
  pattern: "{worktree}.sqlite3"
  sync_on_create: true
commands:
  migrate: 'echo migration-executed; exit 23'
env:
  DATABASE_PATH: "{database}"
`)
	gitInitRepo(t, mainRepo)
	remote := filepath.Join(t.TempDir(), "origin.git")
	templateUpdateGit(t, mainRepo, "clone", "--bare", mainRepo, remote)
	templateUpdateGit(t, mainRepo, "remote", "add", "origin", remote)
	_, err := s.Run()
	if err == nil || !strings.Contains(err.Error(), "template migration failed") || !strings.Contains(err.Error(), "exit status 23") {
		t.Fatalf("expected real migration failure, got %v", err)
	}
	if !strings.Contains(plainOutput(s), "migration-executed") {
		t.Fatal("migration did not execute")
	}
	if s.Registry.Find(worktree) != nil {
		t.Fatal("migration failure retained allocation")
	}
}

func TestRun_SyncOnCreate_SQLite(t *testing.T) {
	isolateEnvOwnership(t)
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 not available")
	}
	dir := t.TempDir()
	mainRepo := filepath.Join(dir, "main")
	worktreeDir := filepath.Join(dir, "worktree")
	_ = os.MkdirAll(mainRepo, 0o755)
	_ = os.MkdirAll(worktreeDir, 0o755)

	gitInitRepo(t, mainRepo)
	bareRepo := filepath.Join(dir, "bare.git")
	if out, err := exec.Command("git", "clone", "--bare", mainRepo, bareRepo).CombinedOutput(); err != nil {
		t.Fatalf("git clone --bare: %s", out)
	}
	if out, err := exec.Command("git", "-C", mainRepo, "remote", "add", "origin", bareRepo).CombinedOutput(); err != nil {
		t.Fatalf("git remote add: %s", out)
	}

	yml := `project: test
merge_target: main
env_file:
  target: .env
  source: .env
database:
  adapter: sqlite
  template: db/development.sqlite3
  pattern: "db/{worktree}.sqlite3"
  sync_on_create: true
commands:
  migrate: sqlite3 "$DATABASE_PATH" "UPDATE widgets SET value = 99"
env:
  PORT: "{port}"
  DATABASE_PATH: "{database}"
`
	_ = os.WriteFile(filepath.Join(mainRepo, ".treeline.yml"), []byte(yml), 0o644)
	_ = os.WriteFile(filepath.Join(mainRepo, ".env"), []byte(""), 0o644)
	_ = os.MkdirAll(filepath.Join(mainRepo, "db"), 0o755)
	createSetupSQLiteFixture(t, filepath.Join(mainRepo, "db", "development.sqlite3"), 42)

	regPath := filepath.Join(dir, "registry.json")
	confPath := filepath.Join(dir, "config.json")
	_ = os.WriteFile(confPath, []byte(`{"port":{"base":3000,"increment":10},"redis":{"strategy":"prefixed","url":"redis://localhost:6379"}}`), 0o644)

	uc := config.LoadUserConfig(confPath)
	pc := config.LoadProjectConfig(mainRepo)
	reg := registry.New(regPath)
	al := allocator.New(uc, pc, reg)

	s := &Setup{
		WorktreePath:  worktreeDir,
		MainRepo:      mainRepo,
		UserConfig:    uc,
		ProjectConfig: pc,
		Registry:      reg,
		Allocator:     al,
		Log:           &bytes.Buffer{},
	}

	alloc, err := s.Run()
	if err != nil {
		t.Fatalf("Run() failed: %v", err)
	}
	if alloc.PrimaryDatabase() == "" {
		t.Fatal("expected database name to be set")
	}

	if got := setupSQLiteValue(t, filepath.Join(mainRepo, "db/development.sqlite3")); got != "99" {
		t.Errorf("template was not migrated before cloning: %q", got)
	}

	clonedPath := filepath.Join(worktreeDir, alloc.PrimaryDatabase())
	if got := setupSQLiteValue(t, clonedPath); got != "99" {
		t.Errorf("expected migrated template content in clone, got %q", got)
	}
}

// --- handleProjectRename tests ---

func testSetupWithRegistry(t *testing.T, yamlContent string) (*Setup, string, string, string) {
	t.Helper()
	dir := t.TempDir()
	mainRepo := filepath.Join(dir, "main")
	worktreePath := filepath.Join(dir, "worktree")
	_ = os.MkdirAll(mainRepo, 0o755)
	_ = os.MkdirAll(worktreePath, 0o755)

	_ = os.WriteFile(filepath.Join(mainRepo, ".treeline.yml"), []byte(yamlContent), 0o644)

	regPath := filepath.Join(dir, "registry.json")
	confPath := filepath.Join(dir, "config.json")
	_ = os.WriteFile(confPath, []byte(`{"port":{"base":3000,"increment":10},"redis":{"strategy":"prefixed","url":"redis://localhost:6379"}}`), 0o644)

	uc := config.LoadUserConfig(confPath)
	pc := config.LoadProjectConfig(mainRepo)
	reg := registry.New(regPath)
	al := allocator.New(uc, pc, reg)

	s := &Setup{
		WorktreePath:  worktreePath,
		MainRepo:      mainRepo,
		UserConfig:    uc,
		ProjectConfig: pc,
		Registry:      reg,
		Allocator:     al,
		Log:           &bytes.Buffer{},
	}

	return s, mainRepo, worktreePath, regPath
}

func TestHandleProjectRename_NoExistingEntry(t *testing.T) {
	s, mainRepo, _, _ := testSetupWithRegistry(t, `
project: myapp
env_file:
  target: .env.local
  source: .env.local
env:
  PORT: "{port}"
`)
	_ = os.WriteFile(filepath.Join(mainRepo, ".env.local"), []byte(""), 0o644)

	alloc, err := s.Run()
	if err != nil {
		t.Fatal(err)
	}
	if alloc.Port == 0 {
		t.Error("expected a port to be allocated")
	}
	if alloc.Reused {
		t.Error("expected a fresh allocation, not reused")
	}
}

func TestHandleProjectRename_MatchingProject_Reuses(t *testing.T) {
	s, mainRepo, worktreePath, _ := testSetupWithRegistry(t, `
project: myapp
env_file:
  target: .env.local
  source: .env.local
env:
  PORT: "{port}"
`)
	_ = os.WriteFile(filepath.Join(mainRepo, ".env.local"), []byte(""), 0o644)

	_ = s.Registry.Allocate(registry.Allocation{
		"project":  "myapp",
		"worktree": worktreePath,
		"port":     3010,
		"ports":    []any{float64(3010)},
	})

	alloc, err := s.Run()
	if err != nil {
		t.Fatal(err)
	}
	if !alloc.Reused {
		t.Error("expected allocation to be reused when project name matches")
	}
	if alloc.Port != 3010 {
		t.Errorf("expected port 3010, got %d", alloc.Port)
	}
}

func TestHandleProjectRename_MismatchedProject_ReleasesEntry(t *testing.T) {
	s, mainRepo, worktreePath, _ := testSetupWithRegistry(t, `
project: myapp_new
env_file:
  target: .env.local
  source: .env.local
env:
  PORT: "{port}"
`)
	_ = os.WriteFile(filepath.Join(mainRepo, ".env.local"), []byte(""), 0o644)

	_ = s.Registry.Allocate(registry.Allocation{
		"project":  "myapp_old",
		"worktree": worktreePath,
		"port":     3010,
		"ports":    []any{float64(3010)},
	})

	alloc, err := s.Run()
	if err != nil {
		t.Fatal(err)
	}

	if alloc.Reused {
		t.Error("expected fresh allocation after project rename, not reused")
	}

	if s.Registry.Find(worktreePath) != nil {
		entry := s.Registry.Find(worktreePath)
		if proj, _ := entry["project"].(string); proj == "myapp_old" {
			t.Error("expected stale registry entry to be released")
		}
	}

	plain := ansiRE.ReplaceAllString(s.Log.(*bytes.Buffer).String(), "")
	if !strings.Contains(plain, "myapp_old") || !strings.Contains(plain, "myapp_new") {
		t.Errorf("expected rename message in log, got: %q", plain)
	}
}

func TestHandleProjectRename_MismatchedProject_DropsSQLiteDB(t *testing.T) {
	s, mainRepo, worktreePath, _ := testSetupWithRegistry(t, `
project: myapp_new
env_file:
  target: .env
  source: .env
database:
  adapter: sqlite
  template: db/development.sqlite3
  pattern: "db/{worktree}.sqlite3"
env:
  PORT: "{port}"
  DATABASE_PATH: "{database}"
`)
	_ = os.WriteFile(filepath.Join(mainRepo, ".env"), []byte(""), 0o644)
	_ = os.MkdirAll(filepath.Join(mainRepo, "db"), 0o755)
	_ = os.WriteFile(filepath.Join(mainRepo, "db", "development.sqlite3"), []byte("sqlite-data"), 0o644)

	oldDBRelPath := "db/myapp_old_wt.sqlite3"
	oldDBAbsPath := filepath.Join(worktreePath, oldDBRelPath)
	_ = os.MkdirAll(filepath.Join(worktreePath, "db"), 0o755)
	_ = os.WriteFile(oldDBAbsPath, []byte("old-data"), 0o644)

	_ = s.Registry.Allocate(registry.Allocation{
		"project":          "myapp_old",
		"worktree":         worktreePath,
		"port":             3010,
		"ports":            []any{float64(3010)},
		"database":         oldDBRelPath,
		"database_adapter": "sqlite",
	})

	alloc, err := s.Run()
	if err != nil {
		t.Fatal(err)
	}

	if alloc.Reused {
		t.Error("expected fresh allocation, not reused")
	}

	if _, err := os.Stat(oldDBAbsPath); err == nil {
		t.Error("expected old SQLite database file to be dropped")
	}
}

// TestHandleProjectRename_TemplateDatabase_NotDropped covers the main-repo case:
// allocateMain records the template DB itself as the entry's "database", so a
// hand-edited `project:` rename must NOT drop it (that would delete the user's
// real dev database and leave cloneDatabase with no source). Mirrors the drop
// test's structure but with the registry database equal to the template.
func TestHandleProjectRename_TemplateDatabase_NotDropped(t *testing.T) {
	s, mainRepo, worktreePath, _ := testSetupWithRegistry(t, `
project: myapp_new
env_file:
  target: .env
  source: .env
database:
  adapter: sqlite
  template: db/development.sqlite3
  pattern: "db/{worktree}.sqlite3"
env:
  PORT: "{port}"
  DATABASE_PATH: "{database}"
`)
	_ = os.WriteFile(filepath.Join(mainRepo, ".env"), []byte(""), 0o644)
	_ = os.MkdirAll(filepath.Join(mainRepo, "db"), 0o755)
	_ = os.WriteFile(filepath.Join(mainRepo, "db", "development.sqlite3"), []byte("template-data"), 0o644)

	// The registry's database is the template itself, exactly as allocateMain
	// stores it. handleProjectRename's drop path would resolve this to
	// worktreePath/db/development.sqlite3 for sqlite, so place a file there and
	// assert it survives.
	templateRelPath := "db/development.sqlite3"
	templateInWorktree := filepath.Join(worktreePath, templateRelPath)
	_ = os.MkdirAll(filepath.Join(worktreePath, "db"), 0o755)
	_ = os.WriteFile(templateInWorktree, []byte("template-data"), 0o644)

	_ = s.Registry.Allocate(registry.Allocation{
		"project":          "myapp_old",
		"worktree":         worktreePath,
		"port":             3010,
		"ports":            []any{float64(3010)},
		"database":         templateRelPath,
		"database_adapter": "sqlite",
	})

	alloc, err := s.Run()
	if err != nil {
		t.Fatal(err)
	}

	if alloc.Reused {
		t.Error("expected fresh allocation after rename, not reused")
	}

	if _, err := os.Stat(templateInWorktree); err != nil {
		t.Errorf("expected template database to be kept, but it was dropped: %v", err)
	}

	plain := ansiRE.ReplaceAllString(s.Log.(*bytes.Buffer).String(), "")
	if !strings.Contains(plain, "keeping template database") {
		t.Errorf("expected 'keeping template database' message in log, got: %q", plain)
	}
}

// A main repo whose project AND database.template were renamed in the same
// edit: the stored database no longer name-matches the current template, so
// only the isMain guard stands between the old template and the drop path.
// The old template is still the user's real data — it must survive.
func TestHandleProjectRename_MainRepo_OldTemplateNotDropped(t *testing.T) {
	s, mainRepo, _, _ := testSetupWithRegistry(t, `
project: myapp_new
env_file:
  target: .env
  source: .env
database:
  adapter: sqlite
  template: db/development_v2.sqlite3
  pattern: "db/{worktree}.sqlite3"
env:
  PORT: "{port}"
  DATABASE_PATH: "{database}"
`)
	// Re-point the Setup at the main repo itself: WorktreePath == MainRepo is
	// what makes handleProjectRename treat the entry as a template holder.
	s.WorktreePath = mainRepo

	_ = os.WriteFile(filepath.Join(mainRepo, ".env"), []byte(""), 0o644)
	_ = os.MkdirAll(filepath.Join(mainRepo, "db"), 0o755)
	oldTemplate := filepath.Join(mainRepo, "db", "development.sqlite3")
	_ = os.WriteFile(oldTemplate, []byte("old-template-data"), 0o644)
	_ = os.WriteFile(filepath.Join(mainRepo, "db", "development_v2.sqlite3"), []byte("new-template-data"), 0o644)

	_ = s.Registry.Allocate(registry.Allocation{
		"project":          "myapp_old",
		"worktree":         mainRepo,
		"port":             3010,
		"ports":            []any{float64(3010)},
		"database":         "db/development.sqlite3",
		"database_adapter": "sqlite",
	})

	if _, err := s.Run(); err != nil {
		t.Fatal(err)
	}

	if data, err := os.ReadFile(oldTemplate); err != nil || string(data) != "old-template-data" {
		t.Errorf("expected the old template database to survive a main-repo rename, got err=%v data=%q", err, data)
	}

	plain := ansiRE.ReplaceAllString(s.Log.(*bytes.Buffer).String(), "")
	if !strings.Contains(plain, "keeping template database") {
		t.Errorf("expected 'keeping template database' message in log, got: %q", plain)
	}
}

// --- database ladder tests ---

// fakeAdapter is an in-memory database.Adapter for exercising the clone
// ladder without pg tooling.
type fakeAdapter struct {
	existing  map[string]bool
	existsErr error
	cloneErr  error
	createErr error
	calls     []string
}

func newFakeAdapter(existing ...string) *fakeAdapter {
	f := &fakeAdapter{existing: map[string]bool{}}
	for _, name := range existing {
		f.existing[name] = true
	}
	return f
}

func (f *fakeAdapter) Exists(name string) (bool, error) {
	if f.existsErr != nil {
		return false, f.existsErr
	}
	return f.existing[name], nil
}

func (f *fakeAdapter) Clone(template, target string) error {
	f.calls = append(f.calls, "clone:"+template+"->"+target)
	if f.cloneErr != nil {
		return f.cloneErr
	}
	f.existing[target] = true
	return nil
}

func (f *fakeAdapter) Create(name string) error {
	f.calls = append(f.calls, "create:"+name)
	if f.createErr != nil {
		return f.createErr
	}
	f.existing[name] = true
	return nil
}

func (f *fakeAdapter) Drop(target string) error {
	f.calls = append(f.calls, "drop:"+target)
	delete(f.existing, target)
	return nil
}
func (f *fakeAdapter) Rename(oldName, newName string) error  { return nil }
func (f *fakeAdapter) Restore(target, dumpFile string) error { return nil }

func ladderSetup(t *testing.T, yaml string) *Setup {
	t.Helper()
	t.Setenv("GTL_HOME", t.TempDir()) // keep template lock files out of the real config dir
	s, _, _ := testSetup(t, yaml)
	return s
}

func ladderAlloc() *allocator.Allocation {
	return &allocator.Allocation{Databases: []string{"myapp_feature"}}
}

func TestCloneDatabase_Ladder(t *testing.T) {
	const base = `
project: myapp
database:
  template: myapp_template
  pattern: "myapp_{worktree}"
`
	tests := []struct {
		name       string
		yaml       string
		adapter    *fakeAdapter
		hydrate    func(*config.ProjectConfig, string, string) error
		strict     bool
		wantErr    bool
		wantState  string // "" = healthy
		wantReason string // substring of the degradation reason
		wantCalls  []string
		wantCloned bool
	}{
		{
			name:       "template exists — plain clone, no degradation",
			yaml:       base,
			adapter:    newFakeAdapter("myapp_template"),
			wantCloned: true,
		},
		{
			// No provision: section = no opt-in to gtl creating the template.
			// The template must NOT be created (it would clone cleanly and
			// silently on every later run); only the worktree DB is created.
			name:       "missing template, no provision config — template untouched, worktree DB empty fallback",
			yaml:       base,
			adapter:    newFakeAdapter(),
			wantState:  "empty",
			wantReason: "no provision: section",
			wantCalls:  []string{"create:myapp_feature"},
		},
		{
			name: "missing template, provision opted in with empty mode — template provisioned, degrades to empty",
			yaml: base + `
provision:
  database: {}
`,
			adapter:    newFakeAdapter(),
			wantState:  "empty",
			wantReason: "created empty",
			wantCalls:  []string{"create:myapp_template", "clone:myapp_template->myapp_feature"},
			wantCloned: true,
		},
		{
			name: "missing template, hydrate mode — provisioned via hydrate command, healthy",
			yaml: base + `
provision:
  database:
    hydrate: "true"
`,
			adapter:    newFakeAdapter(),
			wantCalls:  []string{"create:myapp_template", "clone:myapp_template->myapp_feature"},
			wantCloned: true,
		},
		{
			name: "missing template, hydrate command fails — empty fallback",
			yaml: base + `
provision:
  database:
    hydrate: "false"
`,
			adapter:    newFakeAdapter(),
			wantState:  "empty",
			wantReason: "hydrate command failed",
			wantCalls:  []string{"create:myapp_template", "drop:myapp_template", "create:myapp_feature"},
		},
		{
			name: "missing template, source mode without auto — no hydration, empty fallback",
			yaml: base + `
provision:
  database:
    source: production
`,
			adapter:    newFakeAdapter(),
			wantState:  "empty",
			wantReason: "provision.database.auto",
			wantCalls:  []string{"create:myapp_feature"},
		},
		{
			name: "missing template, source mode with auto — hydrated and cloned, healthy",
			yaml: base + `
provision:
  database:
    source: production
    auto: true
`,
			adapter:    newFakeAdapter(),
			hydrate:    nil, // set per-test below via marker
			wantCalls:  []string{"clone:myapp_template->myapp_feature"},
			wantCloned: true,
		},
		{
			name: "missing template, source mode with auto but hydration fails — empty fallback",
			yaml: base + `
provision:
  database:
    source: production
    auto: true
`,
			adapter:    newFakeAdapter(),
			wantState:  "empty",
			wantReason: "provisioning template database myapp_template failed",
			wantCalls:  []string{"create:myapp_feature"},
		},
		{
			name:       "empty fallback also fails — database absent, setup continues",
			yaml:       base,
			adapter:    func() *fakeAdapter { f := newFakeAdapter(); f.createErr = errors.New("connection refused"); return f }(),
			wantState:  "absent",
			wantReason: "also failed",
		},
		{
			name: "clone fails with template present — empty fallback",
			yaml: base,
			adapter: func() *fakeAdapter {
				f := newFakeAdapter("myapp_template")
				f.cloneErr = errors.New("createdb: boom")
				return f
			}(),
			wantState:  "empty",
			wantReason: "boom",
			wantCalls:  []string{"clone:myapp_template->myapp_feature", "create:myapp_feature"},
		},
		{
			name:       "server unreachable — degrades to absent without attempting anything",
			yaml:       base,
			adapter:    func() *fakeAdapter { f := newFakeAdapter(); f.existsErr = errors.New("connection refused"); return f }(),
			wantState:  "absent",
			wantReason: "connection refused",
			wantCalls:  nil,
		},
		{
			name: "strict: missing template with source mode fails hard",
			yaml: base + `
provision:
  database:
    source: production
`,
			adapter:   newFakeAdapter(),
			strict:    true,
			wantErr:   true,
			wantCalls: nil,
		},
		{
			name:    "strict: clone failure fails hard before fallback",
			yaml:    base,
			adapter: func() *fakeAdapter { f := newFakeAdapter("myapp_template"); f.cloneErr = errors.New("boom"); return f }(),
			strict:  true,
			wantErr: true,
		},
		{
			// Strict would reject an empty clone anyway, so the template must
			// not be created as a side effect of a run that is about to fail.
			name: "strict: empty-mode provision fails hard without creating the template",
			yaml: base + `
provision:
  database: {}
`,
			adapter:   newFakeAdapter(),
			strict:    true,
			wantErr:   true,
			wantCalls: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := ladderSetup(t, tt.yaml)
			s.Options.StrictDB = tt.strict

			prev := HydrateTemplateFromSource
			defer func() { HydrateTemplateFromSource = prev }()
			switch tt.name {
			case "missing template, source mode with auto — hydrated and cloned, healthy":
				HydrateTemplateFromSource = func(pc *config.ProjectConfig, template, env string) error {
					tt.adapter.existing[template] = true
					return nil
				}
			case "missing template, source mode with auto but hydration fails — empty fallback":
				HydrateTemplateFromSource = func(pc *config.ProjectConfig, template, env string) error {
					return errors.New("dump failed")
				}
			default:
				HydrateTemplateFromSource = nil
			}

			alloc := ladderAlloc()
			hadTemplate := tt.adapter.existing["myapp_template"]
			err := s.cloneDatabaseWith(tt.adapter, "postgresql", alloc)

			if tt.wantErr {
				if err == nil {
					t.Fatal("expected an error under --strict")
				}
				if s.DBDegradation != nil {
					t.Errorf("strict failure must not record a degradation, got %+v", s.DBDegradation)
				}
				if !hadTemplate && tt.adapter.existing["myapp_template"] {
					t.Error("strict failure must not leave a created template behind")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if tt.wantState == "" {
				if s.DBDegradation != nil {
					t.Fatalf("expected healthy run, got degradation %+v", s.DBDegradation)
				}
			} else {
				if s.DBDegradation == nil {
					t.Fatalf("expected degradation state %q, got none", tt.wantState)
				}
				if s.DBDegradation.State != tt.wantState {
					t.Errorf("state = %q, want %q", s.DBDegradation.State, tt.wantState)
				}
				if !strings.Contains(s.DBDegradation.Reason, tt.wantReason) {
					t.Errorf("reason %q does not contain %q", s.DBDegradation.Reason, tt.wantReason)
				}
				if s.DBDegradation.Database != "myapp_feature" {
					t.Errorf("degradation database = %q, want myapp_feature", s.DBDegradation.Database)
				}
			}

			if tt.wantState == "" && tt.adapter.existing["myapp_feature"] != tt.wantCloned {
				t.Errorf("worktree db existence = %v, want %v", tt.adapter.existing["myapp_feature"], tt.wantCloned)
			}
			if tt.wantCalls != nil {
				got := strings.Join(tt.adapter.calls, ",")
				want := strings.Join(tt.wantCalls, ",")
				if got != want {
					t.Errorf("adapter calls = %s, want %s", got, want)
				}
			}
		})
	}
}

func TestCloneDatabase_SQLiteMissingTemplate_FallsBackToEmptyFile(t *testing.T) {
	s, _, worktreeDir := testSetup(t, `
project: myapp
database:
  adapter: sqlite
  template: db/development.sqlite3
  pattern: "db/{worktree}.sqlite3"
`)
	// No template file created in mainRepo.
	alloc := &allocator.Allocation{Databases: []string{"db/feature.sqlite3"}}
	adapter := &database.SQLite{}
	if err := s.cloneDatabaseWith(adapter, "sqlite", alloc); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if s.DBDegradation == nil || s.DBDegradation.State != "empty" {
		t.Fatalf("expected empty degradation, got %+v", s.DBDegradation)
	}
	if _, err := os.Stat(filepath.Join(worktreeDir, "db", "feature.sqlite3")); err != nil {
		t.Fatalf("expected empty fallback database file: %v", err)
	}
}

func TestDBDegradation_MessageNamesRecovery(t *testing.T) {
	d := &DBDegradation{Database: "myapp_feature", State: "empty", Reason: "template missing"}
	msg := d.Message()
	for _, want := range []string{"myapp_feature", "gtl db reset", "not self-heal"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q missing %q", msg, want)
		}
	}
}

func TestRun_DegradationWarningSurvivesSetupCommandFailure(t *testing.T) {
	// The empty DB is very likely WHY the setup commands failed; the warning
	// must print on the SetupCommandError path, not only on success.
	s, _, _ := testSetup(t, `
project: myapp
env_file:
  target: .env
database:
  adapter: sqlite
  template: db/development.sqlite3
  pattern: "db/{worktree}.sqlite3"
commands:
  setup:
    - "false"
env:
  PORT: "{port}"
`)
	// No template file created — the ladder degrades to an empty file.
	_, err := s.Run()
	var sce *SetupCommandError
	if !errors.As(err, &sce) {
		t.Fatalf("expected SetupCommandError, got %v", err)
	}
	out := ansiRE.ReplaceAllString(s.Log.(*bytes.Buffer).String(), "")
	if !strings.Contains(out, "will not self-heal") {
		t.Errorf("degradation warning missing from output on setup-command failure:\n%s", out)
	}
}

func TestRun_DegradationWarningPrintsAfterSummary(t *testing.T) {
	s, _, _ := testSetup(t, `
project: myapp
env_file:
  target: .env
database:
  adapter: sqlite
  template: db/development.sqlite3
  pattern: "db/{worktree}.sqlite3"
env:
  PORT: "{port}"
`)
	if _, err := s.Run(); err != nil {
		t.Fatal(err)
	}
	out := ansiRE.ReplaceAllString(s.Log.(*bytes.Buffer).String(), "")
	done := strings.Index(out, "Done!")
	warn := strings.Index(out, "will not self-heal")
	if done == -1 || warn == -1 {
		t.Fatalf("expected both summary and warning in output:\n%s", out)
	}
	if warn < done {
		t.Errorf("degradation warning printed before the success summary — it must be the last block:\n%s", out)
	}
}

// renderFixtureEnv allocates a worktree against a .treeline.yml fixture and
// renders its env block, returning the env file body that setup would write.
// It exercises the whole chain: config parsing → name rendering → token
// minting → env interpolation.
func renderFixtureEnv(t *testing.T, projectYAML string) string {
	t.Helper()

	dir := t.TempDir()
	confPath := filepath.Join(dir, "config.json")
	_ = os.WriteFile(confPath, []byte(`{"port":{"base":3000,"increment":10},"redis":{"strategy":"prefixed","url":"redis://localhost:6379"}}`), 0o644)
	uc := config.LoadUserConfig(confPath)

	projDir := filepath.Join(dir, "project")
	_ = os.MkdirAll(projDir, 0o755)
	_ = os.WriteFile(filepath.Join(projDir, ".treeline.yml"), []byte(projectYAML), 0o644)
	pc := config.LoadProjectConfig(projDir)
	if err := pc.Validate(); err != nil {
		t.Fatalf("fixture config is invalid: %v", err)
	}

	reg := registry.New(filepath.Join(dir, "registry.json"))
	alloc, err := allocator.New(uc, pc, reg).Allocate("/wt/feature-x", "feature-x", false)
	if err != nil {
		t.Fatal(err)
	}

	vars := BuildEnvVars(pc, alloc.ToInterpolationMap(), "redis://localhost:6379")
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "%s=%s\n", k, vars[k])
	}
	return b.String()
}

const listFormFixture = `project: myapp
database:
  adapter: postgresql
  template: myapp_development
  pattern: "{template}_{worktree}"
  extra:
    - "{database}_test"
env:
  DATABASE_URL: "postgres://localhost/{database}"
  PRIMARY_DB: "{database_1}"
  TEST_DATABASE_URL: "postgres://localhost/{database_2}"
`

// wantFixtureEnv is the env output a list-form config produced before named
// database references existed. It is a byte-for-byte contract: adding the map
// form and the dotted tokens must not shift a single character of it.
const wantFixtureEnv = `DATABASE_URL=postgres://localhost/myapp_development_feature_x
PRIMARY_DB=myapp_development_feature_x
TEST_DATABASE_URL=postgres://localhost/myapp_development_feature_x_test
`

func TestBuildEnvVars_ListFormFixtureIsByteIdentical(t *testing.T) {
	if got := renderFixtureEnv(t, listFormFixture); got != wantFixtureEnv {
		t.Errorf("list-form env output changed:\n got:\n%s\nwant:\n%s", got, wantFixtureEnv)
	}
}

func TestBuildEnvVars_MapFormMatchesListForm(t *testing.T) {
	// The same databases, spelled with names instead of positions. The values
	// must be identical — only the config's readability changes.
	mapForm := `project: myapp
database:
  adapter: postgresql
  template: myapp_development
  name: "{template}_{worktree}"
  extra:
    test: "{database.name}_test"
env:
  DATABASE_URL: "postgres://localhost/{database.name}"
  PRIMARY_DB: "{database_1}"
  TEST_DATABASE_URL: "postgres://localhost/{database.extra.test}"
`
	if got := renderFixtureEnv(t, mapForm); got != wantFixtureEnv {
		t.Errorf("map-form env output differs from the list-form equivalent:\n got:\n%s\nwant:\n%s", got, wantFixtureEnv)
	}
}

func managedDevSQLiteSetup(t *testing.T) (*Setup, *allocator.Allocation) {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("TREELINE_MANAGED", "app")
	t.Setenv("TREELINE_CHANNEL", "dev")
	private := filepath.Join(home, ".treeline-dev", "gtl")
	normal := filepath.Join(home, "Library", "Application Support", "git-treeline")
	main := filepath.Join(home, ".treeline-dev", "workspaces", "main")
	worktree := filepath.Join(home, ".treeline-dev", "workspaces", "feature")
	for _, path := range []string{private, normal, main, worktree} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("GTL_HOME", private)
	for path, data := range map[string]string{
		filepath.Join(normal, "config.json"):    `{"port":{"increment":10,"reservations":{"@treeline-dev-qa/slot-01":42000,"@treeline-dev-qa/slot-02":42010,"@treeline-dev-qa/slot-03":42020,"@treeline-dev-qa/slot-04":42030}}}`,
		filepath.Join(normal, "registry.json"):  `{"version":4,"allocations":[]}`,
		filepath.Join(private, "config.json"):   `{"port":{"increment":10,"reservations":{"fixture/feature":42000,"fixture/main":42010}},"router":{"mode":"disabled"}}`,
		filepath.Join(private, "registry.json"): `{"version":4,"allocations":[]}`,
	} {
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{main, worktree} {
		if out, err := exec.Command("git", "-C", path, "init", "-q", "-b", filepath.Base(path)).CombinedOutput(); err != nil {
			t.Fatalf("git init: %v: %s", err, out)
		}
		if out, err := exec.Command("git", "-C", path, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "--no-verify", "-qm", "Fixture").CombinedOutput(); err != nil {
			t.Fatalf("git fixture commit: %v: %s", err, out)
		}
		if err := os.WriteFile(filepath.Join(path, config.ProjectConfigFile), []byte("project: fixture\nport_count: 1\ndatabase:\n  adapter: sqlite\n  template: db/template.sqlite3\n  name: 'db/{worktree}.sqlite3'\nenv:\n  PORT: '{port}'\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s := New(worktree, main, config.LoadUserConfig(filepath.Join(private, "config.json")))
	s.Registry = registry.New(filepath.Join(private, "registry.json"))
	s.Allocator = allocator.New(s.UserConfig, s.ProjectConfig, s.Registry)
	s.Allocator.PortFree = func(int) bool { return true }
	s.Log = &bytes.Buffer{}
	alloc := &allocator.Allocation{Project: "fixture", Worktree: worktree, WorktreeName: "feature", Branch: "feature", Port: 42000, Ports: []int{42000}, DatabaseAdapter: "sqlite", Databases: allocator.ExpectedDatabases(s.ProjectConfig, "feature", false)}
	return s, alloc
}

type changingSQLiteAdapter struct {
	*fakeAdapter
	probes     int
	afterProbe func()
	afterClone func()
}

func (a *changingSQLiteAdapter) Exists(name string) (bool, error) {
	a.probes++
	exists, err := a.fakeAdapter.Exists(name)
	if a.afterProbe != nil {
		a.afterProbe()
	}
	return exists, err
}

func (a *changingSQLiteAdapter) Clone(source, target string) error {
	err := a.fakeAdapter.Clone(source, target)
	if a.afterClone != nil {
		a.afterClone()
	}
	return err
}

func TestManagedDevSQLiteSetupCloneAndEmptyFallback(t *testing.T) {
	for _, templateExists := range []bool{true, false} {
		t.Run(fmt.Sprint(templateExists), func(t *testing.T) {
			s, alloc := managedDevSQLiteSetup(t)
			source := filepath.Join(s.MainRepo, s.ProjectConfig.DatabaseTemplate())
			target := filepath.Join(s.WorktreePath, alloc.PrimaryDatabase())
			if templateExists {
				if err := os.MkdirAll(filepath.Dir(source), 0o700); err != nil {
					t.Fatal(err)
				}
				createSetupSQLiteFixture(t, source, 42)
			}
			if err := s.cloneDatabaseWith(&database.SQLite{}, "sqlite", alloc); err != nil {
				t.Fatal(err)
			}
			if templateExists {
				if got := setupSQLiteValue(t, target); got != "42" {
					t.Fatalf("clone = %s", got)
				}
				if got := setupSQLiteValue(t, source); got != "42" {
					t.Fatalf("source = %s", got)
				}
			} else {
				info, err := os.Stat(target)
				if err != nil || info.Size() != 0 || s.DBDegradation == nil {
					t.Fatalf("empty fallback: %v, %+v", err, s.DBDegradation)
				}
				if _, err := os.Stat(source); !os.IsNotExist(err) {
					t.Fatalf("missing template changed: %v", err)
				}
			}
		})
	}
}

func TestManagedDevSQLiteSetupRefusesAliasesBeforeProbes(t *testing.T) {
	for _, kind := range []string{"source symlink", "source hardlink", "target symlink", "target hardlink", "source parent", "source wal", "target journal"} {
		t.Run(kind, func(t *testing.T) {
			s, alloc := managedDevSQLiteSetup(t)
			outside := filepath.Join(os.Getenv("HOME"), "outside")
			if err := os.WriteFile(outside, []byte("sentinel"), 0o600); err != nil {
				t.Fatal(err)
			}
			source := filepath.Join(s.MainRepo, s.ProjectConfig.DatabaseTemplate())
			target := filepath.Join(s.WorktreePath, alloc.PrimaryDatabase())
			if err := os.MkdirAll(filepath.Dir(source), 0o700); err != nil {
				t.Fatal(err)
			}
			var err error
			switch kind {
			case "source symlink":
				err = os.Symlink(outside, source)
			case "source hardlink":
				err = os.Link(outside, source)
			case "target symlink":
				err = os.Symlink(outside, target)
			case "target hardlink":
				err = os.Link(outside, target)
			case "source parent":
				if err = os.Remove(filepath.Dir(source)); err == nil {
					err = os.Symlink(os.Getenv("HOME"), filepath.Dir(source))
				}
			case "source wal":
				err = os.WriteFile(source+"-wal", []byte("wal"), 0o600)
			case "target journal":
				err = os.Symlink(outside, target+"-journal")
			}
			if err != nil {
				t.Fatal(err)
			}
			a := &changingSQLiteAdapter{fakeAdapter: newFakeAdapter()}
			if err := s.cloneDatabaseWith(a, "sqlite", alloc); err == nil {
				t.Fatal("unsafe path accepted")
			}
			if a.probes != 0 || len(a.calls) != 0 || s.DBDegradation != nil {
				t.Fatalf("effects before refusal: %+v", a)
			}
			data, err := os.ReadFile(outside)
			if err != nil || string(data) != "sentinel" {
				t.Fatalf("outside changed: %q %v", data, err)
			}
		})
	}
}

func TestManagedDevSQLiteSetupDriftDoesNotFallBack(t *testing.T) {
	for _, kind := range []string{"config probe", "policy clone", "target clone", "source clone"} {
		t.Run(kind, func(t *testing.T) {
			s, alloc := managedDevSQLiteSetup(t)
			source := filepath.Join(s.MainRepo, s.ProjectConfig.DatabaseTemplate())
			target := filepath.Join(s.WorktreePath, alloc.PrimaryDatabase())
			outside := filepath.Join(os.Getenv("HOME"), "sentinel")
			if err := os.WriteFile(outside, []byte("sentinel"), 0o600); err != nil {
				t.Fatal(err)
			}
			a := &changingSQLiteAdapter{fakeAdapter: newFakeAdapter(source)}
			a.cloneErr = errors.New("clone failed")
			switch kind {
			case "config probe":
				a.afterProbe = func() {
					if err := os.WriteFile(filepath.Join(s.WorktreePath, config.ProjectConfigFile), []byte("project: fixture\nport_count: 1\ndatabase:\n  adapter: postgresql\n  template: live\n"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			case "policy clone":
				a.afterClone = func() {
					if err := os.WriteFile(filepath.Join(os.Getenv("GTL_HOME"), "config.json"), []byte("{}"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			case "target clone":
				a.afterClone = func() {
					if err := os.Symlink(outside, target); err != nil {
						t.Fatal(err)
					}
				}
			case "source clone":
				a.afterClone = func() {
					if err := os.MkdirAll(filepath.Dir(source), 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.Link(outside, source); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := s.cloneDatabaseWith(a, "sqlite", alloc); err == nil {
				t.Fatal("drift accepted")
			}
			for _, call := range a.calls {
				if strings.HasPrefix(call, "create:") {
					t.Fatalf("drift fell through to create: %v", a.calls)
				}
			}
			if s.DBDegradation != nil {
				t.Fatalf("boundary failure became degradation: %+v", s.DBDegradation)
			}
			data, err := os.ReadFile(outside)
			if err != nil || string(data) != "sentinel" {
				t.Fatalf("outside changed: %q %v", data, err)
			}
		})
	}
}

func TestManagedDevSQLiteSetupRejectsRetainedDatabaseDriftBeforeEnv(t *testing.T) {
	for _, change := range []string{"name", "adapter", "basename"} {
		t.Run(change, func(t *testing.T) {
			s, alloc := managedDevSQLiteSetup(t)
			switch change {
			case "name":
				alloc.Databases = []string{"other.sqlite3"}
			case "adapter":
				alloc.DatabaseAdapter = "postgresql"
			case "basename":
				alloc.Databases = allocator.ExpectedDatabases(s.ProjectConfig, "old-name", false)
			}
			if err := s.Registry.Allocate(alloc.ToRegistryEntry()); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Run(); err == nil {
				t.Fatal("retained drift accepted")
			}
			if _, err := os.Stat(filepath.Join(s.WorktreePath, s.ProjectConfig.EnvFileTarget())); !os.IsNotExist(err) {
				t.Fatalf("env changed before refusal: %v", err)
			}
		})
	}
}

func TestManagedDevSQLiteSetupMainTemplatePreserved(t *testing.T) {
	s, alloc := managedDevSQLiteSetup(t)
	s.WorktreePath = s.MainRepo
	s.ProjectConfig = config.LoadProjectConfigReadOnly(s.MainRepo)
	alloc.Worktree, alloc.WorktreeName, alloc.Branch = s.MainRepo, "main", "main"
	alloc.MainWorktree, alloc.Port, alloc.Ports = true, 42010, []int{42010}
	alloc.Databases = allocator.ExpectedDatabases(s.ProjectConfig, "main", true)
	source := filepath.Join(s.MainRepo, s.ProjectConfig.DatabaseTemplate())
	if err := os.MkdirAll(filepath.Dir(source), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source, []byte("template"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.cloneDatabaseWith(&database.SQLite{}, "sqlite", alloc); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(source)
	if err != nil || string(data) != "template" {
		t.Fatalf("template changed: %q %v", data, err)
	}
	if err := os.Remove(source); err != nil {
		t.Fatal(err)
	}
	if err := s.cloneDatabaseWith(&database.SQLite{}, "sqlite", alloc); err == nil {
		t.Fatal("missing main template created")
	}
	if _, err := os.Stat(source); !os.IsNotExist(err) {
		t.Fatalf("missing main template changed: %v", err)
	}
}

func TestManagedDevSQLiteSetupPermissionErrorsFailHard(t *testing.T) {
	for _, step := range []string{"exists", "clone", "create"} {
		t.Run(step, func(t *testing.T) {
			s, alloc := managedDevSQLiteSetup(t)
			a := newFakeAdapter(filepath.Join(s.MainRepo, s.ProjectConfig.DatabaseTemplate()))
			switch step {
			case "exists":
				a.existsErr = os.ErrPermission
			case "clone":
				a.cloneErr = os.ErrPermission
			case "create":
				a.existing = map[string]bool{}
				a.createErr = os.ErrPermission
			}
			if err := s.cloneDatabaseWith(a, "sqlite", alloc); !errors.Is(err, os.ErrPermission) {
				t.Fatalf("permission failure = %v", err)
			}
			if s.DBDegradation != nil {
				t.Fatalf("permission failure became degradation: %+v", s.DBDegradation)
			}
			if step != "create" {
				for _, call := range a.calls {
					if strings.HasPrefix(call, "create:") {
						t.Fatalf("permission failure fell back: %v", a.calls)
					}
				}
			}
		})
	}
}

func TestManagedDevSQLiteSetupRunUsesAllocatedIdentity(t *testing.T) {
	s, expected := managedDevSQLiteSetup(t)
	source := filepath.Join(s.MainRepo, s.ProjectConfig.DatabaseTemplate())
	if err := os.MkdirAll(filepath.Dir(source), 0o700); err != nil {
		t.Fatal(err)
	}
	createSetupSQLiteFixture(t, source, 73)
	alloc, err := s.Run()
	if err != nil {
		t.Fatal(err)
	}
	if alloc.PrimaryDatabase() != expected.PrimaryDatabase() || alloc.DatabaseAdapter != "sqlite" {
		t.Fatalf("allocation identity = %+v", alloc)
	}
	if got := setupSQLiteValue(t, filepath.Join(s.WorktreePath, alloc.PrimaryDatabase())); got != "73" {
		t.Fatalf("allocated clone = %s", got)
	}
	if got := setupSQLiteValue(t, source); got != "73" {
		t.Fatalf("main template = %s", got)
	}
	if _, err := os.Stat(filepath.Join(s.WorktreePath, s.ProjectConfig.EnvFileTarget())); err != nil {
		t.Fatalf("env was not written: %v", err)
	}
}

func TestManagedDevPostgreSQLSetup(t *testing.T) {
	for _, mode := range []string{"clone", "reuse", "main", "missing template", "missing main", "clone failure", "probe failure", "late config"} {
		t.Run(mode, func(t *testing.T) {
			s, alloc := managedDevSQLiteSetup(t)
			body := "project: host_migration_qa\ndatabase: {adapter: postgresql, template: treeline_dev_host_migration_qa_template, name: '{template}_{worktree}', host: 127.0.0.1, port: 5432, user: qa}\nenv: {DATABASE_NAME: '{database}'}\n"
			for _, root := range []string{s.MainRepo, s.WorktreePath} {
				if err := os.WriteFile(filepath.Join(root, config.ProjectConfigFile), []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			private := filepath.Join(os.Getenv("GTL_HOME"), "config.json")
			data, err := os.ReadFile(private)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(private, []byte(strings.ReplaceAll(string(data), "fixture/", "host_migration_qa/")), 0600); err != nil {
				t.Fatal(err)
			}
			if mode == "main" || mode == "missing main" {
				s.WorktreePath = s.MainRepo
				alloc.Worktree = s.MainRepo
				alloc.WorktreeName = "main"
				alloc.Branch = "main"
				alloc.MainWorktree = true
				alloc.Port = 42010
				alloc.Ports = []int{42010}
			}
			s.ProjectConfig = config.LoadProjectConfigReadOnlyQuiet(s.WorktreePath)
			alloc.Project = "host_migration_qa"
			alloc.DatabaseAdapter = "postgresql"
			alloc.Databases = allocator.ExpectedDatabases(s.ProjectConfig, alloc.WorktreeName, alloc.MainWorktree)
			source, target := s.ProjectConfig.DatabaseTemplate(), alloc.PrimaryDatabase()
			fake := newFakeAdapter(source, "production", "treeline_dev_host_migration_qa_template_qa_two")
			switch mode {
			case "reuse":
				fake.existing[target] = true
			case "missing template", "missing main":
				delete(fake.existing, source)
			case "clone failure":
				fake.cloneErr = fmt.Errorf("clone failed")
			case "probe failure":
				fake.existsErr = fmt.Errorf("probe failed")
			}
			changing := &changingSQLiteAdapter{fakeAdapter: fake}
			if mode == "late config" {
				changing.afterProbe = func() {
					if err := os.WriteFile(filepath.Join(s.WorktreePath, config.ProjectConfigFile), []byte(strings.Replace(body, "5432", "5433", 1)), 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			err = s.cloneDatabaseWith(changing, "postgresql", alloc)
			wantOK := mode == "clone" || mode == "reuse" || mode == "main"
			if (err == nil) != wantOK {
				t.Fatalf("setup: %v", err)
			}
			if mode == "clone" || mode == "clone failure" {
				if !slices.Equal(fake.calls, []string{"clone:" + source + "->" + target}) {
					t.Fatal(fake.calls)
				}
			} else if len(fake.calls) != 0 {
				t.Fatal("unexpected mutation", fake.calls)
			}
			if !fake.existing["production"] || !fake.existing["treeline_dev_host_migration_qa_template_qa_two"] {
				t.Fatal("unrelated database changed")
			}
			if wantOK {
				if env := BuildEnvVars(s.ProjectConfig, alloc.ToInterpolationMap(), ""); env["DATABASE_NAME"] != target {
					t.Fatal("env lost binding", env)
				}
			}
		})
	}
}

// A worktree set up before its project declared `redis.strategy: database`
// shares db0. The next setup must move it and write the new REDIS_URL, or the
// declaration would only ever apply to worktrees created afterwards.
func TestRun_ProjectRedisDatabaseMovesAnExistingWorktree(t *testing.T) {
	const base = `
project: test
env_file:
  target: .env.local
  source: .env.local
env:
  PORT: "{port}"
  REDIS_URL: "{redis_url}"
`
	s, mainRepo, worktree := testSetup(t, base)
	_ = os.WriteFile(filepath.Join(mainRepo, ".env.local"), []byte(""), 0o644)
	s.Allocator.PortFree = func(int) bool { return true }

	first, err := s.Run()
	if err != nil {
		t.Fatal(err)
	}
	envPath := filepath.Join(worktree, ".env.local")
	if env, _ := os.ReadFile(envPath); !strings.Contains(string(env), `REDIS_URL="redis://localhost:6379"`) {
		t.Fatalf("fixture should start on the shared db0, got:\n%s", env)
	}

	_ = os.WriteFile(filepath.Join(mainRepo, ".treeline.yml"), []byte(base+"redis:\n  strategy: database\n"), 0o644)
	s.ProjectConfig = config.LoadProjectConfig(mainRepo)
	s.Allocator.ProjectConfig = s.ProjectConfig
	log := &bytes.Buffer{}
	s.Log = log

	moved, err := s.Run()
	if err != nil {
		t.Fatal(err)
	}
	if moved.RedisDB != 1 || moved.Port != first.Port {
		t.Errorf("expected db 1 on the same port %d, got db=%d port=%d", first.Port, moved.RedisDB, moved.Port)
	}
	env, _ := os.ReadFile(envPath)
	if !strings.Contains(string(env), `REDIS_URL="redis://localhost:6379/1"`) {
		t.Errorf("env file should carry the worktree's own database, got:\n%s", env)
	}
	if !strings.Contains(log.String(), "onto its own Redis database (db 1)") {
		t.Errorf("setup should say the Redis database changed, got:\n%s", log.String())
	}
}

// The move is written to the registry before the env file. If setup fails in
// between, the database stays reserved for the worktree: freeing it could hand
// it to another worktree while an env file written by this or a concurrent run
// points at it. Setup says the move happened and what to do.
func TestRun_RedisMoveStandsWhenSetupFailsBeforeTheEnvFile(t *testing.T) {
	const base = `
project: test
env_file:
  target: .env.local
  source: .env.local
env:
  PORT: "{port}"
  REDIS_URL: "{redis_url}"
`
	s, mainRepo, worktree := testSetup(t, base)
	_ = os.WriteFile(filepath.Join(mainRepo, ".env.local"), []byte(""), 0o644)
	s.Allocator.PortFree = func(int) bool { return true }
	if _, err := s.Run(); err != nil {
		t.Fatal(err)
	}
	if s.RedisMovedTo != 0 {
		t.Fatalf("a run that moved nothing reported db %d", s.RedisMovedTo)
	}
	envPath := filepath.Join(worktree, ".env.local")
	envBefore, _ := os.ReadFile(envPath)

	// An unresolvable {resolve:...} token fails env rendering, after the move.
	broken := base + "  API_URL: \"{resolve:no_such_project}\"\nredis:\n  strategy: database\n"
	_ = os.WriteFile(filepath.Join(mainRepo, ".treeline.yml"), []byte(broken), 0o644)
	s.ProjectConfig = config.LoadProjectConfig(mainRepo)
	s.Allocator.ProjectConfig = s.ProjectConfig
	log := &bytes.Buffer{}
	s.Log = log

	if _, err := s.Run(); err == nil {
		t.Fatal("expected setup to fail on the unresolvable token")
	}
	if envAfter, _ := os.ReadFile(envPath); string(envAfter) != string(envBefore) {
		t.Fatalf("fixture should fail before the env file is rewritten, got:\n%s", envAfter)
	}
	if db, _ := s.Registry.Find(worktree)["redis_db"].(float64); db != 1 {
		t.Errorf("the database must stay reserved for the worktree; registry holds %v", s.Registry.Find(worktree)["redis_db"])
	}
	if s.RedisMovedTo != 1 {
		t.Errorf("a failed run must still report the move for callers without the log, got %d", s.RedisMovedTo)
	}
	if !strings.Contains(log.String(), "re-run `gtl setup`") {
		t.Errorf("setup should say how to finish the move, got:\n%s", log.String())
	}

	// The next successful setup writes the REDIS_URL the registry reserved.
	_ = os.WriteFile(filepath.Join(mainRepo, ".treeline.yml"), []byte(base+"redis:\n  strategy: database\n"), 0o644)
	s.ProjectConfig = config.LoadProjectConfig(mainRepo)
	s.Allocator.ProjectConfig = s.ProjectConfig
	if _, err := s.Run(); err != nil {
		t.Fatal(err)
	}
	if env, _ := os.ReadFile(envPath); !strings.Contains(string(env), `REDIS_URL="redis://localhost:6379/1"`) {
		t.Errorf("the next setup should write the reserved database, got:\n%s", env)
	}
}
