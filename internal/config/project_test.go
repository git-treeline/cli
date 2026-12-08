package config

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestHooks(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(`
project: test
hooks:
  pre_setup:
    - echo pre
  post_setup:
    - echo post
  pre_release:
    - echo before-release
`), 0o644)
	pc := LoadProjectConfig(dir)
	hooks := pc.Hooks()
	if hooks == nil {
		t.Fatal("expected hooks, got nil")
	}
	if len(hooks["pre_setup"]) != 1 || hooks["pre_setup"][0] != "echo pre" {
		t.Errorf("pre_setup: got %v", hooks["pre_setup"])
	}
	if len(hooks["post_setup"]) != 1 || hooks["post_setup"][0] != "echo post" {
		t.Errorf("post_setup: got %v", hooks["post_setup"])
	}
	if len(hooks["pre_release"]) != 1 {
		t.Errorf("pre_release: got %v", hooks["pre_release"])
	}
	if _, ok := hooks["post_release"]; ok {
		t.Error("post_release should not exist when not configured")
	}
}

func TestHooksEmpty(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte("project: test\n"), 0o644)
	pc := LoadProjectConfig(dir)
	hooks := pc.Hooks()
	if len(hooks) > 0 {
		t.Errorf("expected no hooks, got %v", hooks)
	}
}

func TestProjectConfig_Defaults(t *testing.T) {
	dir := t.TempDir()
	pc := LoadProjectConfig(dir)

	if pc.PortsNeeded() != 1 {
		t.Errorf("expected 1, got %d", pc.PortsNeeded())
	}
	if pc.DatabaseAdapter() != "postgresql" {
		t.Errorf("expected postgresql, got %s", pc.DatabaseAdapter())
	}
	if pc.EnvFileTarget() != ".env.local" {
		t.Errorf("expected .env.local, got %s", pc.EnvFileTarget())
	}
	want := SanitizeIdentifier(filepath.Base(dir))
	if pc.Project() != want {
		t.Errorf("expected %s, got %s", want, pc.Project())
	}
}

func TestProjectConfig_ParsesYAML(t *testing.T) {
	dir := t.TempDir()
	yml := `
project: salt
port_count: 2
database:
  adapter: postgresql
  template: salt_development
  pattern: "{template}_{worktree}"
copy_files:
  - config/master.key
env:
  PORT: "{port}"
  DATABASE_NAME: "{database}"
  ESBUILD_PORT: "{port_2}"
commands:
  setup:
    - bundle install --quiet
    - yarn install --silent
  start: bin/dev
editor:
  vscode_title: '{project} (:{port})'
`
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(yml), 0o644)
	pc := LoadProjectConfig(dir)

	if pc.Project() != "salt" {
		t.Errorf("expected salt, got %s", pc.Project())
	}
	if pc.PortsNeeded() != 2 {
		t.Errorf("expected 2, got %d", pc.PortsNeeded())
	}
	if pc.DatabaseTemplate() != "salt_development" {
		t.Errorf("expected salt_development, got %s", pc.DatabaseTemplate())
	}
	if len(pc.CopyFiles()) != 1 || pc.CopyFiles()[0] != "config/master.key" {
		t.Errorf("unexpected copy_files: %v", pc.CopyFiles())
	}
	env := pc.EnvTemplate()
	if env["ESBUILD_PORT"] != "{port_2}" {
		t.Errorf("expected {port_2}, got %s", env["ESBUILD_PORT"])
	}
	cmds := pc.SetupCommands()
	if len(cmds) != 2 {
		t.Errorf("expected 2 setup commands, got %d", len(cmds))
	}
	if pc.StartCommand() != "bin/dev" {
		t.Errorf("expected bin/dev, got %s", pc.StartCommand())
	}
	editor := pc.Editor()
	if editor["title"] != "{project} (:{port})" {
		t.Errorf("unexpected editor title: %s", editor["title"])
	}
}

func TestProjectConfig_MergeTarget(t *testing.T) {
	dir := t.TempDir()
	yml := `project: myapp
merge_target: develop
`
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(yml), 0o644)
	pc := LoadProjectConfig(dir)

	if pc.MergeTarget() != "develop" {
		t.Errorf("expected develop, got %s", pc.MergeTarget())
	}
}

func TestProjectConfig_MigrateDefaultBranch(t *testing.T) {
	dir := t.TempDir()
	yml := "project: myapp\ndefault_branch: staging\n"
	path := filepath.Join(dir, ".treeline.yml")
	_ = os.WriteFile(path, []byte(yml), 0o644)

	pc := LoadProjectConfig(dir)

	if pc.MergeTarget() != "staging" {
		t.Errorf("expected staging after migration, got %s", pc.MergeTarget())
	}

	data, _ := os.ReadFile(path)
	content := string(data)
	if strings.Contains(content, "default_branch") {
		t.Error("expected default_branch to be replaced in file")
	}
	if !strings.Contains(content, "merge_target: staging") {
		t.Errorf("expected merge_target: staging in file, got:\n%s", content)
	}
}

func TestLoadProjectConfigReadOnly_MigratesInMemoryWithoutWriting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ProjectConfigFile)
	original := []byte("project: myapp\ndefault_branch: staging\nsetup_commands:\n  - bin/setup\nstart_command: bin/dev\nenv_file:\n  target: .env.local\n  source: .env.example\neditor:\n  vscode_title: My App\nports_needed: 3\ndatabase:\n  pattern: \"{template}_{worktree}\"\n")
	if err := os.WriteFile(path, original, 0o644); err != nil {
		t.Fatal(err)
	}

	pc := LoadProjectConfigReadOnly(dir)
	if pc.MergeTarget() != "staging" || pc.StartCommand() != "bin/dev" || pc.EnvFileTarget() != ".env.local" || pc.EditorTitle() != "My App" || pc.PortsNeeded() != 3 {
		t.Fatalf("legacy values were not migrated in memory: %#v", pc.Data)
	}
	if got := pc.DatabasePatterns()[0]; got != "{template}_{worktree}" {
		t.Errorf("database pattern = %q", got)
	}

	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(original) {
		t.Errorf("read-only load changed config:\n%s", after)
	}
}

func TestProjectConfig_MigrateDefaultBranch_NoClobber(t *testing.T) {
	dir := t.TempDir()
	yml := "project: myapp\ndefault_branch: staging\nmerge_target: production\n"
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(yml), 0o644)

	pc := LoadProjectConfig(dir)
	if pc.MergeTarget() != "production" {
		t.Errorf("expected existing merge_target to be preserved, got %s", pc.MergeTarget())
	}
}

func TestProjectConfig_MigrateCommands(t *testing.T) {
	dir := t.TempDir()
	yml := `project: myapp
setup_commands:
  - bundle install
  - yarn install
start_command: bin/dev
`
	path := filepath.Join(dir, ".treeline.yml")
	_ = os.WriteFile(path, []byte(yml), 0o644)

	pc := LoadProjectConfig(dir)

	cmds := pc.SetupCommands()
	if len(cmds) != 2 || cmds[0] != "bundle install" {
		t.Errorf("expected migrated setup commands, got %v", cmds)
	}
	if pc.StartCommand() != "bin/dev" {
		t.Errorf("expected bin/dev, got %s", pc.StartCommand())
	}

	data, _ := os.ReadFile(path)
	content := string(data)
	if strings.Contains(content, "setup_commands") {
		t.Error("expected setup_commands to be removed from file")
	}
	if strings.Contains(content, "start_command") {
		t.Error("expected start_command to be removed from file")
	}
	if !strings.Contains(content, "commands:") {
		t.Error("expected commands: block in file")
	}
}

