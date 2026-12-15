package allocator

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/git-treeline/cli/internal/config"
	"github.com/git-treeline/cli/internal/registry"
	"github.com/google/uuid"
)

func testAllocator(t *testing.T, portsNeeded int, yamlExtra string) (*Allocator, *registry.Registry) {
	t.Helper()

	dir := t.TempDir()
	regPath := filepath.Join(dir, "registry.json")
	reg := registry.New(regPath)

	confPath := filepath.Join(dir, "config.json")
	_ = os.WriteFile(confPath, []byte(`{"port":{"base":3000,"increment":10},"redis":{"strategy":"prefixed","url":"redis://localhost:6379"}}`), 0o644)
	uc := config.LoadUserConfig(confPath)

	projDir := filepath.Join(dir, "project")
	_ = os.MkdirAll(projDir, 0o755)
	yml := "project: test\n"
	if portsNeeded > 0 {
		yml += "port_count: " + itoa(portsNeeded) + "\n"
	}
	yml += "database:\n  adapter: postgresql\n  template: test_dev\n  pattern: \"{template}_{worktree}\"\n"
	yml += yamlExtra
	_ = os.WriteFile(filepath.Join(projDir, ".treeline.yml"), []byte(yml), 0o644)
	pc := config.LoadProjectConfig(projDir)

	return New(uc, pc, reg), reg
}

func itoa(n int) string {
	return string(rune('0') + rune(n))
}

