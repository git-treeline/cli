package cmd

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/git-treeline/cli/internal/config"
	"github.com/git-treeline/cli/internal/detect"
	"github.com/git-treeline/cli/internal/proxy"
	"github.com/git-treeline/cli/internal/registry"
	setupPkg "github.com/git-treeline/cli/internal/setup"
	"github.com/spf13/cobra"
)

func isolateInitGlobals(t *testing.T) {
	t.Helper()
	project, templateDB, skipAgent, refresh := initProject, initTemplateDB, initSkipAgentConfig, initRefreshAgentContext
	initProject, initTemplateDB, initSkipAgentConfig, initRefreshAgentContext = "", "", false, false
	t.Cleanup(func() {
		initProject, initTemplateDB, initSkipAgentConfig, initRefreshAgentContext = project, templateDB, skipAgent, refresh
	})
}

func TestResolveRepoRootPreservesOtherProbeErrors(t *testing.T) {
	cmd := &cobra.Command{}
	root, err := resolveRepoRoot(cmd, filepath.Join(t.TempDir(), "missing"))
	if err == nil {
		t.Fatal("expected repository resolution error")
	}
	if root != "" {
		t.Fatalf("root = %q, want empty", root)
	}
	var cliError *CliError
	if errors.As(err, &cliError) {
		t.Fatalf("non-repository-probe error was replaced with CliError: %v", err)
	}
	if !strings.Contains(err.Error(), "resolving Git repository") {
		t.Fatalf("error lost repository context: %v", err)
	}
	if !cmd.SilenceUsage {
		t.Fatal("repository probe error should suppress command usage")
	}
}

func TestInitCmd_OutsideGitRepoReturnsCliErrorWithoutWrites(t *testing.T) {
	isolateInitGlobals(t)
	dir := t.TempDir()
	t.Chdir(dir)
	gtlHome := filepath.Join(t.TempDir(), "gtl-home")
	t.Setenv("GTL_HOME", gtlHome)

	err := initCmd.RunE(initCmd, nil)
	var cliError *CliError
	if !errors.As(err, &cliError) {
		t.Fatalf("expected *CliError, got %T: %v", err, err)
	}
	if !strings.Contains(cliError.Message, "Git repository") {
		t.Errorf("expected not-in-repo message, got %q", cliError.Message)
	}
	for _, path := range []string{
		filepath.Join(dir, config.ProjectConfigFile),
		filepath.Join(dir, ".git"),
		gtlHome,
	} {
		if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
			t.Errorf("expected no write at %s, stat error = %v", path, statErr)
		}
	}
}