func TestRewriteSetupCommands(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		migrate bool
	}{
		{
			name:    "two-space items migrate",
			in:      "project: myapp\nsetup_commands:\n  - bundle install\n  - yarn install\nports_needed: 2\n",
			migrate: true,
		},
		{
			name: "zero-space items leave content unchanged",
			in:   "project: myapp\nsetup_commands:\n- bundle install\n- yarn install\nports_needed: 2\n",
		},
		{
			name: "four-space items leave content unchanged",
			in:   "project: myapp\nsetup_commands:\n    - bundle install\n    - yarn install\nports_needed: 2\n",
		},
		{
			name: "inline list leaves content unchanged",
			in:   "project: myapp\nsetup_commands: [bundle install, yarn install]\nports_needed: 2\n",
		},
		{
			name: "mixed indentation leaves content unchanged",
			in:   "project: myapp\nsetup_commands:\n  - bundle install\n    - yarn install\nports_needed: 2\n",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := rewriteSetupCommands(c.in)
			if !c.migrate {
				if got != c.in {
					t.Fatalf("expected content unchanged, got:\n%s", got)
				}
				return
			}
			if strings.Contains(got, "setup_commands") {
				t.Errorf("setup_commands header not removed:\n%s", got)
			}
			if !strings.Contains(got, "commands:\n  setup:\n    - bundle install\n    - yarn install") {
				t.Errorf("items not moved under commands.setup:\n%s", got)
			}
			if !strings.Contains(got, "ports_needed: 2") {
				t.Errorf("following key lost:\n%s", got)
			}
		})
	}
}

func TestProjectConfig_MigrateCommands_UnparseableBlockKeepsFileValid(t *testing.T) {
	dir := t.TempDir()
	yml := "project: myapp\nsetup_commands:\n    - bundle install\n    - yarn install\n"
	path := filepath.Join(dir, ".treeline.yml")
	_ = os.WriteFile(path, []byte(yml), 0o644)

	pc := LoadProjectConfig(dir)
	if cmds := pc.SetupCommands(); len(cmds) != 2 || cmds[0] != "bundle install" {
		t.Errorf("in-memory migration should still apply, got %v", cmds)
	}
	data, _ := os.ReadFile(path)
	if string(data) != yml {
		t.Errorf("file with unparseable block must be left untouched, got:\n%s", data)
	}
	if LoadProjectConfig(dir).LoadError() != nil {
		t.Errorf("file must remain valid YAML: %v", LoadProjectConfig(dir).LoadError())
	}
}

func TestProjectConfig_MergeTarget_Empty(t *testing.T) {
	dir := t.TempDir()
	pc := LoadProjectConfig(dir)

	if pc.MergeTarget() != "" {
		t.Errorf("expected empty string, got %s", pc.MergeTarget())
	}
}

func TestProjectConfig_WorktreeBase(t *testing.T) {
	dir := t.TempDir()
	yml := `project: myapp
worktree_base: develop
`
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(yml), 0o644)
	pc := LoadProjectConfig(dir)

	if pc.WorktreeBase() != "develop" {
		t.Errorf("expected develop, got %s", pc.WorktreeBase())
	}
}

func TestProjectConfig_WorktreeBase_Empty(t *testing.T) {
	dir := t.TempDir()
	pc := LoadProjectConfig(dir)

	if pc.WorktreeBase() != "" {
		t.Errorf("expected empty string, got %s", pc.WorktreeBase())
	}
}

// --- env_file format tests ---

func TestEnvFile_StringShorthand(t *testing.T) {
	dir := t.TempDir()
	yml := "project: myapp\nenv_file: .env\n"
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(yml), 0o644)

	pc := LoadProjectConfig(dir)
	if pc.EnvFileTarget() != ".env" {
		t.Errorf("expected .env, got %s", pc.EnvFileTarget())
	}
	if pc.EnvFileSource() != ".env" {
		t.Errorf("expected .env for source, got %s", pc.EnvFileSource())
	}
}

func TestEnvFile_NewMapFormat(t *testing.T) {
	dir := t.TempDir()
	yml := "project: myapp\nenv_file:\n  path: .env\n  seed_from: .env.example\n"
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(yml), 0o644)

	pc := LoadProjectConfig(dir)
	if pc.EnvFileTarget() != ".env" {
		t.Errorf("expected .env, got %s", pc.EnvFileTarget())
	}
	if pc.EnvFileSource() != ".env.example" {
		t.Errorf("expected .env.example, got %s", pc.EnvFileSource())
	}
}

func TestEnvFile_OldMapFormat_SameTargetSource(t *testing.T) {
	dir := t.TempDir()
	yml := "project: myapp\nenv_file:\n  target: .env.local\n  source: .env.local\n"
	path := filepath.Join(dir, ".treeline.yml")
	_ = os.WriteFile(path, []byte(yml), 0o644)

	pc := LoadProjectConfig(dir)

	if pc.EnvFileTarget() != ".env.local" {
		t.Errorf("expected .env.local, got %s", pc.EnvFileTarget())
	}

	// Should have been migrated to string form
	data, _ := os.ReadFile(path)
	content := string(data)
	if !strings.Contains(content, "env_file: .env.local") {
		t.Errorf("expected migration to string form, got:\n%s", content)
	}
	if strings.Contains(content, "target:") {
		t.Error("expected target: key to be removed after migration")
	}
}

func TestEnvFile_OldMapFormat_DifferentTargetSource(t *testing.T) {
	dir := t.TempDir()
	yml := "project: myapp\nenv_file:\n  target: .env\n  source: .env.example\n"
	path := filepath.Join(dir, ".treeline.yml")
	_ = os.WriteFile(path, []byte(yml), 0o644)

	pc := LoadProjectConfig(dir)

	if pc.EnvFileTarget() != ".env" {
		t.Errorf("expected .env, got %s", pc.EnvFileTarget())
	}
	if pc.EnvFileSource() != ".env.example" {
		t.Errorf("expected .env.example, got %s", pc.EnvFileSource())
	}

	data, _ := os.ReadFile(path)
	content := string(data)
	if !strings.Contains(content, "path: .env") {
		t.Errorf("expected path: .env after migration, got:\n%s", content)
	}
	if !strings.Contains(content, "seed_from: .env.example") {
		t.Errorf("expected seed_from: .env.example after migration, got:\n%s", content)
	}
	if strings.Contains(content, "target:") || strings.Contains(content, "source:") {
		t.Error("expected old keys removed after migration")
	}
}

func TestEnvFile_Migration_Idempotent(t *testing.T) {
	dir := t.TempDir()
	yml := "project: myapp\nenv_file: .env.local\n"
	path := filepath.Join(dir, ".treeline.yml")
	_ = os.WriteFile(path, []byte(yml), 0o644)

	_ = LoadProjectConfig(dir)
	_ = LoadProjectConfig(dir) // second load

	data, _ := os.ReadFile(path)
	if string(data) != yml {
		t.Errorf("file should be unchanged, got:\n%s", string(data))
	}
}

func TestEnvFile_Migration_AlreadyNewMap(t *testing.T) {
	dir := t.TempDir()
	yml := "project: myapp\nenv_file:\n  path: .env\n  seed_from: .env.example\n"
	path := filepath.Join(dir, ".treeline.yml")
	_ = os.WriteFile(path, []byte(yml), 0o644)

	_ = LoadProjectConfig(dir)

	data, _ := os.ReadFile(path)
	if string(data) != yml {
		t.Errorf("file should be unchanged for already-new format, got:\n%s", string(data))
	}
}

