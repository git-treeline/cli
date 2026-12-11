package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStatusReadOnlyReturnsRawAllocationWithoutStateChanges(t *testing.T) {
	f := newIntrospectionFixture(t, "project: fixture\n", false)
	if err := os.MkdirAll(filepath.Join(f.state, "probes"), 0o700); err != nil {
		t.Fatal(err)
	}
	registryJSON := `{"version":4,"allocations":[{"worktree":"` + f.work + `","project":"recorded","branch":"feature","ports":[0],"allocation_generation":"bfbf7a9c-f5df-4e33-9fd0-f0d0ca5b26d0","runtime_binding":{"kind":"never_started"},"host_metadata":"preserve-verbatim"}]}`
	writeIntrospectionFile(t, filepath.Join(f.state, "registry.json"), registryJSON)
	writeIntrospectionFile(t, filepath.Join(f.state, "config.json"), `{"router":{"port":43210},"sentinel":"preserve-verbatim"}`)
	writeIntrospectionFile(t, filepath.Join(f.state, "probes", "999999.pgids"), "sentinel process metadata\n")
	git := "#!/bin/sh\nif [ \"$1 $2 $3\" = \"rev-parse --abbrev-ref HEAD\" ]; then\n  printf observed-branch\nelif [ \"$1 $2 $3\" = \"remote get-url origin\" ]; then\n  printf git@github.com:fixture/repo.git\nelse\n  exit 1\nfi\n"
	if err := os.WriteFile(filepath.Join(f.bin, "git"), []byte(git), 0o700); err != nil {
		t.Fatal(err)
	}

	before := snapshotIntrospection(t, f.base)
	out, stderr, err := runIntrospection(t, f, "status", "--json", "--read-only")
	if err != nil {
		t.Fatalf("status --read-only: %v: %s", err, stderr)
	}
	if stderr != "" {
		t.Fatalf("unexpected stderr: %s", stderr)
	}
	var allocations []map[string]any
	if err := json.Unmarshal([]byte(out), &allocations); err != nil {
		t.Fatalf("invalid JSON %q: %v", out, err)
	}
	if len(allocations) != 1 {
		t.Fatalf("allocations = %s", out)
	}
	allocation := allocations[0]
	if allocation["allocation_generation"] != "bfbf7a9c-f5df-4e33-9fd0-f0d0ca5b26d0" {
		t.Fatalf("allocation_generation lost: %s", out)
	}
	binding, ok := allocation["runtime_binding"].(map[string]any)
	if !ok || binding["kind"] != "never_started" {
		t.Fatalf("runtime_binding lost: %s", out)
	}
	if allocation["host_metadata"] != "preserve-verbatim" {
		t.Fatalf("raw allocation field lost: %s", out)
	}
	if allocation["branch"] != "observed-branch" {
		t.Fatalf("live branch probe missing: %s", out)
	}
	assertIntrospectionUnchanged(t, before, snapshotIntrospection(t, f.base))
}

func TestStatusReadOnlyRequiresJSONBeforeEffects(t *testing.T) {
	f := newIntrospectionFixture(t, "", false)
	before := snapshotIntrospection(t, f.base)
	out, stderr, err := runIntrospection(t, f, "status", "--read-only")
	if err == nil {
		t.Fatalf("accepted --read-only without --json: %s %s", out, stderr)
	}
	if !strings.Contains(stderr, "--read-only requires status") {
		t.Fatalf("unexpected error: %s", stderr)
	}
	assertIntrospectionUnchanged(t, before, snapshotIntrospection(t, f.base))
}

// Schema 2 predates enrollment, so status reads its rows as legacy allocations
// rather than refusing the store or trusting fields no gtl wrote at that schema.
func TestStatusReadOnlyReadsEarlyRuntimeBindingsAsLegacy(t *testing.T) {
	f := newIntrospectionFixture(t, "project: fixture\n", false)
	other := filepath.Join(f.base, "other")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(f.state, 0o700); err != nil {
		t.Fatal(err)
	}
	registryJSON := fmt.Sprintf(`{"version":2,"allocations":[`+
		`{"allocation_generation":"3f0c9a52-6d1e-4b8a-9f27-1c5e8d4a7b30","runtime_binding":{"kind":"never_started"},"worktree":%q,"worktree_name":"work","project":"fixture","branch":"feature","port":3010,"ports":[3010],"database":"fixture_work","databases":["fixture_work"],"database_adapter":"postgresql","redis_db":1,"allocated_at":"2026-12-08T00:00:00Z"},`+
		`{"allocation_generation":"8a41d7e6-2b95-4c03-a6f8-5e9d1b2c7f44","runtime_binding":{"kind":"supervisor","generation":"c2e7b5a9-4f18-4d6c-8b3e-9a0f6d2e1c57"},"worktree":%q,"worktree_name":"other","project":"fixture","branch":"other","port":3020,"ports":[3020],"database":"fixture_other","databases":["fixture_other"],"database_adapter":"postgresql","redis_db":2,"allocated_at":"2026-12-08T00:00:00Z"}`+
		`]}`, f.work, other)
	registryPath := filepath.Join(f.state, "registry.json")
	writeIntrospectionFile(t, registryPath, registryJSON)

	before := snapshotIntrospection(t, f.base)
	out, stderr, err := runIntrospection(t, f, "status", "--json", "--read-only")
	if err != nil {
		t.Fatalf("status --read-only: %v: %s", err, stderr)
	}
	var allocations []map[string]any
	if err := json.Unmarshal([]byte(out), &allocations); err != nil {
		t.Fatalf("invalid JSON %q: %v", out, err)
	}
	if len(allocations) != 2 {
		t.Fatalf("allocations = %s", out)
	}
	for i, port := range []float64{3010, 3020} {
		allocation := allocations[i]
		if _, present := allocation["allocation_generation"]; present {
			t.Fatalf("early generation surfaced: %s", out)
		}
		if _, present := allocation["runtime_binding"]; present {
			t.Fatalf("early runtime binding surfaced: %s", out)
		}
		if allocation["port"] != port {
			t.Fatalf("allocation resources lost: %s", out)
		}
	}
	if raw, _ := os.ReadFile(registryPath); string(raw) != registryJSON {
		t.Fatal("read-only status rewrote the registry")
	}
	assertIntrospectionUnchanged(t, before, snapshotIntrospection(t, f.base))
}
