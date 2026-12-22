package setup

import (
	"encoding/json"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/git-treeline/cli/internal/config"
	"github.com/git-treeline/cli/internal/interpolation"
	"github.com/git-treeline/cli/internal/registry"
)

func TestSyncRuntimeEnvResolvesLinksAndWritesReturnedValues(t *testing.T) {
	worktree := t.TempDir()
	registryFile := filepath.Join(t.TempDir(), "registry.json")
	RegistryPath = registryFile
	t.Cleanup(func() { RegistryPath = "" })

	if err := os.WriteFile(filepath.Join(worktree, ".treeline.yml"), []byte("project: app\nenv_file:\n  target: .env.local\nenv:\n  PORT: '{port}'\n  API_URL: '{resolve:api}'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(registry.RegistryData{Version: 1, Allocations: []registry.Allocation{
		{"worktree": worktree, "project": "app", "branch": "feature", "port": float64(4100), "ports": []any{float64(4100)}},
		{"worktree": filepath.Join(worktree, "api"), "project": "api", "branch": "linked", "port": float64(4200), "ports": []any{float64(4200)}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(registryFile, data, 0o644); err != nil {
		t.Fatal(err)
	}
	reg := registry.New(registryFile)
	if err := reg.SetLink(worktree, "api", "linked"); err != nil {
		t.Fatal(err)
	}

	uc := config.LoadUserConfig(filepath.Join(t.TempDir(), "config.json"))
	uc.Set("test.parallel_workers", "off") // this test pins the env template's exact output
	vars, err := SyncRuntimeEnv(worktree, uc)
	if err != nil {
		t.Fatal(err)
	}
	if got := vars["PORT"]; got != "4100" {
		t.Errorf("PORT = %q, want 4100", got)
	}
	if got := vars["API_URL"]; got != "http://127.0.0.1:4200" {
		t.Errorf("API_URL = %q", got)
	}
	contents, err := os.ReadFile(filepath.Join(worktree, ".env.local"))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(contents); got != "PORT=\"4100\"\nAPI_URL=\"http://127.0.0.1:4200\"\n" && got != "API_URL=\"http://127.0.0.1:4200\"\nPORT=\"4100\"\n" {
		t.Errorf("env file = %q", got)
	}
}

func TestResolveRuntimeEnvWithoutAllocationIsNoop(t *testing.T) {
	RegistryPath = filepath.Join(t.TempDir(), "registry.json")
	t.Cleanup(func() { RegistryPath = "" })

	vars, err := ResolveRuntimeEnv(t.TempDir(), config.LoadUserConfig(filepath.Join(t.TempDir(), "config.json")))
	if err != nil {
		t.Fatal(err)
	}
	if vars != nil {
		t.Errorf("vars = %#v, want nil", vars)
	}
}

func TestSyncRuntimeEnvRemovesOnlyUnchangedManagedAssignments(t *testing.T) {
	root := t.TempDir()
	t.Setenv("GTL_HOME", filepath.Join(root, "gtl-home"))
	worktree := filepath.Join(root, "worktree")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	registryFile := filepath.Join(root, "registry.json")
	RegistryPath = registryFile
	t.Cleanup(func() { RegistryPath = "" })
	if err := os.WriteFile(registryFile, []byte(`{"version":1,"allocations":[{"worktree":"`+worktree+`","project":"app","port":4300,"ports":[4300]}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(worktree, ".treeline.yml")
	if err := os.WriteFile(configPath, []byte("project: app\nenv_file: .env\nenv:\n  MANAGED: old\n  REMOVE: remove-me\n  USER_EDITED: old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	envPath := filepath.Join(worktree, ".env")
	if err := os.WriteFile(envPath, []byte("USER_KEY=keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	uc := config.LoadUserConfig(filepath.Join(root, "config.json"))
	uc.Set("test.parallel_workers", "off") // this test pins the env template's exact output
	initial := &Setup{WorktreePath: worktree, MainRepo: worktree, ProjectConfig: config.LoadProjectConfig(worktree), Log: io.Discard}
	if err := initial.writeEnvFile(map[string]string{"MANAGED": "old", "REMOVE": "remove-me", "USER_EDITED": "old"}); err != nil {
		t.Fatal(err)
	}

	contents, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatal(err)
	}
	contents = []byte(strings.Replace(string(contents), `USER_EDITED="old"`, "USER_EDITED=user-value", 1))
	if err := os.WriteFile(envPath, contents, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, []byte("project: app\nenv_file: .env\nenv:\n  MANAGED: new\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	vars, err := SyncRuntimeEnv(worktree, uc)
	if err != nil {
		t.Fatal(err)
	}
	if got := vars["MANAGED"]; got != "new" {
		t.Errorf("MANAGED = %q, want new", got)
	}
	contents, err = os.ReadFile(envPath)
	if err != nil {
		t.Fatal(err)
	}
	got := string(contents)
	if strings.Contains(got, "\nREMOVE=") {
		t.Errorf("unchanged removed key remained in env file:\n%s", got)
	}
	if !strings.Contains(got, "USER_KEY=keep") || !strings.Contains(got, "USER_EDITED=user-value") {
		t.Errorf("user entries were not preserved:\n%s", got)
	}
	if !strings.Contains(got, `MANAGED="new"`) {
		t.Errorf("managed value was not refreshed:\n%s", got)
	}

	if err := os.WriteFile(configPath, []byte("project: app\nenv_file: .env\nenv: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	vars, err = SyncRuntimeEnv(worktree, uc)
	if err != nil {
		t.Fatal(err)
	}
	if len(vars) != 0 {
		t.Errorf("empty template vars = %#v", vars)
	}
	contents, err = os.ReadFile(envPath)
	if err != nil {
		t.Fatal(err)
	}
	got = string(contents)
	if strings.Contains(got, "\nMANAGED=") || !strings.Contains(got, "USER_KEY=keep") || !strings.Contains(got, "USER_EDITED=user-value") {
		t.Errorf("empty template did not safely remove only managed values:\n%s", got)
	}
}

func TestWriteManagedEnvDoesNotClaimUntrackedLegacyAssignments(t *testing.T) {
	t.Setenv("GTL_HOME", filepath.Join(t.TempDir(), "gtl-home"))
	envPath := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(envPath, []byte("LEGACY=keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeManagedEnv(envPath, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(contents); got != "LEGACY=keep\n" {
		t.Errorf("untracked legacy assignment changed: %q", got)
	}
}

func TestManagedEnvStateStoresAssignmentHashes(t *testing.T) {
	t.Setenv("GTL_HOME", filepath.Join(t.TempDir(), "gtl-home"))
	envPath := filepath.Join(t.TempDir(), ".env")
	if err := writeManagedEnv(envPath, map[string]string{"TOKEN": "top-secret"}); err != nil {
		t.Fatal(err)
	}
	statePath, err := managedEnvStatePath(envPath)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "top-secret") {
		t.Errorf("managed state retained plaintext value: %s", data)
	}
	var state managedEnvState
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	if got := state.Assignments["TOKEN"]; len(got) != 64 {
		t.Errorf("assignment hash = %q", got)
	}
}

func TestWriteManagedEnvSharesOwnershipAcrossSymlinkedParent(t *testing.T) {
	root := t.TempDir()
	t.Setenv("GTL_HOME", filepath.Join(t.TempDir(), "gtl-home"))
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	aliasEnv := filepath.Join(alias, "missing", ".env")
	realEnv := filepath.Join(root, "missing", ".env")
	if err := writeManagedEnv(aliasEnv, map[string]string{"OLD_TARGET": "old-service"}); err != nil {
		t.Fatal(err)
	}
	aliasState, err := managedEnvStatePath(aliasEnv)
	if err != nil {
		t.Fatal(err)
	}
	realState, err := managedEnvStatePath(realEnv)
	if err != nil {
		t.Fatal(err)
	}
	if aliasState != realState {
		t.Fatalf("state paths differ for the same env file: alias=%s real=%s", aliasState, realState)
	}
	if err := writeManagedEnv(realEnv, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(realEnv)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(contents), "OLD_TARGET=") {
		t.Errorf("managed assignment remained through symlink alias: %s", contents)
	}
}

func TestSetEnvAssignmentsReplacesAppendsAndPreservesOtherLines(t *testing.T) {
	t.Setenv("GTL_HOME", filepath.Join(t.TempDir(), "gtl-home"))
	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")
	if err := os.WriteFile(envPath, []byte("# comment\nKEEP=1\nREPLACE=old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SetEnvAssignments(dir, ".env", "env_file.seed_from", map[string]string{"REPLACE": "new", "ADDED": "x"}); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatal(err)
	}
	want := "# comment\nKEEP=1\nREPLACE=\"new\"\nADDED=\"x\"\n"
	if got := string(contents); got != want {
		t.Errorf("env file = %q, want %q", got, want)
	}
	info, err := os.Stat(envPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("env file mode = %o, want 0600", info.Mode().Perm())
	}
}

func TestSetEnvAssignment(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{name: "appends to empty", content: "", want: "FOO=\"new\"\n"},
		{name: "appends after other keys", content: "A=1\n", want: "A=1\nFOO=\"new\"\n"},
		{name: "appends after missing final newline", content: "A=1", want: "A=1\nFOO=\"new\"\n"},
		{name: "replaces in place", content: "A=1\nFOO=old\nB=2\n", want: "A=1\nFOO=\"new\"\nB=2\n"},
		{name: "keeps export prefix", content: "export FOO=old\n", want: "export FOO=\"new\"\n"},
		{name: "keeps indentation", content: "  FOO=old\n", want: "  FOO=\"new\"\n"},
		{name: "collapses duplicates onto the first", content: "FOO=1\nA=1\nexport FOO=2\n", want: "FOO=\"new\"\nA=1\n"},
		{name: "keeps CRLF line endings", content: "A=1\r\nFOO=old\r\nB=2\r\n", want: "A=1\r\nFOO=\"new\"\r\nB=2\r\n"},
		{name: "replaces last line without newline", content: "A=1\nFOO=old", want: "A=1\nFOO=\"new\""},
		{name: "ignores commented assignment", content: "# FOO=old\n", want: "# FOO=old\nFOO=\"new\"\n"},
		{name: "ignores key with shared prefix", content: "FOO_BAR=1\n", want: "FOO_BAR=1\nFOO=\"new\"\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := setEnvAssignment(tt.content, "FOO", "new"); got != tt.want {
				t.Errorf("setEnvAssignment(%q) = %q, want %q", tt.content, got, tt.want)
			}
		})
	}
}

func TestSetEnvAssignmentsCreatesFileAndNestedDir(t *testing.T) {
	t.Setenv("GTL_HOME", filepath.Join(t.TempDir(), "gtl-home"))
	dir := t.TempDir()
	if err := SetEnvAssignments(dir, "config/.env.local", "env_file.path", map[string]string{"FOO": "bar"}); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(filepath.Join(dir, "config", ".env.local"))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(contents); got != "FOO=\"bar\"\n" {
		t.Errorf("env file = %q", got)
	}
}

func TestSetEnvAssignmentsDoesNotClaimOwnership(t *testing.T) {
	t.Setenv("GTL_HOME", filepath.Join(t.TempDir(), "gtl-home"))
	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env.local")
	if err := SetEnvAssignments(dir, ".env.local", "env_file.path", map[string]string{"USER_KEY": "mine"}); err != nil {
		t.Fatal(err)
	}
	// A later managed sync that no longer includes USER_KEY must leave it alone.
	if err := writeManagedEnv(envPath, map[string]string{"PORT": "3000"}); err != nil {
		t.Fatal(err)
	}
	if err := writeManagedEnv(envPath, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(contents), "USER_KEY=\"mine\"\n") {
		t.Errorf("user assignment removed by managed sync: %q", contents)
	}
	if strings.Contains(string(contents), "PORT=") {
		t.Errorf("managed assignment not removed: %q", contents)
	}
}

func TestUnsetEnvAssignmentsRemovesAllOccurrencesAndPreservesOthers(t *testing.T) {
	t.Setenv("GTL_HOME", filepath.Join(t.TempDir(), "gtl-home"))
	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")
	if err := os.WriteFile(envPath, []byte("# comment\nGONE=1\nKEEP=1\nexport GONE=2\nGONE_NOT=3\n  ALSO=x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	removed, err := UnsetEnvAssignments(dir, ".env", "env_file.seed_from", []string{"GONE", "ALSO", "ABSENT"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"ALSO", "GONE"}; !slices.Equal(removed, want) {
		t.Errorf("removed = %v, want %v", removed, want)
	}
	contents, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(contents), "# comment\nKEEP=1\nGONE_NOT=3\n"; got != want {
		t.Errorf("env file = %q, want %q", got, want)
	}
}

func TestUnsetEnvAssignmentsNoMatchLeavesFileUntouched(t *testing.T) {
	t.Setenv("GTL_HOME", filepath.Join(t.TempDir(), "gtl-home"))
	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")
	if err := os.WriteFile(envPath, []byte("KEEP=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(envPath)
	if err != nil {
		t.Fatal(err)
	}
	removed, err := UnsetEnvAssignments(dir, ".env", "env_file.seed_from", []string{"ABSENT"})
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 0 {
		t.Errorf("removed = %v, want none", removed)
	}
	after, err := os.Stat(envPath)
	if err != nil {
		t.Fatal(err)
	}
	if before.Mode() != after.Mode() || !before.ModTime().Equal(after.ModTime()) {
		t.Errorf("file was rewritten on no-op: mode %v->%v", before.Mode(), after.Mode())
	}
}

func TestUnsetEnvAssignmentsMissingFileIsNoop(t *testing.T) {
	t.Setenv("GTL_HOME", filepath.Join(t.TempDir(), "gtl-home"))
	dir := t.TempDir()
	removed, err := UnsetEnvAssignments(dir, "config/.env.local", "env_file.path", []string{"FOO"})
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 0 {
		t.Errorf("removed = %v, want none", removed)
	}
	if _, err := os.Stat(filepath.Join(dir, "config")); !os.IsNotExist(err) {
		t.Errorf("unset created the env file's directory: %v", err)
	}
}

func TestSeedEnvFileSymlinkIsRefusedForEditingButReadForSeeding(t *testing.T) {
	t.Setenv("GTL_HOME", filepath.Join(t.TempDir(), "gtl-home"))
	mainRepo := t.TempDir()
	pc := config.LoadProjectConfig(mainRepo) // default seed_from: .env.local
	if err := os.WriteFile(filepath.Join(mainRepo, "real.env"), []byte("A=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real.env", filepath.Join(mainRepo, ".env.local")); err != nil {
		t.Fatal(err)
	}

	name, err := SeedEnvFile(mainRepo, pc)
	if err != nil {
		t.Fatal(err)
	}
	if name != ".env.local" {
		t.Fatalf("SeedEnvFile() = %q, want the unresolved .env.local", name)
	}
	if err := SetEnvAssignments(mainRepo, name, "env_file.seed_from", map[string]string{"FOO": "bar"}); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Errorf("set through symlinked seed: got %v, want symlink refusal", err)
	}
	if _, err := UnsetEnvAssignments(mainRepo, name, "env_file.seed_from", []string{"A"}); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Errorf("unset through symlinked seed: got %v, want symlink refusal", err)
	}
	contents, err := os.ReadFile(filepath.Join(mainRepo, "real.env"))
	if err != nil {
		t.Fatal(err)
	}
	if string(contents) != "A=1\n" {
		t.Errorf("symlink target was modified: %q", contents)
	}

	root, err := openRoot(mainRepo, "env_file.seed_from")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	if got, err := seedEnvName(root, pc, true); err != nil || got != "real.env" {
		t.Errorf("seedEnvName(follow) = %q, %v; provisioning must still read through the symlink", got, err)
	}
}

func TestSeedEnvFileFallsBackToDotEnvWhenSeedMissing(t *testing.T) {
	mainRepo := t.TempDir()
	pc := config.LoadProjectConfig(mainRepo) // default seed_from: .env.local
	if err := os.WriteFile(filepath.Join(mainRepo, ".env"), []byte("A=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := SeedEnvFile(mainRepo, pc)
	if err != nil {
		t.Fatal(err)
	}
	if got != ".env" {
		t.Errorf("SeedEnvFile() = %q, want .env fallback", got)
	}
	if err := os.WriteFile(filepath.Join(mainRepo, ".env.local"), []byte("B=2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = SeedEnvFile(mainRepo, pc)
	if err != nil {
		t.Fatal(err)
	}
	if got != ".env.local" {
		t.Errorf("SeedEnvFile() = %q, want configured .env.local", got)
	}
}

func TestSetEnvAssignmentsRefusesSymlinkedFile(t *testing.T) {
	t.Setenv("GTL_HOME", filepath.Join(t.TempDir(), "gtl-home"))
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "elsewhere.env")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, ".env")); err != nil {
		t.Fatal(err)
	}
	err := SetEnvAssignments(dir, ".env", "env_file.seed_from", map[string]string{"FOO": "bar"})
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink refusal, got %v", err)
	}
}

func TestResolveRuntimeEnvRouterTokensMatchSetup(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("GTL_HOME", filepath.Join(root, "gtl"))
	worktree := filepath.Join(root, "worktree")
	if err := os.Mkdir(worktree, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, config.ProjectConfigFile), []byte("project: app\nenv:\n  PORT: '{port}'\n  ROUTER_URL: '{router_url}'\n  ROUTER_HOST: '{router_host}'\n  ROUTER_DOMAIN: '{router_domain}'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldRegistryPath := RegistryPath
	RegistryPath = filepath.Join(root, "registry.json")
	t.Cleanup(func() { RegistryPath = oldRegistryPath })
	entry := registry.Allocation{"worktree": worktree, "project": "app", "branch": "", "port": float64(4100), "ports": []any{float64(4100)}}
	if err := registry.New(RegistryPath).Allocate(entry); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{config.RouterModeDisabled, config.RouterModeEnabled, config.RouterModePrompt} {
		t.Run(mode, func(t *testing.T) {
			uc := config.LoadUserConfig(filepath.Join(root, "config.json"))
			uc.Set("router.mode", mode)
			uc.Set("test.parallel_workers", "off") // setup adds the cap when it writes the file, not in buildEnvVars
			uc.Set("router.domain", "router.test")
			initial := &Setup{UserConfig: uc, ProjectConfig: config.LoadProjectConfigReadOnly(worktree)}
			setupEnv, err := initial.buildEnvVars(interpolation.Allocation(maps.Clone(entry)), "")
			if err != nil {
				t.Fatal(err)
			}
			runtimeEnv, err := ResolveRuntimeEnv(worktree, uc)
			if err != nil {
				t.Fatal(err)
			}
			if !maps.Equal(setupEnv, runtimeEnv) {
				t.Fatalf("setup = %#v, runtime = %#v", setupEnv, runtimeEnv)
			}
			want := map[string]string{"PORT": "4100", "ROUTER_URL": "https://app.router.test", "ROUTER_HOST": "router.test", "ROUTER_DOMAIN": "router.test"}
			if mode == config.RouterModeDisabled {
				want["ROUTER_URL"], want["ROUTER_HOST"], want["ROUTER_DOMAIN"] = "", "", ""
			}
			if !maps.Equal(runtimeEnv, want) {
				t.Fatalf("runtime = %#v, want %#v", runtimeEnv, want)
			}
		})
	}
}