func TestProjectConfig_MigrateEditor(t *testing.T) {
	dir := t.TempDir()
	yml := "project: myapp\neditor:\n  vscode_title: '{project} (:{port})'\n"
	path := filepath.Join(dir, ".treeline.yml")
	_ = os.WriteFile(path, []byte(yml), 0o644)

	pc := LoadProjectConfig(dir)

	if pc.EditorTitle() != "{project} (:{port})" {
		t.Errorf("expected migrated title, got %s", pc.EditorTitle())
	}

	data, _ := os.ReadFile(path)
	content := string(data)
	if strings.Contains(content, "vscode_title") {
		t.Error("expected vscode_title to be rewritten as title")
	}
	if !strings.Contains(content, "title:") {
		t.Errorf("expected title: key in file, got:\n%s", content)
	}
}

func TestProjectConfig_MigrateEditor_NoClobber(t *testing.T) {
	dir := t.TempDir()
	yml := "project: myapp\neditor:\n  vscode_title: 'old'\n  title: 'new'\n"
	path := filepath.Join(dir, ".treeline.yml")
	_ = os.WriteFile(path, []byte(yml), 0o644)

	pc := LoadProjectConfig(dir)

	if pc.EditorTitle() != "new" {
		t.Errorf("expected existing title preserved, got %s", pc.EditorTitle())
	}

	data, _ := os.ReadFile(path)
	content := string(data)
	if !strings.Contains(content, "vscode_title") {
		t.Error("vscode_title should NOT be removed when title already exists")
	}
}

func TestProjectConfig_MigrateEditor_Idempotent(t *testing.T) {
	dir := t.TempDir()
	yml := "project: myapp\neditor:\n  title: '{project} :{port}'\n"
	path := filepath.Join(dir, ".treeline.yml")
	_ = os.WriteFile(path, []byte(yml), 0o644)

	_ = LoadProjectConfig(dir)
	_ = LoadProjectConfig(dir)

	data, _ := os.ReadFile(path)
	if string(data) != yml {
		t.Errorf("file should be unchanged, got:\n%s", string(data))
	}
}

func TestProjectConfig_MigratePortCount(t *testing.T) {
	dir := t.TempDir()
	yml := "project: myapp\nports_needed: 3\n"
	path := filepath.Join(dir, ".treeline.yml")
	_ = os.WriteFile(path, []byte(yml), 0o644)

	pc := LoadProjectConfig(dir)

	if pc.PortsNeeded() != 3 {
		t.Errorf("expected 3 after migration, got %d", pc.PortsNeeded())
	}

	data, _ := os.ReadFile(path)
	content := string(data)
	if strings.Contains(content, "ports_needed") {
		t.Error("expected ports_needed to be replaced in file")
	}
	if !strings.Contains(content, "port_count: 3") {
		t.Errorf("expected port_count: 3 in file, got:\n%s", content)
	}
}

func TestProjectConfig_MigratePortCount_NoOverwrite(t *testing.T) {
	dir := t.TempDir()
	yml := "project: myapp\nport_count: 2\nports_needed: 5\n"
	path := filepath.Join(dir, ".treeline.yml")
	_ = os.WriteFile(path, []byte(yml), 0o644)

	pc := LoadProjectConfig(dir)

	if pc.PortsNeeded() != 2 {
		t.Errorf("expected port_count to take precedence, got %d", pc.PortsNeeded())
	}
}

func TestProjectConfig_EditorAccessors(t *testing.T) {
	dir := t.TempDir()
	yml := "project: myapp\neditor:\n  title: '{project} :{port}'\n  color: auto\n  theme: Monokai\n"
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(yml), 0o644)

	pc := LoadProjectConfig(dir)

	if pc.EditorTitle() != "{project} :{port}" {
		t.Errorf("unexpected title: %s", pc.EditorTitle())
	}
	if pc.EditorColor() != "auto" {
		t.Errorf("unexpected color: %s", pc.EditorColor())
	}
	if pc.EditorTheme() != "Monokai" {
		t.Errorf("unexpected theme: %s", pc.EditorTheme())
	}
}

func TestProjectConfig_EditorAccessors_Empty(t *testing.T) {
	dir := t.TempDir()
	pc := LoadProjectConfig(dir)

	if pc.EditorTitle() != "" {
		t.Errorf("expected empty title, got %s", pc.EditorTitle())
	}
	if pc.EditorColor() != "" {
		t.Errorf("expected empty color, got %s", pc.EditorColor())
	}
	if pc.EditorTheme() != "" {
		t.Errorf("expected empty theme, got %s", pc.EditorTheme())
	}
}

func TestProjectConfig_DatabasePatterns_Default(t *testing.T) {
	dir := t.TempDir()
	pc := LoadProjectConfig(dir)
	if got := pc.DatabasePatterns(); len(got) != 1 || got[0] != "{template}_{worktree}" {
		t.Errorf("expected default pattern, got %v", got)
	}
}

func TestProjectConfig_DatabasePatterns_Custom(t *testing.T) {
	dir := t.TempDir()
	yml := "project: myapp\ndatabase:\n  adapter: postgresql\n  pattern: \"{template}--{worktree}\"\n"
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(yml), 0o644)

	pc := LoadProjectConfig(dir)
	if got := pc.DatabasePatterns(); len(got) != 1 || got[0] != "{template}--{worktree}" {
		t.Errorf("expected custom pattern as a one-entry list, got %v", got)
	}
}

func TestProjectConfig_HasEnvFileConfig_Present(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte("project: myapp\nenv_file: .env\n"), 0o644)

	pc := LoadProjectConfig(dir)
	if !pc.HasEnvFileConfig() {
		t.Error("expected HasEnvFileConfig true when env_file key present")
	}
}

func TestProjectConfig_HasEnvFileConfig_DefaultPresent(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte("project: myapp\n"), 0o644)

	pc := LoadProjectConfig(dir)
	if !pc.HasEnvFileConfig() {
		t.Error("expected HasEnvFileConfig true (default env_file is merged)")
	}
}

func TestProjectConfig_Exists_True(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte("project: myapp\n"), 0o644)

	pc := LoadProjectConfig(dir)
	if !pc.Exists() {
		t.Error("expected Exists true when .treeline.yml present")
	}
}

func TestProjectConfig_Exists_False(t *testing.T) {
	dir := t.TempDir()
	pc := LoadProjectConfig(dir)
	if pc.Exists() {
		t.Error("expected Exists false when .treeline.yml absent")
	}
}

func TestRewriteEnvFileBlock_Simple(t *testing.T) {
	input := "project: myapp\nenv_file:\n  target: .env.local\n  source: .env.local\nenv:\n  PORT: \"{port}\"\n"
	got := rewriteEnvFileToSimple(input, ".env.local")

	if !strings.Contains(got, "env_file: .env.local") {
		t.Errorf("expected simple form, got:\n%s", got)
	}
	if strings.Contains(got, "target:") || strings.Contains(got, "source:") {
		t.Errorf("expected old keys removed, got:\n%s", got)
	}
	if !strings.Contains(got, "env:") {
		t.Errorf("expected subsequent blocks preserved, got:\n%s", got)
	}
}

func TestRewriteEnvFileBlock_Extended(t *testing.T) {
	input := "project: myapp\nenv_file:\n  target: .env\n  source: .env.example\nenv:\n  PORT: \"{port}\"\n"
	got := rewriteEnvFileToExtended(input, ".env", ".env.example")

	if !strings.Contains(got, "path: .env") {
		t.Errorf("expected path key, got:\n%s", got)
	}
	if !strings.Contains(got, "seed_from: .env.example") {
		t.Errorf("expected seed_from key, got:\n%s", got)
	}
	if strings.Contains(got, "target:") || strings.Contains(got, "source:") {
		t.Errorf("expected old keys removed, got:\n%s", got)
	}
}

