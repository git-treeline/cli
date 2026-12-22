package setup

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/git-treeline/cli/internal/config"
)

// workerCapFixture is an allocated worktree whose env file is .env, with
// the given env: template lines and user config value for the cap.
func workerCapFixture(t *testing.T, envTemplate string) (worktree, envPath string, uc *config.UserConfig) {
	t.Helper()
	root := t.TempDir()
	worktree = filepath.Join(root, "wt")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	RegistryPath = filepath.Join(root, "registry.json")
	t.Cleanup(func() { RegistryPath = "" })
	if err := os.WriteFile(RegistryPath, []byte(`{"version":1,"allocations":[{"worktree":"`+worktree+`","project":"app","port":4300,"ports":[4300]}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, ".treeline.yml"), []byte("project: app\nenv_file: .env\nenv:\n  PORT: '{port}'\n"+envTemplate), 0o644); err != nil {
		t.Fatal(err)
	}
	return worktree, filepath.Join(worktree, ".env"), config.LoadUserConfig(filepath.Join(root, "config.json"))
}

func readEnv(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestParallelWorkers_WrittenAsManagedKey(t *testing.T) {
	worktree, envPath, uc := workerCapFixture(t, "")
	uc.Set("test.parallel_workers", float64(6))
	vars, err := SyncRuntimeEnv(worktree, uc)
	if err != nil {
		t.Fatal(err)
	}
	if vars[ParallelWorkersKey] != "6" || !strings.Contains(readEnv(t, envPath), `PARALLEL_WORKERS="6"`) {
		t.Fatalf("vars %v, env %q", vars, readEnv(t, envPath))
	}
	if !ParallelWorkersManaged(worktree, config.LoadProjectConfig(worktree)) {
		t.Fatal("gtl's own line not reported as managed")
	}

	// A new value replaces the managed line; off removes it.
	uc.Set("test.parallel_workers", float64(3))
	if _, err := SyncRuntimeEnv(worktree, uc); err != nil {
		t.Fatal(err)
	}
	if got := readEnv(t, envPath); !strings.Contains(got, `PARALLEL_WORKERS="3"`) || strings.Contains(got, `"6"`) {
		t.Fatalf("env %q", got)
	}
	uc.Set("test.parallel_workers", "off")
	vars, err = SyncRuntimeEnv(worktree, uc)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := vars[ParallelWorkersKey]; ok || strings.Contains(readEnv(t, envPath), "PARALLEL_WORKERS") {
		t.Fatalf("off left the key: vars %v, env %q", vars, readEnv(t, envPath))
	}
}

func TestParallelWorkers_AutoDefault(t *testing.T) {
	worktree, envPath, uc := workerCapFixture(t, "")
	want, source := uc.ParallelWorkers()
	if source != "auto" || want < 2 {
		t.Fatalf("default = %d (%s)", want, source)
	}
	if _, err := SyncRuntimeEnv(worktree, uc); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readEnv(t, envPath), "PARALLEL_WORKERS=") {
		t.Fatalf("auto default not written: %q", readEnv(t, envPath))
	}
}

func TestParallelWorkers_RepoTemplateWins(t *testing.T) {
	worktree, envPath, uc := workerCapFixture(t, "  PARALLEL_WORKERS: '1'\n")
	uc.Set("test.parallel_workers", float64(6))
	vars, err := SyncRuntimeEnv(worktree, uc)
	if err != nil {
		t.Fatal(err)
	}
	if vars[ParallelWorkersKey] != "1" || !strings.Contains(readEnv(t, envPath), `PARALLEL_WORKERS="1"`) {
		t.Fatalf("vars %v, env %q", vars, readEnv(t, envPath))
	}
}

func TestParallelWorkers_HandWrittenLineWins(t *testing.T) {
	for _, line := range []string{"PARALLEL_WORKERS=8", `PARALLEL_WORKERS="4"`, "export PARALLEL_WORKERS=8"} {
		t.Run(line, func(t *testing.T) {
			worktree, envPath, uc := workerCapFixture(t, "")
			uc.Set("test.parallel_workers", float64(4))
			if err := os.WriteFile(envPath, []byte("OTHER=x\n"+line+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				vars, err := SyncRuntimeEnv(worktree, uc)
				if err != nil {
					t.Fatal(err)
				}
				if _, ok := vars[ParallelWorkersKey]; ok {
					t.Fatalf("machine cap shadows the worktree's own line: %v", vars)
				}
				if got := readEnv(t, envPath); strings.Count(got, "PARALLEL_WORKERS") != 1 || !strings.Contains(got, line+"\n") {
					t.Fatalf("hand-written line changed: %q", got)
				}
			}
			if ParallelWorkersManaged(worktree, config.LoadProjectConfig(worktree)) {
				t.Fatal("hand-written line reported as managed")
			}
		})
	}
}

func TestParallelWorkers_SetupWritesCapButKeepsSeededLine(t *testing.T) {
	worktree, envPath, uc := workerCapFixture(t, "")
	uc.Set("test.parallel_workers", float64(5))
	s := &Setup{WorktreePath: worktree, MainRepo: worktree, ProjectConfig: config.LoadProjectConfig(worktree), UserConfig: uc, Log: io.Discard}
	if err := s.writeEnvFile(map[string]string{"PORT": "4300"}); err != nil {
		t.Fatal(err)
	}
	if got := readEnv(t, envPath); !strings.Contains(got, `PARALLEL_WORKERS="5"`) {
		t.Fatalf("setup did not write the cap: %q", got)
	}

	// A worktree seeded from a main checkout whose env file sets the key
	// keeps that value: gtl did not write it.
	main, _, _ := workerCapFixture(t, "")
	if err := os.WriteFile(filepath.Join(main, ".env"), []byte("PARALLEL_WORKERS=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fresh := filepath.Join(t.TempDir(), "fresh")
	if err := os.MkdirAll(fresh, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fresh, ".treeline.yml"), []byte("project: app\nenv_file: .env\nenv:\n  PORT: '{port}'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s = &Setup{WorktreePath: fresh, MainRepo: main, ProjectConfig: config.LoadProjectConfig(fresh), UserConfig: uc, Log: io.Discard}
	if err := s.writeEnvFile(map[string]string{"PORT": "4302"}); err != nil {
		t.Fatal(err)
	}
	if got := readEnv(t, filepath.Join(fresh, ".env")); !strings.Contains(got, "PARALLEL_WORKERS=1\n") || strings.Contains(got, `"5"`) {
		t.Fatalf("seeded line not kept: %q", got)
	}
}