func TestInitCmd_NestedWritesConfigAtRootAndHookAtMainRepo(t *testing.T) {
	isolateInitGlobals(t)
	dir := t.TempDir()
	initGitRepo(t, dir)
	nested := filepath.Join(dir, "apps", "web")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(nested)
	t.Setenv("GTL_HOME", filepath.Join(t.TempDir(), "gtl-home"))
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", "")

	if err := initCmd.RunE(initCmd, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, config.ProjectConfigFile)); err != nil {
		t.Fatalf("expected init to create config at repo root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(nested, config.ProjectConfigFile)); !os.IsNotExist(err) {
		t.Errorf("expected no nested config, stat error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "AGENTS.md")); err != nil {
		t.Fatalf("expected agent context at repo root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(nested, "AGENTS.md")); !os.IsNotExist(err) {
		t.Errorf("expected no nested agent context, stat error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git", "hooks", "post-checkout")); err != nil {
		t.Fatalf("expected hook in main repo: %v", err)
	}
}

func TestInitCmd_LinkedWorktreeUsesLinkedRootAndMainHook(t *testing.T) {
	isolateInitGlobals(t)
	dir := t.TempDir()
	initGitRepo(t, dir)
	for _, args := range [][]string{
		{"-C", dir, "config", "user.name", "test"},
		{"-C", dir, "config", "user.email", "test@example.com"},
		{"-C", dir, "commit", "--allow-empty", "-m", "init"},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	linked := filepath.Join(t.TempDir(), "linked")
	if out, err := exec.Command("git", "-C", dir, "worktree", "add", "-b", "feature", linked).CombinedOutput(); err != nil {
		t.Fatalf("git worktree add: %v\n%s", err, out)
	}
	t.Chdir(linked)
	t.Setenv("GTL_HOME", filepath.Join(t.TempDir(), "gtl-home"))
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", "")

	if err := initCmd.RunE(initCmd, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(linked, config.ProjectConfigFile)); err != nil {
		t.Fatalf("expected config in linked worktree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(linked, "AGENTS.md")); err != nil {
		t.Fatalf("expected context in linked worktree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git", "hooks", "post-checkout")); err != nil {
		t.Fatalf("expected hook in main repository: %v", err)
	}
	if _, err := os.Stat(filepath.Join(linked, ".git", "hooks", "post-checkout")); err == nil {
		t.Fatal("unexpected hook in linked worktree")
	}
}

func TestInstallCmd_OutsideGitRepoReturnsCliErrorWithoutWrites(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	gtlHome := filepath.Join(t.TempDir(), "gtl-home")
	t.Setenv("GTL_HOME", gtlHome)

	err := installCmd.RunE(installCmd, nil)
	var cliError *CliError
	if !errors.As(err, &cliError) {
		t.Fatalf("expected *CliError, got %T: %v", err, err)
	}
	if !strings.Contains(cliError.Message, "Git repository") {
		t.Errorf("expected not-in-repo message, got %q", cliError.Message)
	}
	for _, path := range []string{
		filepath.Join(dir, config.ProjectConfigFile),
		filepath.Join(dir, ".git"),
		gtlHome,
	} {
		if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
			t.Errorf("expected no write at %s, stat error = %v", path, statErr)
		}
	}
}

func TestInitCmd_PartialGitHooksOutsideRepoLeavesHookUnchanged(t *testing.T) {
	isolateInitGlobals(t)
	dir := t.TempDir()
	hooksDir := filepath.Join(dir, ".git", "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hook := filepath.Join(hooksDir, "post-checkout")
	original := "#!/bin/sh\necho existing\n"
	if err := os.WriteFile(hook, []byte(original), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	gtlHome := filepath.Join(t.TempDir(), "gtl-home")
	t.Setenv("GTL_HOME", gtlHome)

	err := initCmd.RunE(initCmd, nil)
	var cliError *CliError
	if !errors.As(err, &cliError) {
		t.Fatalf("expected *CliError, got %T: %v", err, err)
	}
	data, readErr := os.ReadFile(hook)
	if readErr != nil {
		t.Fatalf("reading existing hook: %v", readErr)
	}
	if string(data) != original {
		t.Fatalf("existing hook changed: %q", data)
	}
	for _, path := range []string{
		filepath.Join(dir, config.ProjectConfigFile),
		gtlHome,
	} {
		if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
			t.Errorf("expected no write at %s, stat error = %v", path, statErr)
		}
	}
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stdout
	os.Stdout = w
	fn()
	_ = w.Close()
	os.Stdout = orig
	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	return buf.String()
}

func loadTestUserConfig(t *testing.T) *config.UserConfig {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"port":{"base":41000,"increment":10},"redis":{"strategy":"prefixed","url":"redis://localhost:6379"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	return config.LoadUserConfig(path)
}

func TestInstallCmd_MissingProjectConfig(t *testing.T) {
	dir := t.TempDir()
	initGitRepo(t, dir)
	t.Chdir(dir)
	t.Setenv("GTL_HOME", filepath.Join(t.TempDir(), "gtl-home"))
	t.Setenv("GTL_HEADLESS", "1")
	oldRegistryPath := setupPkg.RegistryPath
	setupPkg.RegistryPath = filepath.Join(t.TempDir(), "registry.json")
	t.Cleanup(func() { setupPkg.RegistryPath = oldRegistryPath })

	err := installCmd.RunE(installCmd, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".treeline.yml")); err != nil {
		t.Fatalf("expected install to create .treeline.yml: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git", "hooks", "post-checkout")); err != nil {
		t.Fatalf("expected install to install post-checkout hook: %v", err)
	}
}

func TestInstallCmd_MissingProjectConfigFromSubdirInitializesRepoRoot(t *testing.T) {
	dir := t.TempDir()
	initGitRepo(t, dir)
	subdir := filepath.Join(dir, "apps", "web")
	if err := os.MkdirAll(subdir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(subdir)
	t.Setenv("GTL_HOME", filepath.Join(t.TempDir(), "gtl-home"))
	t.Setenv("GTL_HEADLESS", "1")
	oldRegistryPath := setupPkg.RegistryPath
	setupPkg.RegistryPath = filepath.Join(t.TempDir(), "registry.json")
	t.Cleanup(func() { setupPkg.RegistryPath = oldRegistryPath })

	if err := installCmd.RunE(installCmd, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".treeline.yml")); err != nil {
		t.Fatalf("expected install to create .treeline.yml at repo root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(subdir, ".treeline.yml")); !os.IsNotExist(err) {
		t.Fatalf("expected no nested .treeline.yml in subdir, got err=%v", err)
	}
}

func TestRunInitForNew_RailsUsesDetectedTemplateDatabase(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "honolulu-v1")
	if err := os.MkdirAll(filepath.Join(dir, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Gemfile"), []byte("gem 'rails'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config", "application.rb"), []byte("module HonoluluV1\nend\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config", "database.yml"), []byte(`default: &default
  adapter: postgresql

development:
  <<: *default
  database: honolulu_v1_development
`), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := runInitForNew(dir, detect.Detect(dir)); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(filepath.Join(dir, ".treeline.yml"))
	if err != nil {
		t.Fatal(err)
	}
	content := string(data)
	if !strings.Contains(content, "project: honolulu_v1") {
		t.Errorf("expected project from Rails app name, got:\n%s", content)
	}
	if !strings.Contains(content, "template: honolulu_v1_development") {
		t.Errorf("expected Rails template DB from database.yml, got:\n%s", content)
	}
	if strings.Contains(content, "template: honolulu-v1_development") {
		t.Errorf("expected no hyphenated PostgreSQL template DB, got:\n%s", content)
	}
}

func TestDefaultTemplateDB_SanitizesProjectForPostgreSQL(t *testing.T) {
	if got := defaultTemplateDB("honolulu-v1", &detect.Result{Framework: "rails"}); got != "honolulu_v1_development" {
		t.Errorf("expected sanitized Rails template DB, got %q", got)
	}
	if got := defaultTemplateDB("123-api", &detect.Result{Framework: "phoenix"}); got != "db_123_api_dev" {
		t.Errorf("expected sanitized Phoenix template DB, got %q", got)
	}
}

func TestInstallCmd_HappyPathInstallsHookAndAllocates(t *testing.T) {
	dir := t.TempDir()
	initGitRepo(t, dir)
	t.Chdir(dir)
	t.Setenv("GTL_HOME", filepath.Join(t.TempDir(), "gtl-home"))
	t.Setenv("GTL_HEADLESS", "1")

	oldRegistryPath := setupPkg.RegistryPath
	setupPkg.RegistryPath = filepath.Join(t.TempDir(), "registry.json")
	t.Cleanup(func() { setupPkg.RegistryPath = oldRegistryPath })

	yml := "project: installtest\nport_count: 1\nenv_file: .env.test\nenv:\n  PORT: \"{port}\"\n"
	if err := os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(yml), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := installCmd.RunE(installCmd, nil); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join(dir, ".git", "hooks", "post-checkout")); err != nil {
		t.Fatalf("expected post-checkout hook installed: %v", err)
	}
	resolvedDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		resolvedDir = dir
	}
	envData, err := os.ReadFile(filepath.Join(resolvedDir, ".env.test"))
	if err != nil {
		t.Fatalf("expected env file written: %v", err)
	}
	if !strings.Contains(string(envData), "PORT=") {
		t.Errorf("expected PORT in env file, got:\n%s", string(envData))
	}

	uc := config.LoadUserConfig("")
	if got := uc.RouterDomain(); got != "prt.dev" {
		t.Errorf("expected install-created config to default router domain to prt.dev, got %q", got)
	}
	if !uc.HasExplicitRouterDomain() {
		t.Error("expected install-created config to persist router.domain explicitly")
	}
}

func TestInstallCmd_DriftResolveReallocates(t *testing.T) {
	dir := t.TempDir()
	initGitRepo(t, dir)
	t.Chdir(dir)
	t.Setenv("GTL_HOME", filepath.Join(t.TempDir(), "gtl-home"))
	t.Setenv("GTL_HEADLESS", "1")

	oldRegistryPath := setupPkg.RegistryPath
	setupPkg.RegistryPath = ""
	t.Cleanup(func() { setupPkg.RegistryPath = oldRegistryPath })

	yml := "project: new_name\nport_count: 1\nenv_file: .env.test\nenv:\n  PORT: \"{port}\"\n"
	if err := os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(yml), 0o644); err != nil {
		t.Fatal(err)
	}

	reg := registry.New("")
	if err := reg.Allocate(registry.Allocation{
		"worktree": dir,
		"project":  "old_name",
		"port":     float64(41000),
	}); err != nil {
		t.Fatal(err)
	}

	origInput := driftReader
	driftReader = bufio.NewReader(strings.NewReader("3\ny\n"))
	t.Cleanup(func() { driftReader = origInput })

	if err := installCmd.RunE(installCmd, nil); err != nil {
		t.Fatal(err)
	}

	alloc := reg.Find(dir)
	if alloc == nil {
		t.Fatal("expected install to reallocate after drift resolve")
	}
	if got := registry.GetString(alloc, "project"); got != "new_name" {
		t.Errorf("expected reallocated project new_name, got %q", got)
	}
}

func TestMaybeOfferServeInstall_HeadlessSkipsPrompt(t *testing.T) {
	t.Setenv("GTL_HOME", filepath.Join(t.TempDir(), "gtl-home"))
	t.Setenv("GTL_HEADLESS", "1")

	uc := loadTestUserConfig(t)
	out := captureStdout(t, func() {
		if err := maybeOfferServeInstall(uc); err != nil {
			t.Fatal(err)
		}
	})
	if strings.Contains(out, "HTTPS router setup:") {
		t.Errorf("expected no HTTPS prompt in headless mode, got:\n%s", out)
	}
}

func TestMaybeOfferServeInstall_HeadlessEnabledModeWarnsAndContinues(t *testing.T) {
	t.Setenv("GTL_HOME", filepath.Join(t.TempDir(), "gtl-home"))
	t.Setenv("GTL_HEADLESS", "1")

	uc := loadTestUserConfig(t)
	uc.SetRouterMode(config.RouterModeEnabled)
	if err := uc.Save(); err != nil {
		t.Fatal(err)
	}

	oldHealth := routerHealthChecker
	routerHealthChecker = func() []string { return []string{"router service"} }
	t.Cleanup(func() { routerHealthChecker = oldHealth })

	out := captureStderr(t, func() {
		if err := maybeOfferServeInstall(uc); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(out, "skipping router setup in headless mode") {
		t.Errorf("expected headless warning, got:\n%s", out)
	}
}

func TestMaybeOfferServeInstall_DisabledModeSkipsPrompt(t *testing.T) {
	t.Setenv("GTL_HOME", filepath.Join(t.TempDir(), "gtl-home"))
	t.Setenv("GTL_HEADLESS", "")

	uc := loadTestUserConfig(t)
	uc.SetRouterMode(config.RouterModeDisabled)
	if err := uc.Save(); err != nil {
		t.Fatal(err)
	}

	oldSelect := installSelect
	installSelect = func(message string, options []string, defaultIdx int, reader io.Reader) int {
		t.Fatalf("unexpected prompt: %s", message)
		return 0
	}
	t.Cleanup(func() { installSelect = oldSelect })

	if err := maybeOfferServeInstall(uc); err != nil {
		t.Fatal(err)
	}
}

func TestMaybeOfferServeInstall_DeclineDisablesFutureOffers(t *testing.T) {
	t.Setenv("GTL_HOME", filepath.Join(t.TempDir(), "gtl-home"))
	t.Setenv("GTL_HEADLESS", "")

	uc := loadTestUserConfig(t)

	oldSelect := installSelect
	oldHealth := routerHealthChecker
	installSelect = func(message string, options []string, defaultIdx int, reader io.Reader) int {
		return 2
	}
	routerHealthChecker = func() []string { return []string{"CA trust"} }
	t.Cleanup(func() {
		installSelect = oldSelect
		routerHealthChecker = oldHealth
	})

	if err := maybeOfferServeInstall(uc); err != nil {
		t.Fatal(err)
	}

	reloaded := config.LoadUserConfig(uc.Path)
	if got := reloaded.RouterMode(); got != config.RouterModeDisabled {
		t.Fatalf("expected router mode disabled, got %q", got)
	}
}

func TestMaybeOfferServeInstall_DeclineKeepsPromptMode(t *testing.T) {
	t.Setenv("GTL_HOME", filepath.Join(t.TempDir(), "gtl-home"))
	t.Setenv("GTL_HEADLESS", "")

	uc := loadTestUserConfig(t)

	oldSelect := installSelect
	oldHealth := routerHealthChecker
	installSelect = func(message string, options []string, defaultIdx int, reader io.Reader) int {
		return 1
	}
	routerHealthChecker = func() []string { return []string{"CA trust"} }
	t.Cleanup(func() {
		installSelect = oldSelect
		routerHealthChecker = oldHealth
	})

	if err := maybeOfferServeInstall(uc); err != nil {
		t.Fatal(err)
	}

	reloaded := config.LoadUserConfig(uc.Path)
	if got := reloaded.RouterMode(); got != config.RouterModePrompt {
		t.Fatalf("expected router mode prompt after simple decline, got %q", got)
	}
}

func TestMaybeOfferServeInstall_HealthyAndStaleTriggersRefresh(t *testing.T) {
	t.Setenv("GTL_HOME", filepath.Join(t.TempDir(), "gtl-home"))
	t.Setenv("GTL_HEADLESS", "")

	uc := loadTestUserConfig(t)
	uc.SetRouterMode(config.RouterModeEnabled)
	if err := uc.Save(); err != nil {
		t.Fatal(err)
	}

	oldHealth := routerHealthChecker
	oldStale := routerStaleChecker
	oldRefresh := routerRefresher
	routerHealthChecker = func() []string { return nil }
	routerStaleChecker = func() string { return "running 0.39.0 but CLI is 0.39.1" }
	refreshed := false
	routerRefresher = func() error { refreshed = true; return nil }
	t.Cleanup(func() {
		routerHealthChecker = oldHealth
		routerStaleChecker = oldStale
		routerRefresher = oldRefresh
	})

	out := captureStdout(t, func() {
		if err := maybeOfferServeInstall(uc); err != nil {
			t.Fatal(err)
		}
	})
	if !refreshed {
		t.Fatal("expected router refresh to run, but it did not")
	}
	if !strings.Contains(out, "stale") {
		t.Errorf("expected stale-router message in output, got:\n%s", out)
	}
	if strings.Contains(out, "already running") {
		t.Errorf("did not expect 'already running' when stale, got:\n%s", out)
	}
}

func TestMaybeOfferServeInstall_HealthyAndFreshSkipsRefresh(t *testing.T) {
	t.Setenv("GTL_HOME", filepath.Join(t.TempDir(), "gtl-home"))
	t.Setenv("GTL_HEADLESS", "")

	uc := loadTestUserConfig(t)
	uc.SetRouterMode(config.RouterModeEnabled)
	if err := uc.Save(); err != nil {
		t.Fatal(err)
	}

	oldHealth := routerHealthChecker
	oldStale := routerStaleChecker
	oldRefresh := routerRefresher
	routerHealthChecker = func() []string { return nil }
	routerStaleChecker = func() string { return "" }
	routerRefresher = func() error { t.Fatal("unexpected refresh call"); return nil }
	t.Cleanup(func() {
		routerHealthChecker = oldHealth
		routerStaleChecker = oldStale
		routerRefresher = oldRefresh
	})

	out := captureStdout(t, func() {
		if err := maybeOfferServeInstall(uc); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(out, "already running") {
		t.Errorf("expected 'already running' message, got:\n%s", out)
	}
}

func TestMaybeOfferServeInstall_DisabledSkipsStaleCheck(t *testing.T) {
	t.Setenv("GTL_HOME", filepath.Join(t.TempDir(), "gtl-home"))
	t.Setenv("GTL_HEADLESS", "")

	uc := loadTestUserConfig(t)
	uc.SetRouterMode(config.RouterModeDisabled)
	if err := uc.Save(); err != nil {
		t.Fatal(err)
	}

	oldHealth := routerHealthChecker
	oldStale := routerStaleChecker
	oldRefresh := routerRefresher
	routerHealthChecker = func() []string { return nil }
	routerStaleChecker = func() string { t.Fatal("stale check should be skipped when disabled"); return "" }
	routerRefresher = func() error { t.Fatal("refresh should not run when disabled"); return nil }
	t.Cleanup(func() {
		routerHealthChecker = oldHealth
		routerStaleChecker = oldStale
		routerRefresher = oldRefresh
	})

	if err := maybeOfferServeInstall(uc); err != nil {
		t.Fatal(err)
	}
}

func TestRouterInstallIssuesWith(t *testing.T) {
	tests := []struct {
		name            string
		caInstalled     bool
		serviceRunning  bool
		daemonRequired  bool
		daemonInstalled bool
		want            []string
	}{
		{
			name:            "healthy, no daemon required (e.g. linux or pf not configured)",
			caInstalled:     true,
			serviceRunning:  true,
			daemonRequired:  false,
			daemonInstalled: false,
			want:            nil,
		},
		{
			name:            "healthy with daemon required and installed",
			caInstalled:     true,
			serviceRunning:  true,
			daemonRequired:  true,
			daemonInstalled: true,
			want:            nil,
		},
		{
			name:            "missing ca trust",
			caInstalled:     false,
			serviceRunning:  true,
			daemonRequired:  false,
			daemonInstalled: false,
			want:            []string{"CA trust"},
		},
		{
			name:            "missing router service",
			caInstalled:     true,
			serviceRunning:  false,
			daemonRequired:  false,
			daemonInstalled: false,
			want:            []string{"router service"},
		},
		{
			name:            "missing pf reload daemon (darwin with pf configured)",
			caInstalled:     true,
			serviceRunning:  true,
			daemonRequired:  true,
			daemonInstalled: false,
			want:            []string{"pf reload daemon"},
		},
		{
			name:            "daemon not required, so 'missing' is not flagged (linux)",
			caInstalled:     true,
			serviceRunning:  true,
			daemonRequired:  false,
			daemonInstalled: false,
			want:            nil,
		},
		{
			name:            "everything missing",
			caInstalled:     false,
			serviceRunning:  false,
			daemonRequired:  true,
			daemonInstalled: false,
			want:            []string{"CA trust", "router service", "pf reload daemon"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			issues := routerInstallIssuesWith(tt.caInstalled, tt.serviceRunning, tt.daemonRequired, tt.daemonInstalled)
			if strings.Join(issues, "|") != strings.Join(tt.want, "|") {
				t.Fatalf("routerInstallIssuesWith(%t, %t, %t, %t) = %v, want %v",
					tt.caInstalled, tt.serviceRunning, tt.daemonRequired, tt.daemonInstalled, issues, tt.want)
			}
		})
	}
}

func TestEnsureRouterCAPreservesCertificateWhenRemovalFails(t *testing.T) {
	t.Setenv("GTL_HOME", t.TempDir())
	certPath, err := proxy.EnsureCA("old.test")
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(certPath)
	if err != nil {
		t.Fatal(err)
	}
	removalErr := errors.New("removal failed")
	called := false
	path, err := ensureRouterCA("new.test", func() error {
		called = true
		return removalErr
	})
	if !called || !errors.Is(err, removalErr) || path != "" {
		t.Fatalf("called = %v, path = %q, error = %v", called, path, err)
	}
	after, err := os.ReadFile(certPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) || proxy.CANeedsRegen("old.test") {
		t.Fatal("failed removal changed the original CA certificate or key")
	}
	path, err = ensureRouterCA("new.test", func() error { return nil })
	if err != nil || path != certPath || proxy.CANeedsRegen("new.test") {
		t.Fatalf("retry did not regenerate CA: path = %q, error = %v", path, err)
	}
}