func TestProjectAliases(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte("project: myapp\naliases:\n  redis-ui: 8081\n  mailhog: 8025\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pc := LoadProjectConfig(dir)
	aliases := pc.Aliases()
	if aliases["redis-ui"] != 8081 {
		t.Errorf("expected redis-ui=8081, got %d", aliases["redis-ui"])
	}
	if aliases["mailhog"] != 8025 {
		t.Errorf("expected mailhog=8025, got %d", aliases["mailhog"])
	}
}

func TestProjectAliases_Empty(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte("project: myapp\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pc := LoadProjectConfig(dir)
	if aliases := pc.Aliases(); len(aliases) != 0 {
		t.Errorf("expected no aliases, got %v", aliases)
	}
}

func TestStartHooks(t *testing.T) {
	dir := t.TempDir()
	yml := `project: test
hooks:
  pre_setup:
    - echo pre
  oauth:
    pre_start: gtl serve alias salt-oauth 3000
    post_stop: gtl serve alias --remove salt-oauth
  workers:
    pre_start: bundle exec sidekiq
`
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(yml), 0o644)
	pc := LoadProjectConfig(dir)

	hooks := pc.StartHooks()
	if hooks == nil {
		t.Fatal("expected start hooks, got nil")
	}
	if len(hooks) != 2 {
		t.Errorf("expected 2 start hooks, got %d", len(hooks))
	}
	if len(hooks["oauth"].PreStart) != 1 || hooks["oauth"].PreStart[0] != "gtl serve alias salt-oauth 3000" {
		t.Errorf("unexpected oauth pre_start: %v", hooks["oauth"].PreStart)
	}
	if len(hooks["oauth"].PostStop) != 1 || hooks["oauth"].PostStop[0] != "gtl serve alias --remove salt-oauth" {
		t.Errorf("unexpected oauth post_stop: %v", hooks["oauth"].PostStop)
	}
	if len(hooks["workers"].PreStart) != 1 || hooks["workers"].PreStart[0] != "bundle exec sidekiq" {
		t.Errorf("unexpected workers pre_start: %v", hooks["workers"].PreStart)
	}
	if len(hooks["workers"].PostStop) != 0 {
		t.Errorf("expected empty workers post_stop, got %v", hooks["workers"].PostStop)
	}
	if hooks["oauth"].Auto {
		t.Error("expected oauth auto=false")
	}

	// Legacy array hooks should NOT appear in StartHooks
	if _, ok := hooks["pre_setup"]; ok {
		t.Error("legacy pre_setup should not appear in StartHooks")
	}
}

func TestStartHooks_Empty(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte("project: test\n"), 0o644)
	pc := LoadProjectConfig(dir)
	if hooks := pc.StartHooks(); hooks != nil {
		t.Errorf("expected nil, got %v", hooks)
	}
}

func TestStartHooks_OnlyLegacy(t *testing.T) {
	dir := t.TempDir()
	yml := "project: test\nhooks:\n  pre_setup:\n    - echo hi\n"
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(yml), 0o644)
	pc := LoadProjectConfig(dir)
	if hooks := pc.StartHooks(); hooks != nil {
		t.Errorf("expected nil when only legacy hooks, got %v", hooks)
	}
}

func TestStartHooks_PreStartOnly(t *testing.T) {
	dir := t.TempDir()
	yml := "project: test\nhooks:\n  seed:\n    pre_start: bin/rails db:seed\n"
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(yml), 0o644)
	pc := LoadProjectConfig(dir)
	hooks := pc.StartHooks()
	if hooks == nil {
		t.Fatal("expected hooks")
	}
	if len(hooks["seed"].PreStart) != 1 || hooks["seed"].PreStart[0] != "bin/rails db:seed" {
		t.Errorf("unexpected: %v", hooks["seed"].PreStart)
	}
	if len(hooks["seed"].PostStop) != 0 {
		t.Error("expected empty post_stop")
	}
}

func TestStartHooks_PostStopOnly(t *testing.T) {
	dir := t.TempDir()
	yml := "project: test\nhooks:\n  cleanup:\n    post_stop: echo done\n"
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(yml), 0o644)
	pc := LoadProjectConfig(dir)
	hooks := pc.StartHooks()
	if hooks == nil {
		t.Fatal("expected hooks")
	}
	if len(hooks["cleanup"].PreStart) != 0 {
		t.Error("expected empty pre_start")
	}
	if len(hooks["cleanup"].PostStop) != 1 || hooks["cleanup"].PostStop[0] != "echo done" {
		t.Errorf("unexpected: %v", hooks["cleanup"].PostStop)
	}
}

func TestStartHooks_Auto(t *testing.T) {
	dir := t.TempDir()
	yml := "project: test\nhooks:\n  prepare:\n    auto: true\n    pre_start: bin/setup\n"
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(yml), 0o644)
	pc := LoadProjectConfig(dir)
	hooks := pc.StartHooks()
	if hooks == nil {
		t.Fatal("expected hooks")
	}
	if !hooks["prepare"].Auto {
		t.Error("expected auto=true")
	}
}

func TestStartHooks_ArrayCommands(t *testing.T) {
	dir := t.TempDir()
	yml := `project: test
hooks:
  prepare:
    auto: true
    pre_start:
      - bin/setup-env
      - bin/rails db:seed
      - bin/compile-assets
    post_stop:
      - bin/cleanup
      - echo done
`
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(yml), 0o644)
	pc := LoadProjectConfig(dir)
	hooks := pc.StartHooks()
	if hooks == nil {
		t.Fatal("expected hooks")
	}
	if len(hooks["prepare"].PreStart) != 3 {
		t.Errorf("expected 3 pre_start commands, got %d", len(hooks["prepare"].PreStart))
	}
	if hooks["prepare"].PreStart[1] != "bin/rails db:seed" {
		t.Errorf("unexpected second command: %s", hooks["prepare"].PreStart[1])
	}
	if len(hooks["prepare"].PostStop) != 2 {
		t.Errorf("expected 2 post_stop commands, got %d", len(hooks["prepare"].PostStop))
	}
}

func TestStartHooks_MixedStringAndArray(t *testing.T) {
	dir := t.TempDir()
	yml := `project: test
hooks:
  simple:
    pre_start: echo hello
  multi:
    pre_start:
      - echo a
      - echo b
`
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(yml), 0o644)
	pc := LoadProjectConfig(dir)
	hooks := pc.StartHooks()
	if len(hooks["simple"].PreStart) != 1 {
		t.Errorf("expected 1 command for string form, got %d", len(hooks["simple"].PreStart))
	}
	if len(hooks["multi"].PreStart) != 2 {
		t.Errorf("expected 2 commands for array form, got %d", len(hooks["multi"].PreStart))
	}
}

func TestSetProject_ExistingKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".treeline.yml")
	_ = os.WriteFile(path, []byte("project: old-name\nport_count: 2\n"), 0o644)

	pc := LoadProjectConfig(dir)
	if err := pc.SetProject("new-name"); err != nil {
		t.Fatal(err)
	}

	data, _ := os.ReadFile(path)
	content := string(data)
	if !strings.Contains(content, "project: new-name") {
		t.Errorf("expected project: new-name, got:\n%s", content)
	}
	if strings.Contains(content, "old-name") {
		t.Errorf("old name should be gone, got:\n%s", content)
	}
	if !strings.Contains(content, "port_count: 2") {
		t.Errorf("expected other fields preserved, got:\n%s", content)
	}
	if pc.Project() != "new-name" {
		t.Errorf("in-memory name: got %q, want %q", pc.Project(), "new-name")
	}
}