func managedDevAllocator(t *testing.T, reservationKey string) (*Allocator, *registry.Registry) {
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
	for _, directory := range []string{private, normal} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("GTL_HOME", private)
	normalConfig := `{"port":{"increment":10,"reservations":{"@treeline-dev-qa/slot-01":42000,"@treeline-dev-qa/slot-02":42010,"@treeline-dev-qa/slot-03":42020,"@treeline-dev-qa/slot-04":42030}}}`
	privateConfig := fmt.Sprintf(`{"port":{"base":42000,"increment":10,"reservations":{%q:42000}},"router":{"mode":"disabled"}}`, reservationKey)
	for path, body := range map[string]string{
		filepath.Join(normal, "config.json"):    normalConfig,
		filepath.Join(normal, "registry.json"):  `{"version":4,"allocations":[],"relationships":[]}`,
		filepath.Join(private, "config.json"):   privateConfig,
		filepath.Join(private, "registry.json"): `{"version":4,"allocations":[]}`,
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	project := filepath.Join(home, ".treeline-dev", "workspaces", "fixture")
	if err := os.MkdirAll(project, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, config.ProjectConfigFile), []byte("project: fixture\nport_count: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reg := registry.New(filepath.Join(private, "registry.json"))
	al := New(config.LoadUserConfig(filepath.Join(private, "config.json")), config.LoadProjectConfigReadOnly(project), reg)
	al.PortFree = func(int) bool { return true }
	return al, reg
}

func TestManagedDevAllocateUsesExactMappedPort(t *testing.T) {
	al, _ := managedDevAllocator(t, "fixture/feature")
	alloc, err := al.Allocate("/fixture/worktree", "worktree", false, "feature")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(alloc.Ports, []int{42000}) || alloc.PrimaryDatabase() != "" || alloc.RedisPrefix != "" || alloc.RedisDB != 0 {
		t.Fatalf("managed allocation = %#v", alloc)
	}
}

func TestManagedDevAllocateRefusesUnmappedWithoutRegistryWrite(t *testing.T) {
	al, _ := managedDevAllocator(t, "fixture/feature")
	registryPath := filepath.Join(os.Getenv("GTL_HOME"), "registry.json")
	before, err := os.ReadFile(registryPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := al.Allocate("/fixture/worktree", "worktree", false, "other"); err == nil {
		t.Fatal("unmapped branch was allocated")
	}
	after, err := os.ReadFile(registryPath)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(before, after) {
		t.Fatal("registry changed after managed-dev refusal")
	}
}

func TestManagedDevAllocateRejectsConfiguredResources(t *testing.T) {
	al, _ := managedDevAllocator(t, "fixture/feature")
	path := filepath.Join(al.ProjectConfig.ProjectRoot, config.ProjectConfigFile)
	unsafe := "project: fixture\nport_count: 1\ndatabase:\n  adapter: sqlite\n  name: fixture.sqlite3\n"
	if err := os.WriteFile(path, []byte(unsafe), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := al.Allocate("/fixture/worktree", "worktree", false, "feature"); err == nil {
		t.Fatal("managed-dev allocator silently discarded configured database resources")
	}
}

func TestManagedDevSQLiteAllocationRetainsAndReusesDatabase(t *testing.T) {
	for _, main := range []bool{false, true} {
		t.Run(fmt.Sprint("main=", main), func(t *testing.T) {
			key := "fixture/feature"
			if main {
				key = "fixture"
			}
			al, reg := managedDevAllocator(t, key)
			configPath := filepath.Join(al.ProjectConfig.ProjectRoot, config.ProjectConfigFile)
			body := "project: fixture\nport_count: 1\ndatabase:\n  adapter: sqlite\n  template: db/template.sqlite3\n  name: 'db/{worktree}.sqlite3'\n"
			if err := os.WriteFile(configPath, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			root := al.ProjectConfig.ProjectRoot
			name := filepath.Base(root)
			first, err := al.Allocate(root, name, main, "feature")
			if err != nil {
				t.Fatal(err)
			}
			want := "db_fixture_sqlite3"
			if main {
				want = "db/template.sqlite3"
			}
			if first.DatabaseAdapter != "sqlite" || !slices.Equal(first.Databases, []string{want}) {
				t.Fatalf("database stripped or naming changed: %#v", first)
			}
			second, err := al.Allocate(root, name, main, "feature")
			if err != nil || !second.Reused || !slices.Equal(second.Databases, first.Databases) {
				t.Fatalf("reuse: %#v %v", second, err)
			}
			before, err := os.ReadFile(reg.Path)
			if err != nil {
				t.Fatal(err)
			}
			changed := strings.ReplaceAll(body, "db/template.sqlite3", "db/replaced.sqlite3")
			if !main {
				changed = strings.ReplaceAll(body, "db/{worktree}.sqlite3", "other/{worktree}.sqlite3")
			}
			if err := os.WriteFile(configPath, []byte(changed), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := al.Allocate(root, name, main, "feature"); err == nil {
				t.Fatal("changed database configuration reused retained allocation")
			}
			after, err := os.ReadFile(reg.Path)
			if err != nil || !slices.Equal(before, after) {
				t.Fatal("refusal changed retained registry", err)
			}
		})
	}
}

func TestManagedDevSQLiteAllocationRefusesDriftBeforeRegistryWrite(t *testing.T) {
	al, _ := managedDevAllocator(t, "fixture/feature")
	configPath := filepath.Join(al.ProjectConfig.ProjectRoot, config.ProjectConfigFile)
	body := "project: fixture\nport_count: 1\ndatabase:\n  adapter: sqlite\n  template: db/template.sqlite3\n  name: '{worktree}'\n"
	if err := os.WriteFile(configPath, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	registryPath := filepath.Join(os.Getenv("GTL_HOME"), "registry.json")
	before, err := os.ReadFile(registryPath)
	if err != nil {
		t.Fatal(err)
	}
	al.PortFree = func(int) bool {
		if err := os.WriteFile(configPath, []byte(strings.ReplaceAll(body, "'{worktree}'", "'changed_{worktree}'")), 0600); err != nil {
			t.Fatal(err)
		}
		return true
	}
	if _, err := al.Allocate(al.ProjectConfig.ProjectRoot, "fixture", false, "feature"); err == nil {
		t.Fatal("changed database configuration allocated")
	}
	after, err := os.ReadFile(registryPath)
	if err != nil || !slices.Equal(before, after) {
		t.Fatal("refusal changed registry", err)
	}
}

func TestManagedDevAllocateRefusesRetainedMismatchAndBusyOwnPort(t *testing.T) {
	for _, test := range []struct {
		name string
		port int
		free bool
	}{
		{name: "outside mapping", port: 43000, free: true},
		{name: "busy despite supervisor", port: 42000, free: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			al, reg := managedDevAllocator(t, "fixture/feature")
			entry := registry.Allocation{"project": "fixture", "worktree": "/fixture/worktree", "worktree_name": "worktree", "branch": "feature", "port": test.port, "ports": []any{test.port}, "port_1": test.port, "database": "", "database_adapter": "", "redis_db": nil, "redis_prefix": nil}
			if err := reg.Allocate(entry); err != nil {
				t.Fatal(err)
			}
			al.PortFree = func(int) bool { return test.free }
			al.SupervisorLive = func(string) bool { return true }
			if _, err := al.Allocate("/fixture/worktree", "worktree", false, "feature"); err == nil {
				t.Fatal("unsafe retained allocation was accepted")
			}
		})
	}
}

func TestNormalAllocateSkipsManagedDevSentinelBlocksAndPreservesRegistry(t *testing.T) {
	t.Setenv("TREELINE_MANAGED", "")
	t.Setenv("TREELINE_CHANNEL", "")
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.json")
	userConfig := `{"port":{"base":42000,"increment":10,"reservations":{"@treeline-dev-qa/slot-01":42000,"@treeline-dev-qa/slot-02":42010,"@treeline-dev-qa/slot-03":42020,"@treeline-dev-qa/slot-04":42030}},"router":{"mode":"disabled"}}`
	if err := os.WriteFile(configPath, []byte(userConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(dir, "project")
	if err := os.MkdirAll(project, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, config.ProjectConfigFile), []byte("project: ordinary\nport_count: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reg := registry.New(filepath.Join(dir, "registry.json"))
	for i := range 53 {
		port := 43000 + i
		entry := registry.Allocation{
			"project": "ordinary", "worktree": fmt.Sprintf("/ordinary/%02d", i),
			"worktree_name": fmt.Sprintf("ordinary-%02d", i), "branch": fmt.Sprintf("branch-%02d", i),
			"port": port, "ports": []any{port}, "port_1": port,
		}
		if err := reg.Allocate(entry); err != nil {
			t.Fatal(err)
		}
	}
	before := reg.Allocations()
	al := New(config.LoadUserConfig(configPath), config.LoadProjectConfigReadOnly(project), reg)
	var inspected []int
	al.PortFree = func(port int) bool {
		inspected = append(inspected, port)
		return true
	}
	alloc, err := al.Allocate("/ordinary/new", "new", false, "new")
	if err != nil {
		t.Fatal(err)
	}
	if alloc.Port != 42040 {
		t.Fatalf("normal allocation port = %d, want first port after all four sentinel blocks", alloc.Port)
	}
	if !slices.Equal(inspected, []int{42040}) {
		t.Fatalf("listener probe candidates = %v, want only 42040", inspected)
	}
	after := reg.Allocations()
	if len(after) != len(before)+1 {
		t.Fatalf("allocation count = %d, want %d", len(after), len(before)+1)
	}
	for i := range before {
		beforeJSON, _ := json.Marshal(before[i])
		afterJSON, _ := json.Marshal(after[i])
		if !slices.Equal(beforeJSON, afterJSON) {
			t.Fatalf("ordinary allocation %d changed\nbefore: %s\nafter:  %s", i, beforeJSON, afterJSON)
		}
	}
}

func TestAllocate_SinglePort(t *testing.T) {
	al, _ := testAllocator(t, 1, "")
	alloc, err := al.Allocate("/wt/branch-a", "branch-a", false)
	if err != nil {
		t.Fatal(err)
	}
	if alloc.Port < 3010 {
		t.Errorf("expected port >= 3010, got %d", alloc.Port)
	}
	if len(alloc.Ports) != 1 {
		t.Errorf("expected 1 port, got %d", len(alloc.Ports))
	}
	if alloc.Reused {
		t.Error("expected Reused=false for new allocation")
	}
}

func TestAllocate_MultiPort(t *testing.T) {
	al, _ := testAllocator(t, 2, "")
	alloc, err := al.Allocate("/wt/branch-a", "branch-a", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(alloc.Ports) != 2 {
		t.Errorf("expected 2 ports, got %d", len(alloc.Ports))
	}
	if alloc.Ports[1] != alloc.Ports[0]+1 {
		t.Errorf("expected contiguous ports, got %v", alloc.Ports)
	}
}

func TestAllocate_Idempotent(t *testing.T) {
	al, reg := testAllocator(t, 1, "")

	first, err := al.Allocate("/wt/branch-a", "branch-a", false)
	if err != nil {
		t.Fatal(err)
	}
	_ = reg.Allocate(first.ToRegistryEntry())

	second, err := al.Allocate("/wt/branch-a", "branch-a", false)
	if err != nil {
		t.Fatal(err)
	}
	if !second.Reused {
		t.Error("expected Reused=true on second allocation")
	}
	if second.Port != first.Port {
		t.Errorf("expected same port %d, got %d", first.Port, second.Port)
	}
}

func TestAllocate_IdempotentPreservesAllFields(t *testing.T) {
	al, reg := testAllocator(t, 2, "")

	first, _ := al.Allocate("/wt/branch-a", "branch-a", false)
	_ = reg.Allocate(first.ToRegistryEntry())

	second, _ := al.Allocate("/wt/branch-a", "branch-a", false)
	if second.PrimaryDatabase() != first.PrimaryDatabase() {
		t.Errorf("expected database %s, got %s", first.PrimaryDatabase(), second.PrimaryDatabase())
	}
	if len(second.Ports) != 2 {
		t.Errorf("expected 2 ports preserved, got %d", len(second.Ports))
	}
	if second.RedisPrefix != first.RedisPrefix {
		t.Errorf("expected redis prefix %s, got %s", first.RedisPrefix, second.RedisPrefix)
	}
}

func TestAllocate_SkipsUsedPorts(t *testing.T) {
	al, reg := testAllocator(t, 1, "")
	_ = reg.Allocate(registry.Allocation{
		"worktree": "/wt/existing",
		"port":     float64(3010),
		"ports":    []any{float64(3010)},
	})

	alloc, err := al.Allocate("/wt/new", "new", false)
	if err != nil {
		t.Fatal(err)
	}
	if alloc.Port == 3010 {
		t.Error("expected to skip used port 3010")
	}
}

func TestAllocate_MultiPort_NonOverlapping(t *testing.T) {
	al, reg := testAllocator(t, 2, "")
	_ = reg.Allocate(registry.Allocation{
		"worktree": "/wt/existing",
		"port":     float64(3010),
		"ports":    []any{float64(3010), float64(3011)},
	})

	alloc, err := al.Allocate("/wt/new", "new", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range alloc.Ports {
		if p == 3010 || p == 3011 {
			t.Errorf("port %d overlaps with existing allocation", p)
		}
	}
}

func TestAllocate_PortsNeededExceedsIncrement(t *testing.T) {
	dir := t.TempDir()
	regPath := filepath.Join(dir, "registry.json")
	reg := registry.New(regPath)

	confPath := filepath.Join(dir, "config.json")
	_ = os.WriteFile(confPath, []byte(`{"port":{"base":3000,"increment":2}}`), 0o644)
	uc := config.LoadUserConfig(confPath)

	projDir := filepath.Join(dir, "project")
	_ = os.MkdirAll(projDir, 0o755)
	_ = os.WriteFile(filepath.Join(projDir, ".treeline.yml"), []byte("project: test\nport_count: 5\n"), 0o644)
	pc := config.LoadProjectConfig(projDir)

	al := New(uc, pc, reg)
	_, err := al.Allocate("/wt/x", "x", false)
	if err == nil {
		t.Fatal("expected error when port_count > increment")
	}
}

func TestAllocate_DatabaseName(t *testing.T) {
	al, _ := testAllocator(t, 1, "")
	alloc, err := al.Allocate("/wt/feature-branch", "feature-branch", false)
	if err != nil {
		t.Fatal(err)
	}
	if alloc.PrimaryDatabase() != "test_dev_feature_branch" {
		t.Errorf("expected test_dev_feature_branch, got %s", alloc.PrimaryDatabase())
	}
}

func TestBuildDatabaseNames_SanitizesFullResult(t *testing.T) {
	cases := []struct {
		name, project, template, pattern, worktreeName, want string
	}{
		{
			name:         "dashed_project_in_pattern",
			project:      "fitter-app",
			template:     "fitter_app_development",
			pattern:      "{project}_{worktree}",
			worktreeName: "feature/x",
			want:         "fitter_app_feature_x",
		},
		{
			name:         "dashed_template_value",
			project:      "fitter",
			template:     "fitter-dev",
			pattern:      "{template}_{worktree}",
			worktreeName: "feature_x",
			want:         "fitter_dev_feature_x",
		},
		{
			name:         "default_pattern_dashed_worktree",
			project:      "fitter",
			template:     "fitter_development",
			pattern:      "{template}_{worktree}",
			worktreeName: "feature-branch",
			want:         "fitter_development_feature_branch",
		},
		{
			name:         "leading_and_trailing_dashes_collapse",
			project:      "fitter",
			template:     "-weird-",
			pattern:      "{template}_{worktree}",
			worktreeName: "x",
			want:         "weird_x",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			yamlExtra := ""
			al, _ := testAllocator(t, 1, yamlExtra)
			al.ProjectConfig.Data["project"] = c.project
			al.ProjectConfig.Data["database"] = map[string]any{
				"adapter":  "postgresql",
				"template": c.template,
				"pattern":  c.pattern,
			}
			got := al.buildDatabaseNames(c.worktreeName)
			if len(got) != 1 || got[0] != c.want {
				t.Errorf("buildDatabaseNames(%q) with project=%q template=%q pattern=%q\n  got:  %q\n  want: [%q]",
					c.worktreeName, c.project, c.template, c.pattern, got, c.want)
			}
		})
	}
}

func TestAllocate_RedisPrefix(t *testing.T) {
	al, _ := testAllocator(t, 1, "")
	alloc, err := al.Allocate("/wt/my-branch", "my-branch", false)
	if err != nil {
		t.Fatal(err)
	}
	if alloc.RedisPrefix != "test:my-branch" {
		t.Errorf("expected test:my-branch, got %s", alloc.RedisPrefix)
	}
}

func TestAllocate_RedisDatabaseStrategy(t *testing.T) {
	dir := t.TempDir()
	regPath := filepath.Join(dir, "registry.json")
	reg := registry.New(regPath)

	confPath := filepath.Join(dir, "config.json")
	_ = os.WriteFile(confPath, []byte(`{"port":{"base":3000,"increment":10},"redis":{"strategy":"database","url":"redis://localhost:6379"}}`), 0o644)
	uc := config.LoadUserConfig(confPath)

	projDir := filepath.Join(dir, "project")
	_ = os.MkdirAll(projDir, 0o755)
	_ = os.WriteFile(filepath.Join(projDir, ".treeline.yml"), []byte("project: test\ndatabase:\n  adapter: postgresql\n  template: test_dev\n  pattern: \"{template}_{worktree}\"\n"), 0o644)
	pc := config.LoadProjectConfig(projDir)

	al := New(uc, pc, reg)
	alloc, err := al.Allocate("/wt/a", "a", false)
	if err != nil {
		t.Fatal(err)
	}
	if alloc.RedisDB != 1 {
		t.Errorf("expected redis db 1, got %d", alloc.RedisDB)
	}
}

// seedRedisDBs registers placeholder allocations occupying redis DBs 1..n so
// the next "database"-strategy allocation sees them as taken.
func seedRedisDBs(t *testing.T, reg *registry.Registry, n int) {
	t.Helper()
	for i := 1; i <= n; i++ {
		entry := registry.Allocation{
			"worktree": fmt.Sprintf("/wt/seed-%d", i),
			"project":  "test",
			"port":     3000 + i,
			"ports":    []any{3000 + i},
			"redis_db": float64(i),
		}
		if err := reg.Allocate(entry); err != nil {
			t.Fatalf("seeding redis db %d: %v", i, err)
		}
	}
}

func redisDBAllocator(t *testing.T, extraConfig string) (*Allocator, *registry.Registry) {
	t.Helper()
	dir := t.TempDir()
	reg := registry.New(filepath.Join(dir, "registry.json"))

	confPath := filepath.Join(dir, "config.json")
	conf := fmt.Sprintf(`{"port":{"base":3000,"increment":10},"redis":{"url":"redis://localhost:6379"%s}}`, extraConfig)
	_ = os.WriteFile(confPath, []byte(conf), 0o644)
	uc := config.LoadUserConfig(confPath)

	projDir := filepath.Join(dir, "project")
	_ = os.MkdirAll(projDir, 0o755)
	_ = os.WriteFile(filepath.Join(projDir, ".treeline.yml"), []byte("project: test\ndatabase:\n  adapter: postgresql\n  template: test_dev\n  pattern: \"{template}_{worktree}\"\n"), 0o644)
	pc := config.LoadProjectConfig(projDir)

	return New(uc, pc, reg), reg
}

func TestAllocate_RedisExhaustedFailsLoud(t *testing.T) {
	al, reg := redisDBAllocator(t, `,"strategy":"database"`)
	// Default cap of 16 → slots 1..15. Fill them all.
	seedRedisDBs(t, reg, 15)

	_, err := al.Allocate("/wt/overflow", "overflow", false)
	if err == nil {
		t.Fatal("expected exhaustion error when all 15 DB slots are taken, got nil (silent collision)")
	}
	for _, want := range []string{"redis.databases", "gtl release"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error should mention %q remedy; got: %v", want, err)
		}
	}
	// Switching to prefixes breaks any app that cannot prefix its keys, such
	// as one running Sidekiq, so the error does not offer it.
	if strings.Contains(err.Error(), "redis.strategy prefixed") {
		t.Errorf("error should not suggest the prefixed strategy; got: %v", err)
	}
}

func TestAllocate_RedisDatabasesRaisesCap(t *testing.T) {
	// Raise the pool to 64. Slots 1..15 taken → next should land on db16,
	// which the stock 16-DB cap would have rejected (proving config is read).
	al, reg := redisDBAllocator(t, `,"strategy":"database","databases":64`)
	seedRedisDBs(t, reg, 15)

	alloc, err := al.Allocate("/wt/sixteen", "sixteen", false)
	if err != nil {
		t.Fatalf("expected success with raised cap, got: %v", err)
	}
	if alloc.RedisDB != 16 {
		t.Errorf("expected redis db 16 with cap 64, got %d", alloc.RedisDB)
	}
}

func TestAllocate_PrefixedNeverExhausts(t *testing.T) {
	al, reg := redisDBAllocator(t, `,"strategy":"prefixed"`)
	// Even with every DB slot notionally taken, prefixed isolation ignores
	// the ceiling entirely.
	seedRedisDBs(t, reg, 15)

	alloc, err := al.Allocate("/wt/anything", "anything", false)
	if err != nil {
		t.Fatalf("prefixed strategy must not exhaust, got: %v", err)
	}
	if alloc.RedisDB != 0 || alloc.RedisPrefix == "" {
		t.Errorf("expected prefix isolation (db0 + prefix), got db=%d prefix=%q", alloc.RedisDB, alloc.RedisPrefix)
	}
}

func TestToRegistryEntry_Format(t *testing.T) {
	alloc := &Allocation{
		Project:      "salt",
		Worktree:     "/wt/branch",
		WorktreeName: "branch",
		Branch:       "feature-auth",
		Port:         3010,
		Ports:        []int{3010, 3011},
		Databases:    []string{"salt_dev_branch"},
		RedisPrefix:  "salt:branch",
	}

	entry := alloc.ToRegistryEntry()
	raw, _ := json.Marshal(entry)
	var parsed map[string]any
	_ = json.Unmarshal(raw, &parsed)

	if parsed["project"] != "salt" {
		t.Errorf("expected salt, got %v", parsed["project"])
	}
	if parsed["branch"] != "feature-auth" {
		t.Errorf("expected feature-auth, got %v", parsed["branch"])
	}
	if ports, ok := parsed["ports"].([]any); ok {
		if len(ports) != 2 {
			t.Errorf("expected 2 ports, got %d", len(ports))
		}
	} else {
		t.Error("expected ports array")
	}
}

func TestAllocate_MainWorktree(t *testing.T) {
	al, _ := testAllocator(t, 2, "")
	alloc, err := al.Allocate("/repo/main", "main", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(alloc.Ports) != 2 {
		t.Errorf("expected 2 ports, got %d", len(alloc.Ports))
	}
	if alloc.Ports[1] != alloc.Ports[0]+1 {
		t.Errorf("expected contiguous ports, got %v", alloc.Ports)
	}
	if alloc.Port != alloc.Ports[0] {
		t.Errorf("expected Port to match Ports[0], got %d vs %d", alloc.Port, alloc.Ports[0])
	}
	if alloc.PrimaryDatabase() != "test_dev" {
		t.Errorf("expected template database 'test_dev', got %s", alloc.PrimaryDatabase())
	}
	if alloc.RedisDB != 0 {
		t.Errorf("expected redis db 0 for main, got %d", alloc.RedisDB)
	}
	if alloc.RedisPrefix != "" {
		t.Errorf("expected empty redis prefix for main, got %s", alloc.RedisPrefix)
	}
}

func TestAllocate_MainWorktreeSkipsOccupiedPorts(t *testing.T) {
	al, reg := testAllocator(t, 2, "")
	// Simulate another allocation holding the base ports
	other := &Allocation{
		Project: "other", Worktree: "/wt/other", WorktreeName: "other",
		Port: 3000, Ports: []int{3000, 3001},
	}
	_ = reg.Allocate(other.ToRegistryEntry())

	alloc, err := al.Allocate("/repo/main", "main", true)
	if err != nil {
		t.Fatal(err)
	}
	if alloc.Port == 3000 || alloc.Port == 3001 {
		t.Errorf("expected main to skip occupied base ports, got %d", alloc.Port)
	}
	if alloc.Ports[1] != alloc.Ports[0]+1 {
		t.Errorf("expected contiguous ports, got %v", alloc.Ports)
	}
	if alloc.PrimaryDatabase() != "test_dev" {
		t.Errorf("main should still get template database, got %s", alloc.PrimaryDatabase())
	}
}

func TestReuseExisting_PortCountMismatch(t *testing.T) {
	al, reg := testAllocator(t, 2, "")

	alloc, err := al.Allocate("/tmp/wt-ports-test", "wt-test", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(alloc.Ports) != 2 {
		t.Fatalf("expected 2 ports, got %d", len(alloc.Ports))
	}
	_ = reg.Allocate(alloc.ToRegistryEntry())

	// Now create a new allocator with port_count: 1 (config changed)
	al2, _ := testAllocator(t, 1, "")
	// Point it at the same registry
	al2.Registry = reg

	alloc2, err := al2.Allocate("/tmp/wt-ports-test", "wt-test", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(alloc2.Ports) != 1 {
		t.Errorf("expected 1 port after config change, got %d: %v", len(alloc2.Ports), alloc2.Ports)
	}
	if alloc2.Reused {
		t.Error("expected fresh allocation, not reuse")
	}
}

func TestAllocateMain_UsesReservation(t *testing.T) {
	dir := t.TempDir()
	regPath := filepath.Join(dir, "registry.json")
	reg := registry.New(regPath)

	confPath := filepath.Join(dir, "config.json")
	_ = os.WriteFile(confPath, []byte(`{
		"port": {
			"base": 3000,
			"increment": 10,
			"reservations": {"myapp": 4000}
		},
		"redis": {"strategy": "prefixed", "url": "redis://localhost:6379"}
	}`), 0o644)
	uc := config.LoadUserConfig(confPath)

	projDir := filepath.Join(dir, "project")
	_ = os.MkdirAll(projDir, 0o755)
	_ = os.WriteFile(filepath.Join(projDir, ".treeline.yml"), []byte("project: myapp\n"), 0o644)
	pc := config.LoadProjectConfig(projDir)

	al := New(uc, pc, reg)
	alloc, err := al.Allocate("/repo/main", "main", true)
	if err != nil {
		t.Fatal(err)
	}
	if alloc.Port != 4000 {
		t.Errorf("expected reserved port 4000, got %d", alloc.Port)
	}
}

func TestAllocateMain_NoReservation_FallsBack(t *testing.T) {
	dir := t.TempDir()
	regPath := filepath.Join(dir, "registry.json")
	reg := registry.New(regPath)

	confPath := filepath.Join(dir, "config.json")
	_ = os.WriteFile(confPath, []byte(`{
		"port": {
			"base": 3000,
			"increment": 10,
			"reservations": {"other": 4000}
		},
		"redis": {"strategy": "prefixed", "url": "redis://localhost:6379"}
	}`), 0o644)
	uc := config.LoadUserConfig(confPath)

	projDir := filepath.Join(dir, "project")
	_ = os.MkdirAll(projDir, 0o755)
	_ = os.WriteFile(filepath.Join(projDir, ".treeline.yml"), []byte("project: myapp\n"), 0o644)
	pc := config.LoadProjectConfig(projDir)

	al := New(uc, pc, reg)
	alloc, err := al.Allocate("/repo/main", "main", true)
	if err != nil {
		t.Fatal(err)
	}
	if alloc.Port == 4000 {
		t.Error("expected dynamic port, not another project's reservation")
	}
}

func TestAllocateNew_SkipsReservedPorts(t *testing.T) {
	dir := t.TempDir()
	regPath := filepath.Join(dir, "registry.json")
	reg := registry.New(regPath)

	confPath := filepath.Join(dir, "config.json")
	_ = os.WriteFile(confPath, []byte(`{
		"port": {
			"base": 3000,
			"increment": 10,
			"reservations": {"other": 3010}
		},
		"redis": {"strategy": "prefixed", "url": "redis://localhost:6379"}
	}`), 0o644)
	uc := config.LoadUserConfig(confPath)

	projDir := filepath.Join(dir, "project")
	_ = os.MkdirAll(projDir, 0o755)
	_ = os.WriteFile(filepath.Join(projDir, ".treeline.yml"), []byte("project: myapp\n"), 0o644)
	pc := config.LoadProjectConfig(projDir)

	al := New(uc, pc, reg)
	alloc, err := al.Allocate("/repo/wt", "wt", false)
	if err != nil {
		t.Fatal(err)
	}
	if alloc.Port == 3010 {
		t.Error("worktree should skip reserved port 3010")
	}
}

func TestReservation_WithMultiplePorts(t *testing.T) {
	dir := t.TempDir()
	regPath := filepath.Join(dir, "registry.json")
	reg := registry.New(regPath)

	confPath := filepath.Join(dir, "config.json")
	_ = os.WriteFile(confPath, []byte(`{
		"port": {
			"base": 3000,
			"increment": 10,
			"reservations": {"myapp": 5000}
		},
		"redis": {"strategy": "prefixed", "url": "redis://localhost:6379"}
	}`), 0o644)
	uc := config.LoadUserConfig(confPath)

	projDir := filepath.Join(dir, "project")
	_ = os.MkdirAll(projDir, 0o755)
	_ = os.WriteFile(filepath.Join(projDir, ".treeline.yml"), []byte("project: myapp\nport_count: 2\n"), 0o644)
	pc := config.LoadProjectConfig(projDir)

	al := New(uc, pc, reg)
	alloc, err := al.Allocate("/repo/main", "main", true)
	if err != nil {
		t.Fatal(err)
	}
	if alloc.Port != 5000 {
		t.Errorf("expected reserved port 5000, got %d", alloc.Port)
	}
	if len(alloc.Ports) != 2 || alloc.Ports[1] != 5001 {
		t.Errorf("expected [5000, 5001], got %v", alloc.Ports)
	}
}

func TestBranchReservation_MatchesWorktree(t *testing.T) {
	dir := t.TempDir()
	reg := registry.New(filepath.Join(dir, "registry.json"))

	confPath := filepath.Join(dir, "config.json")
	_ = os.WriteFile(confPath, []byte(`{
		"port": {
			"base": 3000,
			"increment": 10,
			"reservations": {"myapp/staging": 6100}
		},
		"redis": {"strategy": "prefixed", "url": "redis://localhost:6379"}
	}`), 0o644)
	uc := config.LoadUserConfig(confPath)

	projDir := filepath.Join(dir, "project")
	_ = os.MkdirAll(projDir, 0o755)
	_ = os.WriteFile(filepath.Join(projDir, ".treeline.yml"), []byte("project: myapp\n"), 0o644)
	pc := config.LoadProjectConfig(projDir)

	al := New(uc, pc, reg)
	alloc, err := al.Allocate("/wt/staging", "staging", false, "staging")
	if err != nil {
		t.Fatal(err)
	}
	if alloc.Port != 6100 {
		t.Errorf("expected branch-reserved port 6100, got %d", alloc.Port)
	}
}

func TestBranchReservation_PriorityOverProject(t *testing.T) {
	dir := t.TempDir()
	reg := registry.New(filepath.Join(dir, "registry.json"))

	confPath := filepath.Join(dir, "config.json")
	_ = os.WriteFile(confPath, []byte(`{
		"port": {
			"base": 3000,
			"increment": 10,
			"reservations": {"myapp": 4000, "myapp/main": 4500}
		},
		"redis": {"strategy": "prefixed", "url": "redis://localhost:6379"}
	}`), 0o644)
	uc := config.LoadUserConfig(confPath)

	projDir := filepath.Join(dir, "project")
	_ = os.MkdirAll(projDir, 0o755)
	_ = os.WriteFile(filepath.Join(projDir, ".treeline.yml"), []byte("project: myapp\n"), 0o644)
	pc := config.LoadProjectConfig(projDir)

	al := New(uc, pc, reg)
	alloc, err := al.Allocate("/repo/main", "main", true, "main")
	if err != nil {
		t.Fatal(err)
	}
	if alloc.Port != 4500 {
		t.Errorf("expected branch-specific 4500 to take priority, got %d", alloc.Port)
	}
}

func TestProjectReservation_DoesNotMatchWorktree(t *testing.T) {
	dir := t.TempDir()
	reg := registry.New(filepath.Join(dir, "registry.json"))

	confPath := filepath.Join(dir, "config.json")
	_ = os.WriteFile(confPath, []byte(`{
		"port": {
			"base": 3000,
			"increment": 10,
			"reservations": {"myapp": 4000}
		},
		"redis": {"strategy": "prefixed", "url": "redis://localhost:6379"}
	}`), 0o644)
	uc := config.LoadUserConfig(confPath)

	projDir := filepath.Join(dir, "project")
	_ = os.MkdirAll(projDir, 0o755)
	_ = os.WriteFile(filepath.Join(projDir, ".treeline.yml"), []byte("project: myapp\n"), 0o644)
	pc := config.LoadProjectConfig(projDir)

	al := New(uc, pc, reg)
	alloc, err := al.Allocate("/wt/feature-x", "feature-x", false, "feature-x")
	if err != nil {
		t.Fatal(err)
	}
	if alloc.Port == 4000 {
		t.Error("project-only reservation should not match a worktree allocation")
	}
}

func TestReuseExisting_ReservationMismatch(t *testing.T) {
	dir := t.TempDir()
	reg := registry.New(filepath.Join(dir, "registry.json"))

	confPath := filepath.Join(dir, "config.json")
	_ = os.WriteFile(confPath, []byte(`{
		"port": {"base": 3000, "increment": 10},
		"redis": {"strategy": "prefixed", "url": "redis://localhost:6379"}
	}`), 0o644)
	uc := config.LoadUserConfig(confPath)

	projDir := filepath.Join(dir, "project")
	_ = os.MkdirAll(projDir, 0o755)
	_ = os.WriteFile(filepath.Join(projDir, ".treeline.yml"), []byte("project: myapp\n"), 0o644)
	pc := config.LoadProjectConfig(projDir)

	al := New(uc, pc, reg)

	// First allocation: dynamic port
	alloc1, _ := al.Allocate("/repo/main", "main", true)
	_ = reg.Allocate(alloc1.ToRegistryEntry())
	if alloc1.Port == 4000 {
		t.Fatal("unexpected port 4000 before reservation")
	}

	// Add a reservation and create a new allocator
	_ = os.WriteFile(confPath, []byte(`{
		"port": {"base": 3000, "increment": 10, "reservations": {"myapp": 4000}},
		"redis": {"strategy": "prefixed", "url": "redis://localhost:6379"}
	}`), 0o644)
	uc2 := config.LoadUserConfig(confPath)
	al2 := New(uc2, pc, reg)

	// Second allocation should NOT reuse — reservation mismatch
	alloc2, _ := al2.Allocate("/repo/main", "main", true, "main")
	if alloc2.Reused {
		t.Error("expected fresh allocation after adding reservation, got reuse")
	}
	if alloc2.Port != 4000 {
		t.Errorf("expected reserved port 4000, got %d", alloc2.Port)
	}
}

func TestReuseExisting_PortConflictWithOtherReservation(t *testing.T) {
	dir := t.TempDir()
	reg := registry.New(filepath.Join(dir, "registry.json"))

	// Set up: worktree dynamically got port 3010
	_ = reg.Allocate(registry.Allocation{
		"project":  "other",
		"worktree": "/wt/branch-a",
		"port":     float64(3010),
		"ports":    []any{float64(3010)},
	})

	// Now a DIFFERENT project reserves 3010
	confPath := filepath.Join(dir, "config.json")
	_ = os.WriteFile(confPath, []byte(`{
		"port": {"base": 3000, "increment": 10, "reservations": {"reserved-app": 3010}},
		"redis": {"strategy": "prefixed", "url": "redis://localhost:6379"}
	}`), 0o644)
	uc := config.LoadUserConfig(confPath)

	projDir := filepath.Join(dir, "project")
	_ = os.MkdirAll(projDir, 0o755)
	_ = os.WriteFile(filepath.Join(projDir, ".treeline.yml"), []byte("project: other\n"), 0o644)
	pc := config.LoadProjectConfig(projDir)

	al := New(uc, pc, reg)
	alloc, _ := al.Allocate("/wt/branch-a", "branch-a", false)
	if alloc.Reused {
		t.Error("expected fresh allocation — current port 3010 is reserved by another project")
	}
	if alloc.Port == 3010 {
		t.Error("new allocation should not use port 3010 (reserved by reserved-app)")
	}
}

func TestReservedPorts_CoversFullBlock(t *testing.T) {
	dir := t.TempDir()
	confPath := filepath.Join(dir, "config.json")
	_ = os.WriteFile(confPath, []byte(`{
		"port": {
			"base": 3000,
			"increment": 3,
			"reservations": {"a": 5000, "b": 6000}
		}
	}`), 0o644)
	uc := config.LoadUserConfig(confPath)

	reserved := uc.ReservedPorts()
	for _, base := range []int{5000, 6000} {
		for i := range 3 {
			if !reserved[base+i] {
				t.Errorf("expected port %d to be reserved", base+i)
			}
		}
	}
	if reserved[5003] {
		t.Error("port 5003 should not be reserved")
	}
}

func TestToInterpolationMap_Baseline(t *testing.T) {
	alloc := &Allocation{
		Port:         3010,
		Ports:        []int{3010, 3011},
		Databases:    []string{"mydb_branch"},
		WorktreeName: "branch",
		Branch:       "feature/router-url",
	}
	m := alloc.ToInterpolationMap()
	if m["port"] != 3010 {
		t.Errorf("expected port=3010, got %v", m["port"])
	}
	if m["database"] != "mydb_branch" {
		t.Errorf("expected database=mydb_branch, got %v", m["database"])
	}
	if m["worktree_name"] != "branch" {
		t.Errorf("expected worktree_name=branch, got %v", m["worktree_name"])
	}
	if m["branch"] != "feature/router-url" {
		t.Errorf("expected branch=feature/router-url, got %v", m["branch"])
	}
	if m["port_1"] != 3010 {
		t.Errorf("expected port_1=3010, got %v", m["port_1"])
	}
	if m["port_2"] != 3011 {
		t.Errorf("expected port_2=3011, got %v", m["port_2"])
	}
}

func TestToInterpolationMap_RedisDB(t *testing.T) {
	alloc := &Allocation{
		Port: 3010, Ports: []int{3010},
		RedisDB: 5,
	}
	m := alloc.ToInterpolationMap()
	if m["redis_db"] != 5 {
		t.Errorf("expected redis_db=5, got %v", m["redis_db"])
	}
	if _, ok := m["redis_prefix"]; ok {
		t.Error("expected no redis_prefix when RedisDB > 0")
	}
}

func TestToInterpolationMap_RedisPrefix(t *testing.T) {
	alloc := &Allocation{
		Port: 3010, Ports: []int{3010},
		RedisPrefix: "myapp:branch",
	}
	m := alloc.ToInterpolationMap()
	if m["redis_prefix"] != "myapp:branch" {
		t.Errorf("expected redis_prefix=myapp:branch, got %v", m["redis_prefix"])
	}
	if _, ok := m["redis_db"]; ok {
		t.Error("expected no redis_db when RedisDB == 0")
	}
}

func TestBuildRedisURL_WithDB(t *testing.T) {
	al, _ := testAllocator(t, 1, "")

	alloc := &Allocation{
		Port: 3010, Ports: []int{3010},
		RedisDB: 3,
	}
	url := al.BuildRedisURL(alloc)
	if url != "redis://localhost:6379/3" {
		t.Errorf("expected redis://localhost:6379/3, got %s", url)
	}
}

func TestBuildRedisURL_WithoutDB(t *testing.T) {
	al, _ := testAllocator(t, 1, "")

	alloc := &Allocation{
		Port: 3010, Ports: []int{3010},
		RedisPrefix: "myapp:x",
	}
	url := al.BuildRedisURL(alloc)
	if url != "redis://localhost:6379" {
		t.Errorf("expected redis://localhost:6379, got %s", url)
	}
}

func TestBuildRedisURL_TrailingSlash(t *testing.T) {
	dir := t.TempDir()
	regPath := filepath.Join(dir, "registry.json")
	reg := registry.New(regPath)

	confPath := filepath.Join(dir, "config.json")
	_ = os.WriteFile(confPath, []byte(`{"port":{"base":3000,"increment":10},"redis":{"url":"redis://localhost:6379/"}}`), 0o644)
	uc := config.LoadUserConfig(confPath)

	projDir := filepath.Join(dir, "project")
	_ = os.MkdirAll(projDir, 0o755)
	_ = os.WriteFile(filepath.Join(projDir, ".treeline.yml"), []byte("project: test\n"), 0o644)
	pc := config.LoadProjectConfig(projDir)

	al := New(uc, pc, reg)
	alloc := &Allocation{Port: 3010, Ports: []int{3010}, RedisDB: 2}
	url := al.BuildRedisURL(alloc)
	if url != "redis://localhost:6379/2" {
		t.Errorf("expected trailing slash trimmed, got %s", url)
	}
}

func TestIsPortFree(t *testing.T) {
	if !IsPortFree(49999) {
		t.Skip("port 49999 is in use, skipping")
	}
}

func TestCheckPortsListening_NothingRunning(t *testing.T) {
	if CheckPortsListening([]int{49998, 49999}) {
		t.Skip("unexpected listener on test ports")
	}
}

func TestReuseExisting_PortConflict(t *testing.T) {
	dir := t.TempDir()
	regPath := filepath.Join(dir, "registry.json")

	regData := `{"version":1,"allocations":[{"project":"test","worktree":"/tmp/test-wt","worktree_name":"test-wt","port":49990,"ports":[49990],"database":"","database_adapter":"postgresql"}]}`
	_ = os.WriteFile(regPath, []byte(regData), 0o644)
	reg := registry.New(regPath)

	confPath := filepath.Join(dir, "config.json")
	_ = os.WriteFile(confPath, []byte(`{"port":{"base":49980,"increment":10}}`), 0o644)
	uc := config.LoadUserConfig(confPath)

	projDir := filepath.Join(dir, "project")
	_ = os.MkdirAll(projDir, 0o755)
	_ = os.WriteFile(filepath.Join(projDir, ".treeline.yml"), []byte("project: test\n"), 0o644)
	pc := config.LoadProjectConfig(projDir)

	al := New(uc, pc, reg)

	ln, err := net.Listen("tcp", "127.0.0.1:49990")
	if err != nil {
		t.Skip("cannot bind test port 49990")
	}
	defer func() { _ = ln.Close() }()

	alloc, err := al.Allocate("/tmp/test-wt", "test-wt", false)
	if err != nil {
		t.Fatalf("Allocate failed: %v", err)
	}
	if alloc.Port == 49990 {
		t.Errorf("expected re-allocation away from occupied port 49990, got %d", alloc.Port)
	}
	if alloc.Reused {
		t.Error("expected Reused=false after port conflict")
	}
}

// reusePortHeldAllocator builds an allocator whose registry already holds an
// allocation for /tmp/test-wt on port 49990, with base configured elsewhere so
// a fresh block lands away from 49990.
func reusePortHeldAllocator(t *testing.T) *Allocator {
	t.Helper()
	dir := t.TempDir()
	regPath := filepath.Join(dir, "registry.json")
	regData := `{"version":1,"allocations":[{"project":"test","worktree":"/tmp/test-wt","worktree_name":"test-wt","port":49990,"ports":[49990],"database":"","database_adapter":"postgresql"}]}`
	_ = os.WriteFile(regPath, []byte(regData), 0o644)
	reg := registry.New(regPath)

	confPath := filepath.Join(dir, "config.json")
	_ = os.WriteFile(confPath, []byte(`{"port":{"base":49980,"increment":10}}`), 0o644)
	uc := config.LoadUserConfig(confPath)

	projDir := filepath.Join(dir, "project")
	_ = os.MkdirAll(projDir, 0o755)
	_ = os.WriteFile(filepath.Join(projDir, ".treeline.yml"), []byte("project: test\n"), 0o644)
	pc := config.LoadProjectConfig(projDir)

	return New(uc, pc, reg)
}

// TestReuseExisting_OwnServerRunning: when the allocated port is busy but the
// worktree's own supervisor is live, that's the steady state (its dev server is
// running) — reuse must keep the same ports rather than rewrite the allocation.
func TestReuseExisting_OwnServerRunning(t *testing.T) {
	al := reusePortHeldAllocator(t)
	al.SupervisorLive = func(string) bool { return true }

	ln, err := net.Listen("tcp", "127.0.0.1:49990")
	if err != nil {
		t.Skip("cannot bind test port 49990")
	}
	defer func() { _ = ln.Close() }()

	alloc, err := al.Allocate("/tmp/test-wt", "test-wt", false)
	if err != nil {
		t.Fatalf("Allocate failed: %v", err)
	}
	if !alloc.Reused {
		t.Error("expected Reused=true when the worktree's own server holds the port")
	}
	if alloc.Port != 49990 {
		t.Errorf("expected reuse of port 49990, got %d", alloc.Port)
	}
}

// TestReuseExisting_ForeignSquatter: an allocated port busy with no live
// supervisor for this worktree is a genuine conflict — reallocate.
func TestReuseExisting_ForeignSquatter(t *testing.T) {
	al := reusePortHeldAllocator(t)
	al.SupervisorLive = func(string) bool { return false }

	ln, err := net.Listen("tcp", "127.0.0.1:49990")
	if err != nil {
		t.Skip("cannot bind test port 49990")
	}
	defer func() { _ = ln.Close() }()

	alloc, err := al.Allocate("/tmp/test-wt", "test-wt", false)
	if err != nil {
		t.Fatalf("Allocate failed: %v", err)
	}
	if alloc.Reused {
		t.Error("expected Reused=false when a foreign process squats the port")
	}
	if alloc.Port == 49990 {
		t.Errorf("expected re-allocation away from squatted port 49990, got %d", alloc.Port)
	}
}

func TestBrowserBlockedPorts_NotAllocated(t *testing.T) {
	for _, port := range []int{6000, 6665, 6666, 6667} {
		if !browserBlockedPorts[port] {
			t.Errorf("expected port %d in blocked set", port)
		}
	}

	for _, port := range []int{4100, 9000} {
		if browserBlockedPorts[port] {
			t.Errorf("port %d should not be in blocked set", port)
		}
	}
}

func TestIsCommonDevPort(t *testing.T) {
	for _, port := range []int{3000, 4000, 5000, 5173, 8000, 8080} {
		if !IsCommonDevPort(port) {
			t.Errorf("expected %d to be a common dev port", port)
		}
	}
	for _, port := range []int{4100, 4200, 9000, 3010, 3020} {
		if IsCommonDevPort(port) && port != 4200 {
			t.Errorf("expected %d to NOT be a common dev port", port)
		}
	}
}

func TestAllocator_SkipsCommonDevPorts(t *testing.T) {
	dir := t.TempDir()
	regPath := filepath.Join(dir, "registry.json")
	reg := registry.New(regPath)

	confPath := filepath.Join(dir, "config.json")
	_ = os.WriteFile(confPath, []byte(`{"port":{"base":3000,"increment":10}}`), 0o644)
	uc := config.LoadUserConfig(confPath)

	projDir := filepath.Join(dir, "project")
	_ = os.MkdirAll(projDir, 0o755)
	_ = os.WriteFile(filepath.Join(projDir, ".treeline.yml"), []byte("project: test\n"), 0o644)
	pc := config.LoadProjectConfig(projDir)

	al := New(uc, pc, reg)

	alloc, err := al.Allocate("/repo/main", "main", true)
	if err != nil {
		t.Fatal(err)
	}

	if IsCommonDevPort(alloc.Port) {
		t.Errorf("main worktree allocated common dev port %d — should have skipped it", alloc.Port)
	}
}

func TestAllocator_SkipsCommonDevPorts_Worktree(t *testing.T) {
	dir := t.TempDir()
	regPath := filepath.Join(dir, "registry.json")
	reg := registry.New(regPath)

	confPath := filepath.Join(dir, "config.json")
	_ = os.WriteFile(confPath, []byte(`{"port":{"base":4990,"increment":10}}`), 0o644)
	uc := config.LoadUserConfig(confPath)

	projDir := filepath.Join(dir, "project")
	_ = os.MkdirAll(projDir, 0o755)
	_ = os.WriteFile(filepath.Join(projDir, ".treeline.yml"), []byte("project: test\n"), 0o644)
	pc := config.LoadProjectConfig(projDir)

	al := New(uc, pc, reg)

	alloc, err := al.Allocate("/repo/wt/feat", "feat", false, "feat")
	if err != nil {
		t.Fatal(err)
	}

	if IsCommonDevPort(alloc.Port) {
		t.Errorf("worktree allocated common dev port %d — should have skipped it", alloc.Port)
	}
}

func TestAllocator_SafeBaseDoesNotSkip(t *testing.T) {
	dir := t.TempDir()
	regPath := filepath.Join(dir, "registry.json")
	reg := registry.New(regPath)

	confPath := filepath.Join(dir, "config.json")
	_ = os.WriteFile(confPath, []byte(`{"port":{"base":4100,"increment":10}}`), 0o644)
	uc := config.LoadUserConfig(confPath)

	projDir := filepath.Join(dir, "project")
	_ = os.MkdirAll(projDir, 0o755)
	_ = os.WriteFile(filepath.Join(projDir, ".treeline.yml"), []byte("project: test\n"), 0o644)
	pc := config.LoadProjectConfig(projDir)

	al := New(uc, pc, reg)

	alloc, err := al.Allocate("/repo/main", "main", true)
	if err != nil {
		t.Fatal(err)
	}

	if alloc.Port != 4100 {
		t.Errorf("expected port 4100 with safe base, got %d", alloc.Port)
	}
}

func TestAllocator_FailsWhenBaseEqualsRouterPort(t *testing.T) {
	dir := t.TempDir()
	regPath := filepath.Join(dir, "registry.json")
	reg := registry.New(regPath)

	confPath := filepath.Join(dir, "config.json")
	_ = os.WriteFile(confPath, []byte(`{"port":{"base":3001},"router":{"port":3001}}`), 0o644)
	uc := config.LoadUserConfig(confPath)

	projDir := filepath.Join(dir, "project")
	_ = os.MkdirAll(projDir, 0o755)
	_ = os.WriteFile(filepath.Join(projDir, ".treeline.yml"), []byte("project: test\n"), 0o644)
	pc := config.LoadProjectConfig(projDir)

	al := New(uc, pc, reg)

	_, err := al.Allocate("/repo/main", "main", true)
	if err == nil {
		t.Fatal("expected error when port.base == router.port")
	}
	if !strings.Contains(err.Error(), "conflicts with router.port") {
		t.Errorf("expected conflict error, got: %v", err)
	}
}

func TestAllocator_DefaultRouterPortConflict(t *testing.T) {
	dir := t.TempDir()
	regPath := filepath.Join(dir, "registry.json")
	reg := registry.New(regPath)

	confPath := filepath.Join(dir, "config.json")
	_ = os.WriteFile(confPath, []byte(`{"port":{"base":3001}}`), 0o644)
	uc := config.LoadUserConfig(confPath)

	projDir := filepath.Join(dir, "project")
	_ = os.MkdirAll(projDir, 0o755)
	_ = os.WriteFile(filepath.Join(projDir, ".treeline.yml"), []byte("project: test\n"), 0o644)
	pc := config.LoadProjectConfig(projDir)

	al := New(uc, pc, reg)

	_, err := al.Allocate("/repo/main", "main", true)
	if err == nil {
		t.Fatal("expected error when port.base equals default router port (3001)")
	}
}

func TestAllocateNew_ZeroPortCount_Errors(t *testing.T) {
	al, _ := testAllocator(t, 0, "")
	// PortsNeeded() defaults to 1 when the key is absent, so set it explicitly.
	al.ProjectConfig.Data["port_count"] = float64(0)

	_, err := al.Allocate("/wt/branch-a", "branch-a", false)
	if err == nil {
		t.Fatal("expected error for port_count 0, got nil (would panic on empty block)")
	}
	if !strings.Contains(err.Error(), "port_count must be at least 1") {
		t.Errorf("expected port_count guard error, got: %v", err)
	}
}

func TestAllocateNew_NegativePortCount_Errors(t *testing.T) {
	al, _ := testAllocator(t, 1, "")
	al.ProjectConfig.Data["port_count"] = float64(-3)

	if _, err := al.Allocate("/wt/branch-a", "branch-a", false); err == nil {
		t.Fatal("expected error for negative port_count, got nil")
	}
}

func TestReservedBase_ConflictsWithRouterPort_Errors(t *testing.T) {
	dir := t.TempDir()
	reg := registry.New(filepath.Join(dir, "registry.json"))

	confPath := filepath.Join(dir, "config.json")
	_ = os.WriteFile(confPath, []byte(`{
		"port": {"base": 3000, "increment": 10, "reservations": {"myapp/staging": 3001}},
		"router": {"port": 3001},
		"redis": {"strategy": "prefixed", "url": "redis://localhost:6379"}
	}`), 0o644)
	uc := config.LoadUserConfig(confPath)

	projDir := filepath.Join(dir, "project")
	_ = os.MkdirAll(projDir, 0o755)
	_ = os.WriteFile(filepath.Join(projDir, ".treeline.yml"), []byte("project: myapp\n"), 0o644)
	pc := config.LoadProjectConfig(projDir)

	al := New(uc, pc, reg)
	_, err := al.Allocate("/wt/staging", "staging", false, "staging")
	if err == nil {
		t.Fatal("expected error for reserved base colliding with router port")
	}
	if !strings.Contains(err.Error(), "router.port") {
		t.Errorf("expected router.port conflict error, got: %v", err)
	}
}

func TestReservedBase_ConflictsWithBrowserBlockedPort_Errors(t *testing.T) {
	dir := t.TempDir()
	reg := registry.New(filepath.Join(dir, "registry.json"))

	confPath := filepath.Join(dir, "config.json")
	// 6000 is on the WHATWG bad-port list.
	_ = os.WriteFile(confPath, []byte(`{
		"port": {"base": 3000, "increment": 10, "reservations": {"myapp/staging": 6000}},
		"redis": {"strategy": "prefixed", "url": "redis://localhost:6379"}
	}`), 0o644)
	uc := config.LoadUserConfig(confPath)

	projDir := filepath.Join(dir, "project")
	_ = os.MkdirAll(projDir, 0o755)
	_ = os.WriteFile(filepath.Join(projDir, ".treeline.yml"), []byte("project: myapp\n"), 0o644)
	pc := config.LoadProjectConfig(projDir)

	al := New(uc, pc, reg)
	_, err := al.Allocate("/wt/staging", "staging", false, "staging")
	if err == nil {
		t.Fatal("expected error for browser-blocked reserved base")
	}
	if !strings.Contains(err.Error(), "browser-blocked") {
		t.Errorf("expected browser-blocked error, got: %v", err)
	}
}

// TestAllocate_Concurrent exercises the transactional allocation path: many
// goroutines allocate against one shared registry file at once. It asserts zero
// duplicate ports and zero duplicate Redis DBs across the results — the Redis
// check is the real regression guard, since the old read→choose→write picked
// DBs from a stale unlocked snapshot and collided silently. Run under -race.
func TestAllocate_Concurrent(t *testing.T) {
	dir := t.TempDir()
	reg := registry.New(filepath.Join(dir, "registry.json"))

	confPath := filepath.Join(dir, "config.json")
	// High port base avoids common services; "database" Redis strategy is the
	// path where collisions were silent.
	_ = os.WriteFile(confPath, []byte(`{
		"port": {"base": 40000, "increment": 10},
		"redis": {"strategy": "database", "databases": 128, "url": "redis://localhost:6379"}
	}`), 0o644)
	uc := config.LoadUserConfig(confPath)

	projDir := filepath.Join(dir, "project")
	_ = os.MkdirAll(projDir, 0o755)
	_ = os.WriteFile(filepath.Join(projDir, ".treeline.yml"),
		[]byte("project: myapp\ndatabase:\n  adapter: postgresql\n  template: t\n  pattern: \"{template}_{worktree}\"\n"), 0o644)
	pc := config.LoadProjectConfig(projDir)

	al := New(uc, pc, reg)

	const n = 40
	type result struct {
		ports []int
		db    int
		err   error
	}
	results := make([]result, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			name := fmt.Sprintf("b%d", i)
			alloc, err := al.Allocate("/wt/"+name, name, false)
			if err != nil {
				results[i] = result{err: err}
				return
			}
			results[i] = result{ports: alloc.Ports, db: alloc.RedisDB}
		}(i)
	}
	wg.Wait()

	seenPort := make(map[int]int)
	seenDB := make(map[int]int)
	for i, r := range results {
		if r.err != nil {
			t.Fatalf("goroutine %d: %v", i, r.err)
		}
		for _, p := range r.ports {
			if prev, ok := seenPort[p]; ok {
				t.Errorf("duplicate port %d in goroutines %d and %d", p, prev, i)
			}
			seenPort[p] = i
		}
		if r.db <= 0 {
			t.Errorf("goroutine %d: expected a positive Redis DB, got %d", i, r.db)
			continue
		}
		if prev, ok := seenDB[r.db]; ok {
			t.Errorf("duplicate redis_db %d in goroutines %d and %d", r.db, prev, i)
		}
		seenDB[r.db] = i
	}
}

// TestAllocateMain_Concurrent exercises the main-worktree allocation path, which
// used to select ports from an unlocked snapshot and persist separately in the
// setup layer — a read→choose→write race two concurrent main-repo setups could
// lose. It allocates many distinct main worktrees (each its own project) against
// one shared registry and asserts no two end up with the same port. Run under
// -race.
func TestAllocateMain_Concurrent(t *testing.T) {
	dir := t.TempDir()
	reg := registry.New(filepath.Join(dir, "registry.json"))

	confPath := filepath.Join(dir, "config.json")
	_ = os.WriteFile(confPath, []byte(`{
		"port": {"base": 41000, "increment": 10},
		"redis": {"strategy": "prefixed", "url": "redis://localhost:6379"}
	}`), 0o644)
	uc := config.LoadUserConfig(confPath)

	const n = 40
	type result struct {
		ports []int
		err   error
	}
	results := make([]result, n)

	// Each main worktree is its own project with its own allocator, all sharing
	// one registry — the realistic shape of several `gtl setup` runs racing in
	// different main repos at once.
	allocators := make([]*Allocator, n)
	paths := make([]string, n)
	for i := range n {
		projDir := filepath.Join(dir, fmt.Sprintf("proj%d", i))
		_ = os.MkdirAll(projDir, 0o755)
		_ = os.WriteFile(filepath.Join(projDir, ".treeline.yml"),
			[]byte(fmt.Sprintf("project: app%d\ndatabase:\n  adapter: postgresql\n  template: t%d\n  pattern: \"{template}_{worktree}\"\n", i, i)), 0o644)
		allocators[i] = New(uc, config.LoadProjectConfig(projDir), reg)
		paths[i] = fmt.Sprintf("/main/app%d", i)
	}

	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			alloc, err := allocators[i].Allocate(paths[i], fmt.Sprintf("app%d", i), true)
			if err != nil {
				results[i] = result{err: err}
				return
			}
			results[i] = result{ports: alloc.Ports}
		}(i)
	}
	wg.Wait()

	seenPort := make(map[int]int)
	for i, r := range results {
		if r.err != nil {
			t.Fatalf("goroutine %d: %v", i, r.err)
		}
		for _, p := range r.ports {
			if prev, ok := seenPort[p]; ok {
				t.Errorf("duplicate port %d in goroutines %d and %d", p, prev, i)
			}
			seenPort[p] = i
		}
	}

	// Every main allocation must be persisted inside its transaction — that is the
	// invariant that replaced the old separate setup-layer write.
	if got := len(reg.Allocations()); got != n {
		t.Errorf("expected %d persisted allocations, got %d", n, got)
	}
}

// withDatabases sets the allocator's primary database.name and its
// database.extra list, the form testAllocator's yaml fixture can't express.
func withDatabases(t *testing.T, al *Allocator, primary string, extra ...string) {
	t.Helper()
	db, _ := al.ProjectConfig.Data["database"].(map[string]any)
	if db == nil {
		t.Fatal("expected a database config block")
	}
	db["name"] = primary
	list := make([]any, len(extra))
	for i, p := range extra {
		list[i] = p
	}
	db["extra"] = list
}

func TestAllocate_DatabaseList(t *testing.T) {
	al, reg := testAllocator(t, 1, "")
	withDatabases(t, al, "{template}_{worktree}", "{database}_test")

	alloc, err := al.Allocate("/wt/feature-branch", "feature-branch", false)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"test_dev_feature_branch", "test_dev_feature_branch_test"}
	if !slices.Equal(alloc.Databases, want) {
		t.Errorf("expected databases %v, got %v", want, alloc.Databases)
	}

	entry := reg.Find("/wt/feature-branch")
	if entry == nil {
		t.Fatal("expected registry entry")
	}
	// The legacy single field keeps older gtl binaries able to drop the primary.
	if got := registry.GetString(entry, "database"); got != want[0] {
		t.Errorf("expected legacy database field %q, got %q", want[0], got)
	}
	if got := registry.ExtractDatabases(entry); !slices.Equal(got, want) {
		t.Errorf("expected registry databases %v, got %v", want, got)
	}

	// Reuse path must round-trip the list.
	reused, err := al.Allocate("/wt/feature-branch", "feature-branch", false)
	if err != nil {
		t.Fatal(err)
	}
	if !reused.Reused || !slices.Equal(reused.Databases, want) {
		t.Errorf("expected reused allocation to keep databases %v, got %v (reused=%v)", want, reused.Databases, reused.Reused)
	}
}

func TestBuildDatabaseNames_TokensAndSanitize(t *testing.T) {
	al, _ := testAllocator(t, 1, "")
	withDatabases(t, al, "{template}_{worktree}", "{database}--test", "{project}-{worktree}_queue")

	got := al.buildDatabaseNames("feature/x")
	want := []string{"test_dev_feature_x", "test_dev_feature_x_test", "test_feature_x_queue"}
	if !slices.Equal(got, want) {
		t.Errorf("expected %v, got %v", want, got)
	}
}

func TestBuildDatabaseNames_RequiresTemplate(t *testing.T) {
	al, _ := testAllocator(t, 1, "")
	withDatabases(t, al, "{project}_{worktree}", "{database}_test")
	delete(al.ProjectConfig.Data["database"].(map[string]any), "template")

	if names := al.buildDatabaseNames("x"); names != nil {
		t.Errorf("expected no databases without a template, got %v", names)
	}
}

func TestAllocateMain_RendersExtraDatabases(t *testing.T) {
	al, _ := testAllocator(t, 1, "")
	withDatabases(t, al, "{template}_{worktree}", "{database}_test")

	alloc, err := al.Allocate("/wt/main", "main", true)
	if err != nil {
		t.Fatal(err)
	}
	// Main's primary is the template itself; extras render with {database}
	// bound to it so shared env {database_2} tokens still resolve.
	want := []string{"test_dev", "test_dev_test"}
	if !slices.Equal(alloc.Databases, want) {
		t.Errorf("expected %v, got %v", want, alloc.Databases)
	}
}

func TestBuildDatabaseNames_EmptyPrimaryYieldsNoDatabases(t *testing.T) {
	al, _ := testAllocator(t, 1, "")
	withDatabases(t, al, "---", "{database}_test")

	if names := al.buildDatabaseNames("x"); names != nil {
		t.Errorf("expected no databases when the primary sanitizes to empty, got %v", names)
	}
}

func TestAllocateMain_MarksMainWorktreeEntry(t *testing.T) {
	al, reg := testAllocator(t, 1, "")
	if _, err := al.Allocate("/wt/main", "main", true); err != nil {
		t.Fatal(err)
	}
	entry := reg.Find("/wt/main")
	if entry == nil {
		t.Fatal("expected registry entry")
	}
	if entry["main_worktree"] != true {
		t.Errorf("expected main_worktree flag on the main entry, got %v", entry["main_worktree"])
	}
}

// withNamedDatabases sets the allocator's primary database.name and a
// map-form database.extra, whose keys mint {database.extra.<key>}.
func withNamedDatabases(t *testing.T, al *Allocator, primary string, extra map[string]string) {
	t.Helper()
	db, _ := al.ProjectConfig.Data["database"].(map[string]any)
	if db == nil {
		t.Fatal("expected a database config block")
	}
	db["name"] = primary
	named := make(map[string]any, len(extra))
	for k, v := range extra {
		named[k] = v
	}
	db["extra"] = named
}

func TestAllocate_NamedDatabaseExtras(t *testing.T) {
	al, reg := testAllocator(t, 1, "")
	withNamedDatabases(t, al, "{template}_{worktree}", map[string]string{
		"test":      "{database.name}_test",
		"analytics": "{database}_analytics",
	})

	alloc, err := al.Allocate("/wt/feature-branch", "feature-branch", false)
	if err != nil {
		t.Fatal(err)
	}
	// Sorted by key after the primary: YAML map order is not preserved, so
	// the registry array's order has to come from the keys themselves.
	want := []string{
		"test_dev_feature_branch",
		"test_dev_feature_branch_analytics",
		"test_dev_feature_branch_test",
	}
	if !slices.Equal(alloc.Databases, want) {
		t.Errorf("expected databases %v, got %v", want, alloc.Databases)
	}
	if got := alloc.ExtraKeys; !slices.Equal(got, []string{"analytics", "test"}) {
		t.Errorf("expected extra keys [analytics test], got %v", got)
	}

	entry := reg.Find("/wt/feature-branch")
	if entry == nil {
		t.Fatal("expected registry entry")
	}
	// Legacy fields stay authoritative for older binaries sharing the registry.
	if got := registry.GetString(entry, "database"); got != want[0] {
		t.Errorf("expected legacy database field %q, got %q", want[0], got)
	}
	if got := registry.ExtractDatabases(entry); !slices.Equal(got, want) {
		t.Errorf("expected registry databases %v, got %v", want, got)
	}
	named := registry.ExtractExtraDatabases(entry)
	if named["test"] != want[2] || named["analytics"] != want[1] {
		t.Errorf("expected named extras to match the array, got %v", named)
	}

	reused, err := al.Allocate("/wt/feature-branch", "feature-branch", false)
	if err != nil {
		t.Fatal(err)
	}
	if !reused.Reused || !slices.Equal(reused.ExtraKeys, []string{"analytics", "test"}) {
		t.Errorf("expected the reuse path to round-trip the extra keys, got %v (reused=%v)", reused.ExtraKeys, reused.Reused)
	}
	if got := reused.ToInterpolationMap()["database_extra"]; got == nil {
		t.Error("expected a reused allocation to still resolve {database.extra.<key>}")
	}
}

func TestAllocate_ListFormExtrasStayUnnamed(t *testing.T) {
	al, reg := testAllocator(t, 1, "")
	withDatabases(t, al, "{template}_{worktree}", "{database}_test")

	alloc, err := al.Allocate("/wt/feature-branch", "feature-branch", false)
	if err != nil {
		t.Fatal(err)
	}
	if alloc.ExtraKeys != nil {
		t.Errorf("expected no extra keys for a positional list, got %v", alloc.ExtraKeys)
	}
	if entry := reg.Find("/wt/feature-branch"); entry["database_extra"] != nil {
		t.Errorf("expected no database_extra in the registry for a positional list, got %v", entry["database_extra"])
	}
}

func freshAllocatorFixture(t *testing.T) (*Allocator, *registry.Registry, string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	al, reg := testAllocator(t, 1, "")
	configPath := filepath.Join(t.TempDir(), "config.json")
	// Reserved branch ports avoid probing or binding any host TCP sockets.
	if err := os.WriteFile(configPath, []byte(`{"port":{"base":4000,"increment":10,"reservations":{"test/fresh":4100}},"redis":{"strategy":"database","databases":16,"url":"redis://localhost:6379"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	al.UserConfig = config.LoadUserConfig(configPath)
	root, err := registry.CanonicalLifecycleTarget(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target, err := registry.CaptureReleaseTarget(root)
	if err != nil {
		t.Fatal(err)
	}
	locks, err := registry.AcquireLifecycleLocks(context.Background(), []string{root})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = locks.Close() })
	al.FreshTarget, al.FreshLocks = &target, locks
	al.SupervisorLive = func(string) bool { t.Fatal("fresh allocation probed a legacy supervisor"); return false }
	return al, reg, root
}

func TestFreshAllocationPersistsResourcesAndNeverStartedAtomically(t *testing.T) {
	al, reg, root := freshAllocatorFixture(t)
	if err := reg.Allocate(registry.Allocation{"worktree": filepath.Join(root, "other"), "port": 4200, "redis_db": 1}); err != nil {
		t.Fatal(err)
	}
	alloc, err := al.Allocate(root, "fresh", false, "fresh")
	if err != nil {
		t.Fatal(err)
	}
	if alloc.Port != 4100 || alloc.RedisDB != 2 || alloc.Reused {
		t.Fatalf("allocation=%+v", alloc)
	}
	retained, err := reg.FindForRelease(root)
	if err != nil {
		t.Fatal(err)
	}
	binding, err := registry.AllocationRuntimeBinding(retained)
	if err != nil || binding.Kind != "never_started" || registry.GetString(retained, "allocation_generation") == "" {
		t.Fatal("fresh enrollment missing", err)
	}
	if got := registry.ExtractPorts(retained); !slices.Equal(got, alloc.Ports) {
		t.Fatal("computed allocation differs from retained resources")
	}
	before, _ := os.ReadFile(reg.Path)
	if _, err := al.Allocate(root, "fresh", false, "fresh"); err == nil {
		t.Fatal("fresh context silently reused existing allocation")
	}
	after, _ := os.ReadFile(reg.Path)
	if string(before) != string(after) {
		t.Fatal("refused fresh reuse changed registry")
	}
}

func TestFreshAllocationUpgradesLegacyAndPreservesSiblingResources(t *testing.T) {
	for _, version := range []int{2, 3} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			al, reg, root := freshAllocatorFixture(t)
			sibling := filepath.Join(root, "other")
			legacy := registry.Allocation{"worktree": sibling, "port": 4200, "redis_db": 1, "database": "retained_database"}
			if version == 3 {
				legacy["allocation_generation"] = uuid.NewString()
			}
			before, err := json.Marshal(legacy)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(registry.RegistryData{Version: version, Allocations: []registry.Allocation{legacy}})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(reg.Path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			allocation, err := al.Allocate(root, "fresh", false, "fresh")
			if err != nil || allocation.Port != 4100 || allocation.RedisDB != 2 || allocation.Reused {
				t.Fatalf("fresh allocation failed or reused legacy resources: %+v: %v", allocation, err)
			}
			snapshot, err := reg.SnapshotStrict()
			if err != nil || snapshot.Version != 4 || len(snapshot.Allocations) != 2 {
				t.Fatalf("legacy store not upgraded: %+v: %v", snapshot, err)
			}
			fresh, err := reg.FindForRelease(root)
			if err != nil {
				t.Fatal(err)
			}
			binding, err := registry.AllocationRuntimeBinding(fresh)
			if err != nil || binding.Kind != "never_started" {
				t.Fatalf("fresh ownership missing: %+v: %v", binding, err)
			}
			retained, err := reg.FindForRelease(sibling)
			if err != nil {
				t.Fatal(err)
			}
			binding, err = registry.AllocationRuntimeBinding(retained)
			if err != nil || binding.Kind != "unknown" || registry.GetString(retained, "allocation_generation") == "" {
				t.Fatalf("legacy runtime adopted: %+v: %v", retained, err)
			}
			delete(retained, "runtime_binding")
			if version == 2 {
				delete(retained, "allocation_generation")
			}
			after, err := json.Marshal(retained)
			if err != nil || string(before) != string(after) {
				t.Fatalf("legacy allocation changed: before=%s after=%s: %v", before, after, err)
			}
		})
	}
}

func TestFreshAllocationRefusesExistingAndConflictingResources(t *testing.T) {
	for _, fixture := range []string{"existing", "reserved_port", "missing_lock", "main", "dry_run", "mismatched_target"} {
		t.Run(fixture, func(t *testing.T) {
			al, reg, root := freshAllocatorFixture(t)
			main := false
			switch fixture {
			case "existing":
				if err := reg.Allocate(registry.Allocation{"worktree": root, "port": 4100}); err != nil {
					t.Fatal(err)
				}
			case "reserved_port":
				if err := reg.Allocate(registry.Allocation{"worktree": filepath.Join(root, "other"), "port": 4100}); err != nil {
					t.Fatal(err)
				}
			case "missing_lock":
				al.FreshLocks = nil
			case "main":
				main = true
			case "dry_run":
				al.DryRun = true
			case "mismatched_target":
				root = filepath.Join(root, "other")
			}
			before, _ := os.ReadFile(reg.Path)
			if _, err := al.Allocate(root, "fresh", main, "fresh"); err == nil {
				t.Fatal("invalid fresh enrollment accepted")
			}
			after, _ := os.ReadFile(reg.Path)
			if string(before) != string(after) {
				t.Fatal("refusal changed registry")
			}
		})
	}
}

func TestOrdinaryAllocationCannotInventFreshRuntimeOwnership(t *testing.T) {
	al, reg, root := freshAllocatorFixture(t)
	al.FreshTarget, al.FreshLocks = nil, nil
	if _, err := al.Allocate(root, "fresh", false, "fresh"); err != nil {
		t.Fatal(err)
	}
	retained, err := reg.FindForRelease(root)
	if err != nil {
		t.Fatal(err)
	}
	binding, err := registry.AllocationRuntimeBinding(retained)
	if err != nil || binding.Kind != "unknown" {
		t.Fatal("ordinary setup invented freshness", err)
	}
}

func TestFreshAllocationPrefixedRedisCanPrepareRelease(t *testing.T) {
	al, reg, root := freshAllocatorFixture(t)
	al.UserConfig.Data["redis"].(map[string]any)["strategy"] = "prefixed"
	alloc, err := al.Allocate(root, "fresh", false, "fresh")
	if err != nil {
		t.Fatal(err)
	}
	if value, present := alloc.ToRegistryEntry()["redis_db"]; !present || value != nil {
		t.Fatal("fixture did not exercise the allocator's null Redis DB shape")
	}
	retained, err := reg.FindForRelease(root)
	if err != nil {
		t.Fatal(err)
	}
	binding, err := registry.AllocationRuntimeBinding(retained)
	if err != nil {
		t.Fatal(err)
	}
	op, _, err := reg.PrepareRelease(registry.ReleaseRequest{
		OperationID: uuid.NewString(), Target: *al.FreshTarget,
		Allocation:     registry.AllocationRef{Kind: "allocated", Generation: registry.GetString(retained, "allocation_generation")},
		RuntimeBinding: &binding, HooksDigest: strings.Repeat("0", 64),
	})
	if err != nil || op.Snapshot == nil || op.Snapshot.RedisDB != nil {
		t.Fatalf("prefixed cleanup snapshot=%+v error=%v", op.Snapshot, err)
	}
}

func TestReuseOnlyAllocationRefusesReplacement(t *testing.T) {
	for _, variant := range []string{"unchanged", "busy", "ports", "project", "database", "missing"} {
		t.Run(variant, func(t *testing.T) {
			al, reg, root := freshAllocatorFixture(t)
			al.PortFree = func(int) bool { return true }
			if _, err := al.Allocate(root, "fresh", false, "fresh"); err != nil {
				t.Fatal(err)
			}
			al.FreshTarget, al.FreshLocks, al.ReuseOnly = nil, nil, true
			switch variant {
			case "busy":
				al.PortFree = func(int) bool { return false }
			case "ports":
				al.ProjectConfig.Data["port_count"] = 2
			case "project":
				al.ProjectConfig.Data["project"] = "different"
			case "database":
				al.ProjectConfig.Data["database"] = map[string]any{"adapter": "sqlite", "template": "fixture.db", "name": "clone"}
			case "missing":
				root = filepath.Join(root, "missing")
			}
			before, err := os.ReadFile(reg.Path)
			if err != nil {
				t.Fatal(err)
			}
			got, err := al.Allocate(root, "fresh", false, "fresh")
			if variant == "unchanged" {
				if err != nil || got == nil || !got.Reused {
					t.Fatal("retained allocation refused", err)
				}
			} else if err == nil {
				t.Fatal("reuse-only replaced resources")
			}
			after, err := os.ReadFile(reg.Path)
			if err != nil || string(before) != string(after) {
				t.Fatal("reuse-only changed registry", err)
			}
		})
	}
}

func TestManagedDevPostgreSQLAllocationRetainsBinding(t *testing.T) {
	for _, main := range []bool{false, true} {
		t.Run(fmt.Sprint(main), func(t *testing.T) {
			key := "host_migration_qa/feature"
			if main {
				key = "host_migration_qa"
			}
			al, reg := managedDevAllocator(t, key)
			root := al.ProjectConfig.ProjectRoot
			body := "project: host_migration_qa\ndatabase: {adapter: postgresql, template: treeline_dev_host_migration_qa_template, name: '{template}_{worktree}', host: 127.0.0.1, port: 5432, user: qa}\n"
			if err := os.WriteFile(filepath.Join(root, config.ProjectConfigFile), []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			first, err := al.Allocate(root, filepath.Base(root), main, "feature")
			if err != nil {
				t.Fatal(err)
			}
			want := "treeline_dev_host_migration_qa_template_fixture"
			if main {
				want = "treeline_dev_host_migration_qa_template"
			}
			if first.DatabaseAdapter != "postgresql" || !slices.Equal(first.Databases, []string{want}) {
				t.Fatalf("allocation: %#v", first)
			}
			second, err := al.Allocate(root, filepath.Base(root), main, "feature")
			if err != nil || !second.Reused || !slices.Equal(second.Databases, first.Databases) {
				t.Fatalf("reuse: %#v %v", second, err)
			}
			before, err := os.ReadFile(reg.Path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, config.ProjectConfigFile), []byte(strings.Replace(body, "127.0.0.1", "remote.invalid", 1)), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := al.Allocate(root, filepath.Base(root), main, "feature"); err == nil {
				t.Fatal("remote config admitted")
			}
			after, err := os.ReadFile(reg.Path)
			if err != nil || !slices.Equal(before, after) {
				t.Fatal("refusal mutated registry", err)
			}
		})
	}
}
