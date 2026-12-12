//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
)

// runGtlStdout returns stdout alone, so JSON can be decoded while stderr
// carries the refusal line.
func runGtlStdout(t *testing.T, bin, dir string, env []string, args ...string) ([]byte, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stderr = os.Stderr
	return cmd.Output()
}

type adoptOutput struct {
	Schema         int    `json:"schema"`
	Outcome        string `json:"outcome"`
	Reason         string `json:"reason"`
	RuntimeBinding *struct {
		Kind     string `json:"kind"`
		Evidence struct {
			ObservedAt      string `json:"observed_at"`
			WorktreePresent bool   `json:"worktree_present"`
			Checks          []struct {
				Check  string `json:"check"`
				Target string `json:"target"`
				Result string `json:"result"`
			} `json:"checks"`
		} `json:"evidence"`
	} `json:"runtime_binding"`
}

func adopt(t *testing.T, gtl, repo string, env []string) (adoptOutput, error) {
	t.Helper()
	out, err := runGtlStdout(t, gtl, repo, env, "adopt", repo, "--json")
	var result adoptOutput
	if decodeErr := json.Unmarshal(out, &result); decodeErr != nil || result.Schema != 1 {
		t.Fatalf("adopt --json output: %v\n%s", decodeErr, out)
	}
	return result, err
}

// TestAdoptLegacyAllocation drives the built binary: an allocation made by
// plain setup has no recorded runtime, so the checked release refuses it until
// adoption records what was observed.
func TestAdoptLegacyAllocation(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available — skipping e2e adopt test")
	}
	gtl := filepath.Join(t.TempDir(), "gtl")
	build := exec.Command("go", "build", "-o", gtl, "github.com/git-treeline/cli")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building gtl binary failed: %v\n%s", err, out)
	}
	gtlHome := t.TempDir()
	env := gtlEnv(gtlHome, t.TempDir())
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	gitInit(t, repo, env)
	if err := os.WriteFile(filepath.Join(repo, ".treeline.yml"), []byte("project: e2eadopt\nport_count: 1\nenv_file: .env.local\nenv:\n  PORT: \"{port}\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runGtl(t, gtl, repo, env, "setup"); err != nil {
		t.Fatalf("gtl setup failed: %v\n%s", err, out)
	}
	port := allocPort(t, findAllocation(t, gtl, repo, env))
	schema := func() int {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(gtlHome, "registry.json"))
		var data struct {
			Version int `json:"version"`
		}
		if err != nil || json.Unmarshal(raw, &data) != nil {
			t.Fatalf("reading registry schema: %v", err)
		}
		return data.Version
	}
	if v := schema(); v != 4 {
		t.Fatalf("setup wrote schema %d", v)
	}
	if port <= 0 {
		t.Fatal("setup did not allocate a port")
	}
	if out, err := runGtlStdout(t, gtl, repo, env, "release", "inspect", repo, "--operation-id", uuid.NewString()); err == nil || len(out) != 0 {
		t.Fatalf("legacy allocation inspected: %v\n%s", err, out)
	}

	// A listener on the allocated port refuses adoption and writes nothing.
	listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatalf("binding allocated port: %v", err)
	}
	refused, err := adopt(t, gtl, repo, env)
	_ = listener.Close()
	if err == nil || refused.Outcome != "refused" || refused.Reason != "port_listening" || refused.RuntimeBinding != nil {
		t.Fatalf("adoption with a listener: %+v %v", refused, err)
	}

	if v := schema(); v != 4 {
		t.Fatalf("refused adoption changed schema to %d", v)
	}
	adopted, err := adopt(t, gtl, repo, env)
	if err != nil || adopted.Outcome != "adopted" || adopted.RuntimeBinding == nil || adopted.RuntimeBinding.Kind != "adopted_quiescent" || !adopted.RuntimeBinding.Evidence.WorktreePresent {
		t.Fatalf("adoption: %+v %v", adopted, err)
	}
	checked := map[string]bool{}
	for _, check := range adopted.RuntimeBinding.Evidence.Checks {
		checked[check.Check] = true
	}
	for _, want := range []string{"supervisor_socket", "legacy_supervisor_socket", "supervisor_pid", "tcp_port", "server_pid"} {
		if !checked[want] {
			t.Fatalf("evidence lacks %s: %+v", want, adopted.RuntimeBinding.Evidence.Checks)
		}
	}
	if v := schema(); v != 5 {
		t.Fatalf("adoption wrote schema %d, want 5", v)
	}
	again, err := adopt(t, gtl, repo, env)
	if err != nil || again.Outcome != "unchanged" || again.RuntimeBinding.Evidence.ObservedAt != adopted.RuntimeBinding.Evidence.ObservedAt {
		t.Fatalf("repeat adoption: %+v %v", again, err)
	}

	out, err := runGtlStdout(t, gtl, repo, env, "status", "--json")
	if err != nil {
		t.Fatalf("status --json: %v", err)
	}
	var entries []map[string]any
	if err := json.Unmarshal(out, &entries); err != nil {
		t.Fatal(err)
	}
	binding, _ := findByPath(entries, repo)["runtime_binding"].(map[string]any)
	if binding["kind"] != "adopted_quiescent" || binding["evidence"] == nil {
		t.Fatalf("status does not show the adoption: %v", binding)
	}

	out, err = runGtlStdout(t, gtl, repo, env, "release", "inspect", repo, "--operation-id", uuid.NewString())
	var request struct {
		RuntimeBinding struct {
			Kind string `json:"kind"`
		} `json:"runtime_binding"`
	}
	if err != nil || json.Unmarshal(out, &request) != nil || request.RuntimeBinding.Kind != "adopted_quiescent" {
		t.Fatalf("adopted allocation not inspectable: %v\n%s", err, out)
	}

	// Plain release now takes the checked path and retires the allocation.
	if out, err := runGtl(t, gtl, repo, env, "release", "--force"); err != nil {
		t.Fatalf("release of adopted allocation: %v\n%s", err, out)
	}
	if findAllocation(t, gtl, repo, env) != nil {
		t.Fatal("adopted allocation not released")
	}
	raw, err := os.ReadFile(filepath.Join(gtlHome, "registry.json"))
	if err != nil {
		t.Fatal(err)
	}
	var stored struct {
		ReleaseOperations []struct {
			RuntimeBinding struct {
				Kind string `json:"kind"`
			} `json:"runtime_binding"`
			Phases []struct {
				State string `json:"state"`
			} `json:"phases"`
		} `json:"release_operations"`
	}
	if err := json.Unmarshal(raw, &stored); err != nil || len(stored.ReleaseOperations) != 1 || stored.ReleaseOperations[0].RuntimeBinding.Kind != "adopted_quiescent" {
		t.Fatalf("release did not take the checked path: %v\n%s", err, raw)
	}
	for _, phase := range stored.ReleaseOperations[0].Phases {
		if phase.State != "completed" {
			t.Fatalf("checked release incomplete: %s", raw)
		}
	}
}