func TestSetProject_NoExistingKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".treeline.yml")
	_ = os.WriteFile(path, []byte("port_count: 2\n"), 0o644)

	pc := LoadProjectConfig(dir)
	if err := pc.SetProject("injected"); err != nil {
		t.Fatal(err)
	}

	data, _ := os.ReadFile(path)
	content := string(data)
	if !strings.Contains(content, "project: injected") {
		t.Errorf("expected project: injected prepended, got:\n%s", content)
	}
	if !strings.Contains(content, "port_count: 2") {
		t.Errorf("expected existing content preserved, got:\n%s", content)
	}
}

func TestSetProject_IgnoresNestedKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".treeline.yml")
	yml := "project: original\ndatabase:\n  project: nested-value\n"
	_ = os.WriteFile(path, []byte(yml), 0o644)

	pc := LoadProjectConfig(dir)
	if err := pc.SetProject("renamed"); err != nil {
		t.Fatal(err)
	}

	data, _ := os.ReadFile(path)
	content := string(data)
	if !strings.Contains(content, "project: renamed") {
		t.Errorf("expected top-level project renamed, got:\n%s", content)
	}
	if !strings.Contains(content, "  project: nested-value") {
		t.Errorf("expected nested project preserved, got:\n%s", content)
	}
}

func TestSetProject_Idempotent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".treeline.yml")
	_ = os.WriteFile(path, []byte("project: myapp\n"), 0o644)

	pc := LoadProjectConfig(dir)
	_ = pc.SetProject("myapp")
	_ = pc.SetProject("myapp")

	data, _ := os.ReadFile(path)
	if count := strings.Count(string(data), "project:"); count != 1 {
		t.Errorf("expected exactly 1 project: line, got %d in:\n%s", count, string(data))
	}
}

func TestRewriteEnvFileBlock_PreservesRestOfFile(t *testing.T) {
	input := "project: myapp\n\nenv_file:\n  target: .env.local\n  source: .env.local\n\ndatabase:\n  adapter: postgresql\n"
	got := rewriteEnvFileToSimple(input, ".env.local")

	if !strings.Contains(got, "database:") {
		t.Errorf("expected database block preserved, got:\n%s", got)
	}
	if !strings.Contains(got, "project: myapp") {
		t.Errorf("expected project preserved, got:\n%s", got)
	}
}

func TestIsValidIdentifier(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"fitter", true},
		{"fitter_app", true},
		{"_underscore_lead", true},
		{"app1", true},
		{"My_App_2", true},
		{"", false},
		{"my-app", false},
		{"1leading_digit", false},
		{"with space", false},
		{"semi;colon", false},
		{"dot.value", false},
	}
	for _, c := range cases {
		if got := IsValidIdentifier(c.in); got != c.want {
			t.Errorf("IsValidIdentifier(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestSanitizeIdentifier(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"fitter", "fitter"},
		{"fitter-app", "fitter_app"},
		{"my--app", "my_app"},
		{"--leading-and-trailing--", "leading_and_trailing"},
		{"with space", "with_space"},
		{"1leading", "db_1leading"},
		{"123", "db_123"},
		{"", "app"},
		{"---", "app"},
	}
	for _, c := range cases {
		if got := SanitizeIdentifier(c.in); got != c.want {
			t.Errorf("SanitizeIdentifier(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestProjectConfig_Validate(t *testing.T) {
	cases := []struct {
		name    string
		yml     string
		wantErr string // substring; "" means no error
	}{
		{
			name:    "valid",
			yml:     "project: fitter\ndatabase:\n  adapter: postgresql\n  template: fitter_development\n",
			wantErr: "",
		},
		{
			name:    "dashed_project",
			yml:     "project: fitter-app\ndatabase:\n  adapter: postgresql\n  template: fitter_development\n",
			wantErr: "project name",
		},
		{
			name:    "dashed_template",
			yml:     "project: fitter\ndatabase:\n  adapter: postgresql\n  template: fitter-development\n",
			wantErr: "database.template",
		},
		{
			name:    "no_project_set_dir_basename_used",
			yml:     "database:\n  adapter: postgresql\n  template: fitter_development\n",
			wantErr: "",
		},
		{
			name:    "sqlite_template_can_have_dashes",
			yml:     "project: fitter\ndatabase:\n  adapter: sqlite\n  template: ./db/dev-fitter.sqlite3\n",
			wantErr: "",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			_ = os.WriteFile(filepath.Join(dir, ProjectConfigFile), []byte(c.yml), 0o644)
			pc := LoadProjectConfig(dir)
			err := pc.Validate()
			if c.wantErr == "" {
				if err != nil {
					t.Errorf("expected no error, got: %v", err)
				}
				return
			}
			if err == nil {
				t.Errorf("expected error containing %q, got nil", c.wantErr)
				return
			}
			if !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("expected error containing %q, got: %v", c.wantErr, err)
			}
		})
	}
}

func TestDatabaseConnArgs(t *testing.T) {
	tests := []struct {
		name     string
		yaml     string
		wantArgs []string
	}{
		{
			name:     "no connection config",
			yaml:     "project: test\n",
			wantArgs: nil,
		},
		{
			name:     "host only forces TCP",
			yaml:     "project: test\ndatabase:\n  host: localhost\n",
			wantArgs: []string{"-h", "localhost"},
		},
		{
			name:     "host and port as integer",
			yaml:     "project: test\ndatabase:\n  host: localhost\n  port: 5432\n",
			wantArgs: []string{"-h", "localhost", "-p", "5432"},
		},
		{
			name:     "host and port as string",
			yaml:     "project: test\ndatabase:\n  host: localhost\n  port: \"5433\"\n",
			wantArgs: []string{"-h", "localhost", "-p", "5433"},
		},
		{
			name:     "host, port, and user",
			yaml:     "project: test\ndatabase:\n  host: localhost\n  port: 5432\n  user: myuser\n",
			wantArgs: []string{"-h", "localhost", "-p", "5432", "-U", "myuser"},
		},
		{
			name:     "user without host",
			yaml:     "project: test\ndatabase:\n  user: myuser\n",
			wantArgs: []string{"-U", "myuser"},
		},
		{
			name:     "empty host ignored",
			yaml:     "project: test\ndatabase:\n  host: \"\"\n",
			wantArgs: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(tt.yaml), 0o644)
			pc := LoadProjectConfig(dir)
			got := pc.DatabaseConnArgs()
			if !reflect.DeepEqual(got, tt.wantArgs) {
				t.Errorf("DatabaseConnArgs() = %v, want %v", got, tt.wantArgs)
			}
		})
	}
}

func TestDatabaseSources(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(`
project: club
database:
  template: club_development
  sources:
    production:
      via: fly
      app: cv-prod
      var: APP_DATABASE_URL
    staging:
      via: env
      var: STAGING_DATABASE_URL
  extensions:
    require: [pg_trgm, citext]
    strip: [pgaudit]
  sslmode: disable
`), 0o644)
	pc := LoadProjectConfig(dir)

	prod, ok := pc.DatabaseSourceSpec("production")
	if !ok {
		t.Fatal("production source missing")
	}
	if prod.Via != "fly" || prod.App != "cv-prod" || prod.Var != "APP_DATABASE_URL" {
		t.Errorf("production = %+v", prod)
	}
	stg, ok := pc.DatabaseSourceSpec("staging")
	if !ok {
		t.Fatal("staging source missing")
	}
	if stg.Via != "env" || stg.Var != "STAGING_DATABASE_URL" {
		t.Errorf("staging = %+v", stg)
	}
	if _, ok := pc.DatabaseSourceSpec("nope"); ok {
		t.Error("nonexistent env should return false")
	}
	if envs := pc.DatabaseSourceEnvs(); !reflect.DeepEqual(envs, []string{"production", "staging"}) {
		t.Errorf("envs = %v", envs)
	}
	if req := pc.DatabaseExtensionsRequire(); !reflect.DeepEqual(req, []string{"pg_trgm", "citext"}) {
		t.Errorf("require = %v", req)
	}
	if strip := pc.DatabaseExtensionsStrip(); !reflect.DeepEqual(strip, []string{"pgaudit"}) {
		t.Errorf("strip = %v", strip)
	}
	if ssl := pc.DatabaseSSLMode(); ssl != "disable" {
		t.Errorf("sslmode = %q, want disable", ssl)
	}
}

