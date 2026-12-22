package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/git-treeline/cli/internal/config"
	"github.com/git-treeline/cli/internal/registry"
	"github.com/git-treeline/cli/internal/setup"
)

func workerCapWorktree(t *testing.T, envTemplate string) (string, *config.UserConfig) {
	t.Helper()
	releaseSafetyEnvironment(t)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, config.ProjectConfigFile), []byte("project: app\nenv_file: .env\nenv:\n  PORT: '{port}'\n"+envTemplate), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := registry.New("").Allocate(registry.Allocation{"worktree": dir, "project": "app", "port": float64(4300), "ports": []any{float64(4300)}}); err != nil {
		t.Fatal(err)
	}
	uc := config.LoadUserConfig("")
	return dir, uc
}

func envJSONFor(t *testing.T, dir string) (vars map[string]string, managed []string) {
	t.Helper()
	t.Chdir(dir)
	prevJSON, prevTmpl := envJSON, envTemplate
	envJSON, envTemplate = true, false
	t.Cleanup(func() { envJSON, envTemplate = prevJSON, prevTmpl })
	out := captureStdout(t, func() {
		if err := envShowCmd.RunE(envShowCmd, nil); err != nil {
			t.Fatal(err)
		}
	})
	var payload struct {
		Vars    map[string]string `json:"vars"`
		Managed []string          `json:"treeline_managed"`
	}
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("%v: %q", err, out)
	}
	return payload.Vars, payload.Managed
}

func TestEnvJSON_ReportsWorkerCapAsManagedOnlyWhenGtlWroteIt(t *testing.T) {
	dir, uc := workerCapWorktree(t, "")
	uc.Set("test.parallel_workers", float64(3))
	if _, err := setup.SyncRuntimeEnv(dir, uc); err != nil {
		t.Fatal(err)
	}
	vars, managed := envJSONFor(t, dir)
	if vars["PARALLEL_WORKERS"] != "3" || !slices.Contains(managed, "PARALLEL_WORKERS") {
		t.Fatalf("vars %v managed %v", vars, managed)
	}

	// A hand-written line is reported in vars but is not Treeline's.
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("PORT=\"4300\"\nPARALLEL_WORKERS=8\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	vars, managed = envJSONFor(t, dir)
	if vars["PARALLEL_WORKERS"] != "8" || slices.Contains(managed, "PARALLEL_WORKERS") {
		t.Fatalf("vars %v managed %v", vars, managed)
	}
}

func TestParallelWorkersDisplay(t *testing.T) {
	uc := config.LoadUserConfig(filepath.Join(t.TempDir(), "config.json"))
	if got := parallelWorkersDisplay(uc); !strings.HasSuffix(got, "(auto)") {
		t.Fatalf("default display %q", got)
	}
	uc.Set("test.parallel_workers", float64(6))
	if got := parallelWorkersDisplay(uc); got != "6 (set)" {
		t.Fatalf("display %q", got)
	}
	uc.Set("test.parallel_workers", "off")
	if got := parallelWorkersDisplay(uc); got != "off" {
		t.Fatalf("display %q", got)
	}
}

func TestDoctorTestWorkers_Sources(t *testing.T) {
	dir, uc := workerCapWorktree(t, "")
	uc.Set("test.parallel_workers", float64(3))
	pc := config.LoadProjectConfig(dir)
	if out := captureStdout(t, func() { doctorTestWorkers(dir, pc, uc) }); !strings.Contains(out, "3 (set)") || !strings.Contains(out, "machine setting") {
		t.Fatalf("machine source: %q", out)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("PARALLEL_WORKERS=8\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out := captureStdout(t, func() { doctorTestWorkers(dir, pc, uc) }); !strings.Contains(out, "8 (worktree env file)") {
		t.Fatalf("worktree source: %q", out)
	}
	repo, uc := workerCapWorktree(t, "  PARALLEL_WORKERS: '1'\n")
	if out := captureStdout(t, func() { doctorTestWorkers(repo, config.LoadProjectConfig(repo), uc) }); !strings.Contains(out, "1 (project .treeline.yml env)") {
		t.Fatalf("project source: %q", out)
	}
}