func TestDatabaseSources_Absent(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte("project: club\ndatabase:\n  template: club_development\n"), 0o644)
	pc := LoadProjectConfig(dir)

	if envs := pc.DatabaseSourceEnvs(); envs != nil {
		t.Errorf("expected nil envs, got %v", envs)
	}
	if pc.DatabaseExtensionsRequire() != nil || pc.DatabaseExtensionsStrip() != nil {
		t.Error("expected nil extension lists")
	}
	if pc.DatabaseSSLMode() != "" {
		t.Error("expected empty sslmode when unset")
	}
}

func TestMigrateCommand(t *testing.T) {
	dir := t.TempDir()

	t.Run("returns empty when not set", func(t *testing.T) {
		_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte("project: myapp\n"), 0o644)
		pc := LoadProjectConfig(dir)
		if pc.MigrateCommand() != "" {
			t.Errorf("expected empty, got %q", pc.MigrateCommand())
		}
	})

	t.Run("returns configured command", func(t *testing.T) {
		yml := "project: myapp\ncommands:\n  migrate: bin/rails db:migrate\n"
		_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(yml), 0o644)
		pc := LoadProjectConfig(dir)
		if pc.MigrateCommand() != "bin/rails db:migrate" {
			t.Errorf("expected bin/rails db:migrate, got %q", pc.MigrateCommand())
		}
	})
}

func TestDatabaseSyncOnCreate(t *testing.T) {
	dir := t.TempDir()

	t.Run("false when not set", func(t *testing.T) {
		_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte("project: myapp\n"), 0o644)
		pc := LoadProjectConfig(dir)
		if pc.DatabaseSyncOnCreate() {
			t.Error("expected false when sync_on_create not set")
		}
	})

	t.Run("true when set", func(t *testing.T) {
		yml := "project: myapp\ndatabase:\n  sync_on_create: true\n"
		_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(yml), 0o644)
		pc := LoadProjectConfig(dir)
		if !pc.DatabaseSyncOnCreate() {
			t.Error("expected true when sync_on_create: true")
		}
	})

	t.Run("false when explicitly false", func(t *testing.T) {
		yml := "project: myapp\ndatabase:\n  sync_on_create: false\n"
		_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(yml), 0o644)
		pc := LoadProjectConfig(dir)
		if pc.DatabaseSyncOnCreate() {
			t.Error("expected false when sync_on_create: false")
		}
	})
}

func TestLoadProjectConfig_InvalidYAMLSurfacedViaValidate(t *testing.T) {
	dir := t.TempDir()
	// Unbalanced/broken YAML that yaml.Unmarshal cannot parse.
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte("project: [unterminated\n"), 0o644)

	pc := LoadProjectConfig(dir)
	if pc.LoadError() == nil {
		t.Fatal("expected LoadError for invalid YAML, got nil")
	}
	if err := pc.Validate(); err == nil {
		t.Error("expected Validate to surface the parse error, got nil")
	}
}

func TestLoadProjectConfig_AbsentIsNotError(t *testing.T) {
	dir := t.TempDir() // no .treeline.yml written

	pc := LoadProjectConfig(dir)
	if pc.LoadError() != nil {
		t.Errorf("expected no LoadError for an absent config, got %v", pc.LoadError())
	}
	if err := pc.Validate(); err != nil {
		t.Errorf("expected Validate to pass for an absent config, got %v", err)
	}
}

func TestDatabasePatterns_ExtraAppendedInOrder(t *testing.T) {
	dir := t.TempDir()
	yml := `project: myapp
database:
  adapter: postgresql
  template: myapp_development
  pattern: "myapp_{worktree}"
  extra:
    - "{database}_test"
    - "{database}_queue"
`
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(yml), 0o644)

	got := LoadProjectConfig(dir).DatabasePatterns()
	want := []string{"myapp_{worktree}", "{database}_test", "{database}_queue"}
	if len(got) != len(want) {
		t.Fatalf("expected %d patterns, got %v", len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("pattern %d = %q, want %q (the primary leads, extras follow in order)", i, got[i], want[i])
		}
	}
}

func TestDatabasePatterns_ExtraWithoutPatternUsesDefaultPrimary(t *testing.T) {
	dir := t.TempDir()
	yml := "project: myapp\ndatabase:\n  template: myapp_development\n  extra:\n    - \"{database}_test\"\n"
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(yml), 0o644)

	got := LoadProjectConfig(dir).DatabasePatterns()
	want := []string{"{template}_{worktree}", "{database}_test"}
	if !slices.Equal(got, want) {
		t.Errorf("expected %v, got %v", want, got)
	}
}

func TestDatabaseExtras_MapFormOrdersByKey(t *testing.T) {
	dir := t.TempDir()
	yml := `project: myapp
database:
  adapter: postgresql
  template: myapp_development
  name: "myapp_{worktree}"
  extra:
    test: "{database.name}_test"
    analytics: "{database.name}_analytics"
    queue: "{database.name}_queue"
`
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(yml), 0o644)
	pc := LoadProjectConfig(dir)

	wantKeys := []string{"analytics", "queue", "test"}
	if got := pc.DatabaseExtraKeys(); !slices.Equal(got, wantKeys) {
		t.Errorf("extra keys = %v, want %v (sorted, since YAML map order is not preserved)", got, wantKeys)
	}
	wantPatterns := []string{
		"myapp_{worktree}",
		"{database.name}_analytics",
		"{database.name}_queue",
		"{database.name}_test",
	}
	if got := pc.DatabasePatterns(); !slices.Equal(got, wantPatterns) {
		t.Errorf("patterns = %v, want %v", got, wantPatterns)
	}
}

func TestDatabaseExtraKeys_ListFormHasNone(t *testing.T) {
	dir := t.TempDir()
	yml := "project: myapp\ndatabase:\n  template: myapp_development\n  extra:\n    - \"{database}_test\"\n"
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(yml), 0o644)

	if got := LoadProjectConfig(dir).DatabaseExtraKeys(); got != nil {
		t.Errorf("expected no keys for a positional extra list, got %v", got)
	}
}

func TestValidate_DatabaseExtraMapAndDottedReferences(t *testing.T) {
	cases := []struct {
		name, db string
		wantErr  bool
	}{
		{"map_form", "  name: \"myapp_{worktree}\"\n  extra:\n    test: \"{database.name}_test\"\n", false},
		{"map_form_bare_alias", "  name: \"myapp_{worktree}\"\n  extra:\n    test: \"{database}_test\"\n", false},
		{"uppercase_key", "  name: \"myapp_{worktree}\"\n  extra:\n    Test: \"{database.name}_test\"\n", true},
		{"hyphenated_key", "  name: \"myapp_{worktree}\"\n  extra:\n    my-test: \"{database.name}_t\"\n", true},
		{"digit_leading_key", "  name: \"myapp_{worktree}\"\n  extra:\n    2test: \"{database.name}_t\"\n", true},
		{"empty_map_pattern", "  name: \"myapp_{worktree}\"\n  extra:\n    test: \"\"\n", true},
		{"non_string_map_pattern", "  name: \"myapp_{worktree}\"\n  extra:\n    test: 42\n", true},
		{"dotted_name_in_extra", "  name: \"myapp_{worktree}\"\n  extra:\n    test: \"{database.name}_test\"\n", false},
		{"unknown_dotted_key", "  name: \"myapp_{worktree}\"\n  extra:\n    test: \"{database.extra.nope}_x\"\n", true},
		{"unknown_dotted_field", "  name: \"myapp_{worktree}\"\n  extra:\n    test: \"{database.template}_x\"\n", true},
		{"dotted_extra_in_list_form", "  name: \"myapp_{worktree}\"\n  extra:\n    - \"{database.extra.test}_x\"\n", true},
		{"dotted_name_in_primary", "  name: \"{database.name}_x\"\n", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			yml := "project: myapp\ndatabase:\n  adapter: postgresql\n  template: myapp_development\n" + c.db
			_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(yml), 0o644)

			err := LoadProjectConfig(dir).Validate()
			if c.wantErr && err == nil {
				t.Error("expected validation error, got nil")
			}
			if !c.wantErr && err != nil {
				t.Errorf("expected valid config, got %s", err)
			}
		})
	}
}

func TestValidateRejectsProjectPathsThatCanEscapeTheirRoots(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		want string
	}{
		{
			name: "env target traversal",
			yaml: "project: app\nenv_file:\n  path: ../outside.env\n",
			want: "env_file.path",
		},
		{
			name: "env seed traversal",
			yaml: "project: app\nenv_file:\n  path: .env\n  seed_from: config/../../outside.env\n",
			want: "env_file.seed_from",
		},
		{
			name: "absolute env target",
			yaml: "project: app\nenv_file: /tmp/outside.env\n",
			want: "env_file.path",
		},
		{
			name: "copy traversal",
			yaml: "project: app\ncopy_files:\n  - ../outside.key\n",
			want: "copy_files[0]",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, ProjectConfigFile), []byte(tt.yaml), 0o644); err != nil {
				t.Fatal(err)
			}
			err := LoadProjectConfigReadOnly(dir).Validate()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Validate() error = %v, want field %s", err, tt.want)
			}
		})
	}
}

func TestValidate_ExtrasCannotReferenceEachOther(t *testing.T) {
	// Names render independently — the primary first, then every extra against
	// that primary — so a chained reference would survive rendering as a
	// literal token and be sanitized into a garbage database name. Reject it
	// at Validate() instead of inventing a render order the config can't express.
	cases := []struct {
		name, db string
		wantErr  bool
	}{
		{"extra_references_primary", "  name: \"myapp_{worktree}\"\n  extra:\n    test: \"{database.name}_test\"\n", false},
		{"extra_references_bare_alias", "  name: \"myapp_{worktree}\"\n  extra:\n    test: \"{database}_test\"\n", false},
		{"extra_chains_to_another_extra", "  name: \"myapp_{worktree}\"\n  extra:\n    test: \"{database.name}_test\"\n    shard: \"{database.extra.test}_0\"\n", true},
		{"extra_references_itself", "  name: \"myapp_{worktree}\"\n  extra:\n    test: \"{database.extra.test}_x\"\n", true},
		{"primary_references_existing_extra", "  name: \"{database.extra.test}_x\"\n  extra:\n    test: \"{database.name}_test\"\n", true},
		{"primary_references_missing_extra", "  name: \"{database.extra.nope}_x\"\n  extra:\n    test: \"{database.name}_test\"\n", true},
		{"env_references_everything", "  name: \"myapp_{worktree}\"\n  extra:\n    test: \"{database.name}_test\"\n", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			yml := "project: myapp\ndatabase:\n  adapter: postgresql\n  template: myapp_development\n" + c.db
			if c.name == "env_references_everything" {
				yml += "env:\n  DB: \"{database.name}\"\n  TEST_DB: \"{database.extra.test}\"\n"
			}
			_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(yml), 0o644)

			err := LoadProjectConfig(dir).Validate()
			if c.wantErr && err == nil {
				t.Error("expected validation error, got nil")
			}
			if !c.wantErr && err != nil {
				t.Errorf("expected valid config, got %s", err)
			}
		})
	}
}

func TestValidate_ChainedExtraErrorExplainsWhy(t *testing.T) {
	dir := t.TempDir()
	yml := `project: myapp
database:
  template: myapp_development
  name: "myapp_{worktree}"
  extra:
    test: "{database.name}_test"
    shard: "{database.extra.test}_0"
`
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(yml), 0o644)

	err := LoadProjectConfig(dir).Validate()
	if err == nil {
		t.Fatal("expected an error for an extra referencing another extra")
	}
	for _, want := range []string{"database.extra.shard", "{database.extra.test}", "independently", "{database.name}"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q should mention %q", err, want)
		}
	}
}

func TestValidate_UnknownDottedTokenNamesThePath(t *testing.T) {
	dir := t.TempDir()
	yml := `project: myapp
database:
  template: myapp_development
  name: "myapp_{worktree}"
  extra:
    test: "{database.name}_test"
env:
  DATABASE_URL: "postgresql://localhost/{database.extra.queue}"
`
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(yml), 0o644)

	err := LoadProjectConfig(dir).Validate()
	if err == nil {
		t.Fatal("expected an error for a dotted token naming no field")
	}
	for _, want := range []string{"env.DATABASE_URL", "{database.extra.queue}", "{database.extra.test}"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q should mention %q", err, want)
		}
	}
}

func TestMigrateDatabaseName_RewritesAndIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".treeline.yml")
	yml := `project: myapp
database:
  adapter: postgresql
  template: myapp_development
  pattern: "{template}_{worktree}"
  sources:
    production:
      via: fly
      app: myapp
`
	_ = os.WriteFile(path, []byte(yml), 0o644)

	pc := LoadProjectConfig(dir)
	if got := pc.DatabasePatterns()[0]; got != "{template}_{worktree}" {
		t.Errorf("primary pattern = %q, want the migrated value of the old pattern key", got)
	}
	if db, _ := pc.Data["database"].(map[string]any); db["pattern"] != nil {
		t.Error("expected the legacy pattern key to be gone from the in-memory config")
	}

	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(after), "  name: \"{template}_{worktree}\"") {
		t.Errorf("expected the file to use database.name, got:\n%s", after)
	}
	if strings.Contains(string(after), "pattern:") {
		t.Errorf("expected the legacy key to be gone from the file, got:\n%s", after)
	}
	if !strings.Contains(string(after), "      via: fly") {
		t.Errorf("expected nested blocks to survive the migration, got:\n%s", after)
	}

	// Second load must be a no-op: the file already migrated.
	_ = LoadProjectConfig(dir)
	again, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(again) != string(after) {
		t.Errorf("migration is not idempotent:\nfirst:\n%s\nsecond:\n%s", after, again)
	}
}

func TestMigrateDatabaseName_ExplicitNameWins(t *testing.T) {
	dir := t.TempDir()
	yml := "project: myapp\ndatabase:\n  template: t\n  name: \"chosen_{worktree}\"\n  pattern: \"legacy_{worktree}\"\n"
	_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(yml), 0o644)

	if got := LoadProjectConfig(dir).DatabasePatterns()[0]; got != "chosen_{worktree}" {
		t.Errorf("primary pattern = %q, want the explicit name to win over the legacy key", got)
	}
}

func TestDatabasePatterns_LegacyPatternKeyStillRead(t *testing.T) {
	// A config whose migration could not write the file (or a Data map built
	// by hand) still resolves the primary through the legacy key.
	pc := &ProjectConfig{Data: map[string]any{
		"database": map[string]any{"pattern": "legacy_{worktree}"},
	}}
	if got := pc.DatabasePatterns()[0]; got != "legacy_{worktree}" {
		t.Errorf("primary pattern = %q, want legacy_{worktree}", got)
	}
}

func TestValidate_DatabasePatternAndExtra(t *testing.T) {
	cases := []struct {
		name, db string
		wantErr  bool
	}{
		{"scalar_pattern", "  pattern: \"{template}_{worktree}\"\n", false},
		{"scalar_pattern_with_extra", "  pattern: \"myapp_{worktree}\"\n  extra:\n    - \"{database}_test\"\n", false},
		{"extra_without_pattern", "  extra:\n    - \"{database}_test\"\n", false},
		{"list_form_pattern", "  pattern:\n    - \"myapp_{worktree}\"\n    - \"{database}_test\"\n", true},
		{"empty_pattern", "  pattern: \"\"\n", true},
		{"database_token_in_pattern", "  pattern: \"{database}_main\"\n", true},
		{"empty_extra_entry", "  pattern: \"myapp_{worktree}\"\n  extra:\n    - \"{database}_test\"\n    - \"\"\n", true},
		{"non_string_extra_entry", "  pattern: \"myapp_{worktree}\"\n  extra:\n    - 42\n", true},
		{"scalar_extra", "  pattern: \"myapp_{worktree}\"\n  extra: \"{database}_test\"\n", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			yml := "project: myapp\ndatabase:\n  adapter: postgresql\n  template: myapp_development\n" + c.db
			_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte(yml), 0o644)

			err := LoadProjectConfig(dir).Validate()
			if c.wantErr && err == nil {
				t.Error("expected validation error, got nil")
			}
			if !c.wantErr && err != nil {
				t.Errorf("expected valid config, got %s", err)
			}
		})
	}
}

func TestReadOnlyConfigMatchesWritableOracle(t *testing.T) {
	families := map[string]string{
		"database":     "database:\n  pattern: legacy_{worktree}\n",
		"branch":       "default_branch: release\n",
		"commands":     "setup_commands:\n  - bin/setup\nstart_command: bin/dev\n",
		"env_simple":   "env_file:\n  target: .env.test\n  source: .env.test\n",
		"env_extended": "env_file:\n  target: .env.test\n  source: .env.seed\n",
		"env_inline":   "env_file: {target: .env.test, source: .env.seed}\n",
		"editor":       "editor:\n  vscode_title: Legacy\n",
		"ports":        "ports_needed: 4\n",
		"modern":       "merge_target: main\ncommands: {start: bin/run}\nenv_file: .env.modern\nport_count: 2\n",
		"conflicts":    "database: {pattern: old, name: modern}\ndefault_branch: old\nmerge_target: modern\nsetup_commands: [old]\nstart_command: old\ncommands: {start: modern, setup: [modern]}\nenv_file: {target: .env.old, path: .env.modern}\neditor: {vscode_title: old, title: modern}\nports_needed: 8\nport_count: 2\n",
	}
	families["combined"] = families["database"] + families["branch"] + families["commands"] + families["env_extended"] + families["editor"] + families["ports"]
	for name, legacy := range families {
		t.Run(name, func(t *testing.T) {
			original, oracle := t.TempDir(), t.TempDir()
			content := []byte("project: fixture\n" + legacy)
			path := filepath.Join(original, ProjectConfigFile)
			for _, dir := range []string{original, oracle} {
				if err := os.WriteFile(filepath.Join(dir, ProjectConfigFile), content, 0640); err != nil {
					t.Fatal(err)
				}
			}
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			want := LoadProjectConfig(oracle)
			for range 2 {
				got := LoadProjectConfigReadOnly(original)
				if got.LoadError() != nil {
					t.Fatal(got.LoadError())
				}
				if !reflect.DeepEqual(got.Data, want.Data) {
					t.Fatalf("readonly=%#v\nwritable=%#v", got.Data, want.Data)
				}
			}
			after, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			entries, err := os.ReadDir(original)
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != string(content) || before.Mode() != after.Mode() || !os.SameFile(before, after) || len(entries) != 1 {
				t.Fatal("readonly changed bytes, mode, inode, or entries")
			}
		})
	}
}

func TestLoadProjectConfigReadOnlyQuietPreservesConfigAndSilence(t *testing.T) {
	root := t.TempDir()
	name := filepath.Join(root, ProjectConfigFile)
	original := []byte("project: fixture\nprivate_unknown_key: private-value\nports_needed: 2\ndatabase:\n  pattern: fixture_database\n")
	if err := os.WriteFile(name, original, 0600); err != nil {
		t.Fatal(err)
	}
	captured, err := os.CreateTemp(t.TempDir(), "output")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := captured.Close(); err != nil {
			t.Error(err)
		}
	}()
	stdout, stderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = captured, captured
	defer func() { os.Stdout, os.Stderr = stdout, stderr }()
	pc := LoadProjectConfigReadOnlyQuiet(root)
	os.Stdout, os.Stderr = stdout, stderr
	if pc.LoadError() != nil || pc.Data["port_count"] != 2 || Dig(pc.Data, "database", "name") != "fixture_database" {
		t.Fatal("quiet loader lost in-memory compatibility")
	}
	if info, err := captured.Stat(); err != nil || info.Size() != 0 {
		t.Fatal("quiet loader printed configuration", err)
	}
	after, err := os.ReadFile(name)
	if err != nil || string(after) != string(original) {
		t.Fatal("quiet loader rewrote config", err)
	}
}

func TestProjectConfig_RedisStrategy(t *testing.T) {
	cases := []struct {
		name, redis string
		want        string
		wantErr     string
	}{
		{"absent", "", "", ""},
		{"database", "redis:\n  strategy: database\n", "database", ""},
		{"prefixed", "redis:\n  strategy: prefixed\n", "prefixed", ""},
		{"empty_block", "redis:\n", "", ""},
		{"empty_mapping", "redis: {}\n", "", ""},
		// A typo must stop setup: falling back to the machine default would
		// leave the app on a shared database without saying so.
		{"misspelled_value", "redis:\n  strategy: databse\n", "", "redis.strategy"},
		{"wrong_case", "redis:\n  strategy: Database\n", "", "redis.strategy"},
		{"null_value", "redis:\n  strategy:\n", "", "redis.strategy"},
		{"non_string_value", "redis:\n  strategy: 1\n", "", "redis.strategy"},
		{"misspelled_key", "redis:\n  stratgy: database\n", "", "redis.stratgy"},
		{"user_level_key", "redis:\n  strategy: database\n  databases: 64\n", "", "redis.databases"},
		{"scalar_block", "redis: database\n", "", "must be a mapping"},
		// {redis_prefix} is always empty for a project that declares database.
		{"prefix_token_under_database", "redis:\n  strategy: database\nenv:\n  CABLE_PREFIX: \"{redis_prefix}\"\n", "", "env.CABLE_PREFIX"},
		{"prefix_token_under_prefixed", "redis:\n  strategy: prefixed\nenv:\n  CABLE_PREFIX: \"{redis_prefix}\"\n", "prefixed", ""},
		{"prefix_token_without_declaration", "env:\n  CABLE_PREFIX: \"{redis_prefix}\"\n", "", ""},
		{"list_block", "redis:\n  - database\n", "", "must be a mapping"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			_ = os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte("project: myapp\n"+c.redis), 0o644)

			pc := LoadProjectConfig(dir)
			err := pc.Validate()
			if c.wantErr == "" {
				if err != nil {
					t.Fatalf("expected a valid config, got: %v", err)
				}
				if got := pc.RedisStrategy(); got != c.want {
					t.Errorf("RedisStrategy() = %q, want %q", got, c.want)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected an error mentioning %q, got nil", c.wantErr)
			}
			if !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("error should mention %q; got: %v", c.wantErr, err)
			}
		})
	}
}
