package registry

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestReleaseCompletionBindingsAreImmutable(t *testing.T) {
	reg, request := enrolledRequest(t)
	request.Policy.DropDatabases = true
	for _, digest := range []string{"", strings.Repeat("A", 64), strings.Repeat("a", 63), strings.Repeat("g", 64)} {
		invalid := request
		invalid.DatabaseConfigRevision = digest
		before, _ := os.ReadFile(reg.Path)
		if _, _, err := reg.PrepareRelease(invalid); err == nil {
			t.Fatal("invalid database digest accepted")
		}
		after, _ := os.ReadFile(reg.Path)
		if !bytes.Equal(before, after) {
			t.Fatal("rejected request rewrote registry")
		}
	}
	request.DatabaseConfigRevision = strings.Repeat("a", 64)
	if _, _, err := reg.PrepareRelease(request); err != nil {
		t.Fatal(err)
	}
	reopened := New(reg.Path)
	retained := operation(t, reopened, request.OperationID)
	if !sameJSON(retained.ReleaseRequest, request) {
		t.Fatal("bindings lost after restart")
	}
	for _, mutate := range []func(*ReleaseRequest){
		func(r *ReleaseRequest) { r.DatabaseConfigRevision = strings.Repeat("b", 64) },
		func(r *ReleaseRequest) {
			r.RuntimeBinding = &RuntimeBinding{Kind: "supervisor", Generation: uuid.NewString()}
		},
		func(r *ReleaseRequest) { r.RuntimeBinding = nil },
		func(r *ReleaseRequest) { r.Policy.DropDatabases = false },
	} {
		changed := request
		mutate(&changed)
		if _, _, err := reopened.PrepareRelease(changed); err == nil {
			t.Fatal("binding replacement accepted")
		}
	}
	if _, existing, err := reopened.PrepareRelease(request); err != nil || !existing {
		t.Fatalf("exact replay: %v", err)
	}
}

func TestRuntimeLegacyAbsenceNeverGrantsFreshness(t *testing.T) {
	reg, target, legacy := releaseRegistryFixture(t)
	binding, err := AllocationRuntimeBinding(legacy)
	if err != nil || binding.Kind != "unknown" {
		t.Fatal("legacy absence invented freshness", err)
	}
	enrolled, err := reg.EnrollAllocation(target, legacy)
	if err != nil {
		t.Fatal(err)
	}
	binding, err = AllocationRuntimeBinding(enrolled)
	if err != nil || binding.Kind != "unknown" {
		t.Fatal("development enrollment adopted runtime", err)
	}
	request := ReleaseRequest{OperationID: uuid.NewString(), Target: target, Allocation: AllocationRef{Kind: "allocated", Generation: GetString(enrolled, "allocation_generation")}, HooksDigest: strings.Repeat("a", 64), RuntimeBinding: &binding}
	if _, _, err := reg.PrepareRelease(request); err == nil {
		t.Fatal("unknown runtime released")
	}
	request.RuntimeBinding = &RuntimeBinding{Kind: "never_started"}
	if _, _, err := reg.PrepareRelease(request); err == nil {
		t.Fatal("invented fresh request released")
	}
	_, dir := lifecycleFixture(t)
	locks := acquireForTest(t, dir, target.Path)
	if _, err := reg.RegisterRuntime(locks, target, request.Allocation.Generation, binding, uuid.NewString()); err == nil {
		t.Fatal("unknown owner adopted")
	}
	if _, err := reg.EnrollFreshAllocation(locks, target, Allocation{}); err == nil {
		t.Fatal("existing allocation relabeled fresh")
	}
	if err := reg.UpdateField(target.Path, "runtime_binding", "never_started"); err == nil {
		t.Fatal("runtime identity publicly mutable")
	}
	if err := reg.Allocate(Allocation{"worktree": target.Path, "runtime_binding": RuntimeBinding{Kind: "never_started"}}); err != nil {
		t.Fatal(err)
	}
	actual, err := AllocationRuntimeBinding(reg.Find(target.Path))
	if err != nil || actual.Kind != "unknown" {
		t.Fatal("ordinary allocator forged runtime identity", err)
	}
}

func TestRuntimeRegistrationIsLockedExactAndDurable(t *testing.T) {
	reg, request := enrolledRequest(t)
	_, dir := lifecycleFixture(t)
	locks := acquireForTest(t, dir, request.Target.Path)
	fresh := *request.RuntimeBinding
	generation := uuid.NewString()
	if _, err := reg.RegisterRuntime(nil, request.Target, request.Allocation.Generation, fresh, generation); err == nil {
		t.Fatal("unlocked registration accepted")
	}
	if _, err := reg.RegisterRuntime(locks, request.Target, uuid.NewString(), fresh, generation); err == nil {
		t.Fatal("replacement enrollment accepted")
	}
	allocation, err := reg.RegisterRuntime(locks, request.Target, request.Allocation.Generation, fresh, generation)
	if err != nil {
		t.Fatal(err)
	}
	binding, err := AllocationRuntimeBinding(allocation)
	if err != nil || !SameRuntimeBinding(binding, RuntimeBinding{Kind: "supervisor", Generation: generation}) {
		t.Fatal("wrong registration", err)
	}
	reopened := New(reg.Path)
	retained, err := reopened.FindForRelease(request.Target.Path)
	if err != nil {
		t.Fatal(err)
	}
	actual, err := AllocationRuntimeBinding(retained)
	if err != nil || !SameRuntimeBinding(actual, binding) {
		t.Fatal("interrupted start lost binding", err)
	}
	if _, err := reopened.RegisterRuntime(locks, request.Target, request.Allocation.Generation, fresh, uuid.NewString()); err == nil {
		t.Fatal("interrupted start replaced by fresh retry")
	}
	if _, err := reopened.RegisterRuntime(locks, request.Target, request.Allocation.Generation, fresh, generation); err != nil {
		t.Fatal("exact registration observation rejected", err)
	}
	if _, _, err := reopened.PrepareRelease(request); err == nil {
		t.Fatal("stale runtime release accepted")
	}
	request.RuntimeBinding = &binding
	if _, _, err := reopened.PrepareRelease(request); err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.RegisterRuntime(locks, request.Target, request.Allocation.Generation, binding, uuid.NewString()); err == nil {
		t.Fatal("release reservation bypassed")
	}
	if err := locks.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.RegisterRuntime(locks, request.Target, request.Allocation.Generation, binding, generation); err == nil {
		t.Fatal("closed lifecycle lock accepted")
	}
}

func TestSchemaThreeHistoryReadOnlyWithoutInventedBindings(t *testing.T) {
	reg, request := enrolledRequest(t)
	if _, _, err := reg.PrepareRelease(request); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(reg.Path)
	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatal(err)
	}
	data["version"] = 3
	delete(data["allocations"].([]any)[0].(map[string]any), "runtime_binding")
	delete(data["release_operations"].([]any)[0].(map[string]any), "runtime_binding")
	raw, _ = json.Marshal(data)
	if err := os.WriteFile(reg.Path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	historical, err := reg.GetRelease(request.OperationID)
	if err != nil || historical == nil || historical.RuntimeBinding != nil {
		t.Fatal("history unavailable or synthesized", err)
	}
	if _, err := reg.ListReleases(); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.BeginReleasePhase(request.OperationID, PhasePreHook, historical.Revision); err == nil {
		t.Fatal("legacy operation dispatched")
	}
	if _, _, err := reg.PrepareRelease(historical.ReleaseRequest); err == nil {
		t.Fatal("legacy request resumed")
	}
	after, _ := os.ReadFile(reg.Path)
	if !bytes.Equal(raw, after) {
		t.Fatal("legacy query/refusal rewrote evidence")
	}
}

func TestMalformedRuntimeBindingRefuses(t *testing.T) {
	for _, value := range []any{nil, "never_started", map[string]any{}, map[string]any{"kind": "never_started", "generation": ""}, RuntimeBinding{Kind: "never_started", Generation: uuid.NewString()}, RuntimeBinding{Kind: "supervisor"}, map[string]any{"kind": "unknown", "extra": true}} {
		if _, err := AllocationRuntimeBinding(Allocation{"runtime_binding": value}); err == nil {
			t.Fatalf("accepted malformed binding %#v", value)
		}
	}
}

func TestFreshAllocationTxUsesCurrentResourcesAndRefusesAdoption(t *testing.T) {
	root, dir := lifecycleFixture(t)
	target, err := CaptureReleaseTarget(root)
	if err != nil {
		t.Fatal(err)
	}
	locks := acquireForTest(t, dir, root)
	reg := New(filepath.Join(t.TempDir(), "registry.json"))
	if err := reg.Allocate(Allocation{"worktree": filepath.Join(root, "other"), "port": 4100, "redis_db": 2}); err != nil {
		t.Fatal(err)
	}
	calls := 0
	entry, err := reg.EnrollFreshAllocationTx(locks, target, func(used UsedResources) (Allocation, error) {
		calls++
		if !slices.Equal(used.Ports, []int{4100}) || !slices.Equal(used.RedisDbs, []int{2}) {
			t.Fatalf("stale resources: %+v", used)
		}
		return Allocation{"port": 4101, "redis_db": 3}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	binding, err := AllocationRuntimeBinding(entry)
	if err != nil || binding.Kind != "never_started" || GetString(entry, "allocated_at") == "" {
		t.Fatal("fresh allocation missing retained identity", err)
	}
	before, _ := os.ReadFile(reg.Path)
	if _, err := reg.EnrollFreshAllocationTx(locks, target, func(UsedResources) (Allocation, error) { calls++; return Allocation{}, nil }); err == nil || calls != 1 {
		t.Fatal("existing allocation computed or adopted")
	}
	after, _ := os.ReadFile(reg.Path)
	if string(before) != string(after) {
		t.Fatal("refused adoption changed registry")
	}
}

func legacyFreshEnrollmentFixture(t *testing.T, version int) (*Registry, RegistryData) {
	t.Helper()
	reg, request := enrolledRequest(t)
	if err := reg.Allocate(Allocation{"worktree": filepath.Join(t.TempDir(), "sibling"), "ports": []int{4100, 4101}, "redis_db": 2, "databases": []string{"sibling_primary", "sibling_test"}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := reg.PrepareRelease(request); err != nil {
		t.Fatal(err)
	}
	data, err := reg.readReleaseStore()
	if err != nil {
		t.Fatal(err)
	}
	data.Version = version
	data.Edges = []Edge{{A: RepoRef{Repo: "fixture/a", Branch: "main"}, B: RepoRef{Repo: "fixture/b", Branch: "feature"}, CreatedAt: "2026-10-10T00:00:00Z"}}
	for _, allocation := range data.Allocations {
		delete(allocation, "runtime_binding")
		if version < 3 {
			delete(allocation, "allocation_generation")
		}
	}
	if version < 3 {
		data.ReleaseOperations = nil
	} else {
		data.ReleaseOperations[0].RuntimeBinding = nil
	}
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(reg.Path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	return reg, data
}

func TestFreshAllocationTxUpgradesLegacyWithoutAdoptingRuntime(t *testing.T) {
	for _, version := range []int{1, 2, 3} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			reg, before := legacyFreshEnrollmentFixture(t, version)
			raw, _ := os.ReadFile(reg.Path)
			if _, err := reg.SnapshotStrict(); err != nil {
				t.Fatal(err)
			}
			readRaw, _ := os.ReadFile(reg.Path)
			if !bytes.Equal(raw, readRaw) {
				t.Fatal("read migrated legacy registry")
			}
			root, dir := lifecycleFixture(t)
			target, err := CaptureReleaseTarget(root)
			if err != nil {
				t.Fatal(err)
			}
			locks := acquireForTest(t, dir, root)
			entry, err := reg.EnrollFreshAllocationTx(locks, target, func(used UsedResources) (Allocation, error) {
				if !slices.Equal(used.Ports, []int{3010, 4100, 4101}) || !slices.Equal(used.RedisDbs, []int{2}) {
					t.Fatalf("legacy resources lost: %+v", used)
				}
				return Allocation{"port": 4102, "redis_db": 3}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			after, err := reg.readReleaseStore()
			if err != nil || after.Version != 4 || len(after.Allocations) != 3 {
				t.Fatalf("upgrade failed: %+v: %v", after, err)
			}
			if !sameJSON(before.Edges, after.Edges) || !sameJSON(before.ReleaseOperations, after.ReleaseOperations) {
				t.Fatal("upgrade changed edges or release history")
			}
			for i, old := range before.Allocations {
				retained := after.Allocations[i]
				binding, err := AllocationRuntimeBinding(retained)
				if err != nil || binding.Kind != "unknown" || !canonicalUUID(GetString(retained, "allocation_generation")) {
					t.Fatalf("legacy ownership adopted or generation absent: %+v: %v", retained, err)
				}
				delete(retained, "runtime_binding")
				if version < 3 {
					delete(retained, "allocation_generation")
				}
				if !sameJSON(old, retained) {
					t.Fatalf("legacy allocation changed: before=%v after=%v", old, retained)
				}
			}
			binding, err := AllocationRuntimeBinding(entry)
			if err != nil || binding.Kind != "never_started" || !canonicalUUID(GetString(entry, "allocation_generation")) {
				t.Fatalf("fresh allocation not enrolled: %+v: %v", entry, err)
			}
			if version == 3 {
				if _, _, err := reg.PrepareRelease(before.ReleaseOperations[0].ReleaseRequest); err == nil {
					t.Fatal("upgrade made historical release executable")
				}
			}
		})
	}
}

func TestFreshAllocationTxFailureNeverEnrollsOrMigrates(t *testing.T) {
	for _, version := range []int{1, 2, 3, 4} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			root, dir := lifecycleFixture(t)
			target, err := CaptureReleaseTarget(root)
			if err != nil {
				t.Fatal(err)
			}
			locks := acquireForTest(t, dir, root)
			reg := New(filepath.Join(t.TempDir(), "registry.json"))
			if version < 4 {
				reg, _ = legacyFreshEnrollmentFixture(t, version)
			}
			before, _ := os.ReadFile(reg.Path)
			calls := 0
			if _, err := reg.EnrollFreshAllocationTx(locks, target, func(UsedResources) (Allocation, error) {
				calls++
				return nil, fmt.Errorf("injected computation failure")
			}); err == nil || !strings.Contains(err.Error(), "injected computation failure") || calls != 1 {
				t.Fatalf("callback failure not retained: calls=%d err=%v", calls, err)
			}
			after, _ := os.ReadFile(reg.Path)
			if !bytes.Equal(before, after) {
				t.Fatal("failed computation changed store")
			}
		})
	}
}

func TestFreshAllocationTxMalformedLegacyNeverComputesOrWrites(t *testing.T) {
	for _, variant := range []string{"schema2 release history", "schema3 generation", "duplicate target"} {
		t.Run(variant, func(t *testing.T) {
			reg, data := legacyFreshEnrollmentFixture(t, 3)
			switch variant {
			case "schema2 release history":
				data.Version = 2
				for _, allocation := range data.Allocations {
					delete(allocation, "allocation_generation")
				}
			case "schema3 generation":
				data.Allocations[0]["allocation_generation"] = "invalid"
			case "duplicate target":
				data.Allocations[1]["worktree"] = data.Allocations[0]["worktree"]
			}
			before, _ := json.Marshal(data)
			if err := os.WriteFile(reg.Path, before, 0600); err != nil {
				t.Fatal(err)
			}
			root, dir := lifecycleFixture(t)
			target, err := CaptureReleaseTarget(root)
			if err != nil {
				t.Fatal(err)
			}
			locks := acquireForTest(t, dir, root)
			calls := 0
			if _, err := reg.EnrollFreshAllocationTx(locks, target, func(UsedResources) (Allocation, error) {
				calls++
				return Allocation{"port": 4200}, nil
			}); err == nil || calls != 0 {
				t.Fatalf("malformed store admitted: calls=%d err=%v", calls, err)
			}
			after, _ := os.ReadFile(reg.Path)
			if !bytes.Equal(before, after) {
				t.Fatal("malformed store rewritten")
			}
		})
	}
}

func TestCaptureReleaseTargetUsesGitIdentityAndIgnoresRedirection(t *testing.T) {
	_, _ = lifecycleFixture(t)
	main, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	releaseFixtureGit(t, main, "init", "-q")
	releaseFixtureGit(t, main, "commit", "--allow-empty", "-qm", "fixture")
	linked := filepath.Join(t.TempDir(), "linked")
	releaseFixtureGit(t, main, "worktree", "add", "-qb", "linked", linked)
	linked, err = filepath.EvalSymlinks(linked)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), "missing"))
	t.Setenv("GIT_WORK_TREE", t.TempDir())
	target, err := CaptureReleaseTarget(linked)
	if err != nil || target.Path != linked || target.Common == nil || target.Common.Path != filepath.Join(main, ".git") {
		t.Fatalf("identity=%+v err=%v", target, err)
	}
	if err := os.Mkdir(filepath.Join(linked, "nested"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := CaptureReleaseTarget(filepath.Join(linked, "nested")); err == nil {
		t.Fatal("nested path accepted as worktree root")
	}
	if _, err := CaptureReleaseTarget(filepath.Join(linked, "missing")); err == nil {
		t.Fatal("missing target accepted")
	}
}

const (
	earlyAlphaGeneration      = "3f0c9a52-6d1e-4b8a-9f27-1c5e8d4a7b30"
	earlyBetaGeneration       = "8a41d7e6-2b95-4c03-a6f8-5e9d1b2c7f44"
	earlySupervisorGeneration = "c2e7b5a9-4f18-4d6c-8b3e-9a0f6d2e1c57"
)

// earlyBindingRegistry writes a schema-2 store whose allocations carry
// enrollment fields no gtl writes below schema 3.
func earlyBindingRegistry(t *testing.T) (*Registry, []string, []byte) {
	t.Helper()
	alpha, _ := lifecycleFixture(t)
	beta, _ := lifecycleFixture(t)
	reg := New(filepath.Join(t.TempDir(), "registry.json"))
	raw := []byte(fmt.Sprintf(`{"version":2,"allocations":[`+
		`{"allocation_generation":%q,"runtime_binding":{"kind":"never_started"},"worktree":%q,"worktree_name":"alpha","project":"fixture","branch":"alpha","port":3010,"ports":[3010,3011],"port_1":3011,"database":"fixture_alpha","databases":["fixture_alpha"],"database_adapter":"postgresql","database_extra":{},"redis_db":1,"redis_prefix":"fixture:alpha:","allocated_at":"2026-12-08T00:00:00Z"},`+
		`{"allocation_generation":%q,"runtime_binding":{"kind":"supervisor","generation":%q},"worktree":%q,"worktree_name":"beta","project":"fixture","branch":"beta","port":3020,"ports":[3020,3021],"port_1":3021,"database":"fixture_beta","databases":["fixture_beta","fixture_beta_cache"],"database_adapter":"postgresql","database_extra":{"cache":"fixture_beta_cache"},"redis_db":2,"redis_prefix":"fixture:beta:","allocated_at":"2026-12-08T00:00:00Z"}`+
		`]}`, earlyAlphaGeneration, alpha, earlyBetaGeneration, earlySupervisorGeneration, beta))
	if err := os.WriteFile(reg.Path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	return reg, []string{alpha, beta}, raw
}

func assertLegacyAllocation(t *testing.T, a Allocation, ports []int, databases []string) {
	t.Helper()
	for _, key := range []string{"allocation_generation", "runtime_binding"} {
		if _, present := a[key]; present {
			t.Fatalf("early %s surfaced: %v", key, a)
		}
	}
	if binding, err := AllocationRuntimeBinding(a); err != nil || binding.Kind != "unknown" {
		t.Fatalf("early binding trusted: %+v: %v", binding, err)
	}
	if !slices.Equal(ExtractPorts(a), ports) || !slices.Equal(ExtractDatabases(a), databases) {
		t.Fatalf("resources changed: %v", a)
	}
}

func TestEarlyRuntimeBindingsReadAsLegacyAllocations(t *testing.T) {
	reg, worktrees, raw := earlyBindingRegistry(t)
	ports := [][]int{{3010, 3011}, {3020, 3021}}
	databases := [][]string{{"fixture_alpha"}, {"fixture_beta", "fixture_beta_cache"}}
	snapshot, err := reg.SnapshotStrict()
	if err != nil || len(snapshot.Allocations) != 2 {
		t.Fatalf("strict read refused: %+v: %v", snapshot, err)
	}
	preflight, err := reg.ReleasePreflight()
	if err != nil || len(preflight) != 2 {
		t.Fatalf("release preflight refused: %v", err)
	}
	for i, wt := range worktrees {
		found, err := reg.FindForRelease(wt)
		if err != nil || found == nil {
			t.Fatalf("release lookup refused: %v", err)
		}
		for _, a := range []Allocation{snapshot.Allocations[i], preflight[i], found, reg.Find(wt)} {
			assertLegacyAllocation(t, a, ports[i], databases[i])
		}
	}
	after, _ := os.ReadFile(reg.Path)
	if !bytes.Equal(raw, after) {
		t.Fatal("read rewrote the registry")
	}
}

func TestEarlyRuntimeBindingsMigrateOnNextWrite(t *testing.T) {
	reg, _, raw := earlyBindingRegistry(t)
	var original RegistryData
	if err := json.Unmarshal(raw, &original); err != nil {
		t.Fatal(err)
	}
	if err := reg.UpdateField(GetString(original.Allocations[0], "worktree"), "branch", "renamed"); err != nil {
		t.Fatal(err)
	}
	data, err := reg.readReleaseStore()
	if err != nil || data.Version != 3 || len(data.Allocations) != 2 {
		t.Fatalf("ordinary write did not migrate: %+v: %v", data, err)
	}
	for i, a := range data.Allocations {
		old := original.Allocations[i]
		generation := GetString(a, "allocation_generation")
		if !canonicalUUID(generation) || generation == GetString(old, "allocation_generation") {
			t.Fatalf("early generation adopted: %v", a)
		}
		if _, present := a["runtime_binding"]; present {
			t.Fatalf("early binding persisted: %v", a)
		}
		delete(old, "allocation_generation")
		delete(old, "runtime_binding")
		delete(a, "allocation_generation")
		if i == 0 {
			old["branch"] = "renamed"
		}
		if !sameJSON(old, a) {
			t.Fatalf("allocation changed: before=%v after=%v", old, a)
		}
	}

	root, dir := lifecycleFixture(t)
	target, err := CaptureReleaseTarget(root)
	if err != nil {
		t.Fatal(err)
	}
	locks := acquireForTest(t, dir, root)
	if _, err := reg.EnrollFreshAllocationTx(locks, target, func(used UsedResources) (Allocation, error) {
		for _, port := range []int{3010, 3011, 3020, 3021} {
			if !slices.Contains(used.Ports, port) {
				t.Fatalf("legacy port %d lost: %v", port, used.Ports)
			}
		}
		return Allocation{"port": 3030}, nil
	}); err != nil {
		t.Fatal(err)
	}
	data, err = reg.readReleaseStore()
	if err != nil || data.Version != currentVersion || len(data.Allocations) != 3 {
		t.Fatalf("enrollment did not reach current schema: %+v: %v", data, err)
	}
	for _, a := range data.Allocations[:2] {
		if binding, err := AllocationRuntimeBinding(a); err != nil || binding.Kind != "unknown" {
			t.Fatalf("legacy runtime adopted: %v: %v", a, err)
		}
	}
}

// An early never_started claim must not let release skip the supervisor stop:
// release can only bind to the migrated unknown ownership, which it refuses.
func TestEarlyNeverStartedBindingCannotSkipSupervisorStop(t *testing.T) {
	reg, worktrees, _ := earlyBindingRegistry(t)
	target, err := CaptureReleaseTarget(worktrees[0])
	if err != nil {
		t.Fatal(err)
	}
	never := RuntimeBinding{Kind: "never_started"}
	request := ReleaseRequest{OperationID: uuid.NewString(), Target: target, Allocation: AllocationRef{Kind: "allocated", Generation: earlyAlphaGeneration}, HooksDigest: strings.Repeat("0", 64), RuntimeBinding: &never}
	before, _ := os.ReadFile(reg.Path)
	if _, _, err := reg.PrepareRelease(request); err == nil {
		t.Fatal("release bound to an early schema-2 claim")
	}
	if after, _ := os.ReadFile(reg.Path); !bytes.Equal(before, after) {
		t.Fatal("refused release rewrote the registry")
	}
	found, err := reg.FindForRelease(worktrees[0])
	if err != nil {
		t.Fatal(err)
	}
	enrolled, err := reg.EnrollAllocation(target, found)
	if err != nil {
		t.Fatal(err)
	}
	if binding, err := AllocationRuntimeBinding(enrolled); err != nil || binding.Kind != "unknown" {
		t.Fatalf("migrated ownership is not unknown: %v: %v", enrolled, err)
	}
	for _, generation := range []string{earlyAlphaGeneration, GetString(enrolled, "allocation_generation")} {
		for _, binding := range []RuntimeBinding{never, {Kind: "unknown"}} {
			request.OperationID, request.Allocation.Generation, request.RuntimeBinding = uuid.NewString(), generation, &binding
			if _, _, err := reg.PrepareRelease(request); err == nil {
				t.Fatalf("release prepared for %s with %s", generation, binding.Kind)
			}
		}
	}
}

func TestEarlyRuntimeBindingsKeepCorruptStoresRejected(t *testing.T) {
	root, _ := lifecycleFixture(t)
	for name, body := range map[string]string{
		"schema2 release history":  `{"version":2,"allocations":[],"release_operations":[]}`,
		"schema2 duplicate target": fmt.Sprintf(`{"version":2,"allocations":[{"worktree":%q,"runtime_binding":{"kind":"never_started"}},{"worktree":%q}]}`, root, root),
		"schema3 runtime binding":  fmt.Sprintf(`{"version":3,"allocations":[{"worktree":%q,"allocation_generation":%q,"runtime_binding":{"kind":"never_started"}}]}`, root, earlyAlphaGeneration),
		"schema4 missing binding":  fmt.Sprintf(`{"version":4,"allocations":[{"worktree":%q,"allocation_generation":%q}]}`, root, earlyAlphaGeneration),
		"schema4 invalid binding":  fmt.Sprintf(`{"version":4,"allocations":[{"worktree":%q,"allocation_generation":%q,"runtime_binding":{"kind":"adopted"}}]}`, root, earlyAlphaGeneration),
	} {
		t.Run(name, func(t *testing.T) {
			reg := New(filepath.Join(t.TempDir(), "registry.json"))
			if err := os.WriteFile(reg.Path, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := reg.SnapshotStrict(); err == nil {
				t.Fatal("corrupt store read")
			}
			if err := reg.UpdateField(root, "branch", "renamed"); err == nil {
				t.Fatal("corrupt store written")
			}
			if after, _ := os.ReadFile(reg.Path); string(after) != body {
				t.Fatal("corrupt store rewritten")
			}
		})
	}
}

func adoptionFixtureEvidence() AdoptionEvidence {
	return AdoptionEvidence{ObservedAt: "2026-12-01T09:30:00Z", GTLVersion: "test", WorktreePresent: true, Checks: []AdoptionCheck{{Check: "tcp_port", Target: "3010", Result: "free"}}}
}

func TestAdoptLegacyRuntimeRecordsObservationNotFreshness(t *testing.T) {
	reg, target, legacy := releaseRegistryFixture(t)
	_, dir := lifecycleFixture(t)
	evidence := adoptionFixtureEvidence()
	if _, _, err := reg.AdoptLegacyRuntime(nil, target.Path, legacy, evidence); err == nil {
		t.Fatal("unlocked adoption accepted")
	}
	locks := acquireForTest(t, dir, target.Path)
	for name, invalid := range map[string]AdoptionEvidence{
		"no checks":      {ObservedAt: evidence.ObservedAt, GTLVersion: "test"},
		"no version":     {ObservedAt: evidence.ObservedAt, Checks: evidence.Checks},
		"local time":     {ObservedAt: "2026-12-01T10:30:00+01:00", GTLVersion: "test", Checks: evidence.Checks},
		"running result": {ObservedAt: evidence.ObservedAt, GTLVersion: "test", Checks: []AdoptionCheck{{Check: "tcp_port", Target: "3010", Result: "listening"}}},
		"unknown check":  {ObservedAt: evidence.ObservedAt, GTLVersion: "test", Checks: []AdoptionCheck{{Check: "guess", Target: "x", Result: "absent"}}},
		"untargeted":     {ObservedAt: evidence.ObservedAt, GTLVersion: "test", Checks: []AdoptionCheck{{Check: "tcp_port", Result: "free"}}},
	} {
		if _, _, err := reg.AdoptLegacyRuntime(locks, target.Path, legacy, invalid); err == nil {
			t.Fatalf("%s: invalid evidence accepted", name)
		}
	}
	changed := Allocation{}
	for k, v := range legacy {
		changed[k] = v
	}
	changed["port"] = float64(3999)
	if _, _, err := reg.AdoptLegacyRuntime(locks, target.Path, changed, evidence); err == nil {
		t.Fatal("adoption of a changed allocation accepted")
	}
	binding, wrote, err := reg.AdoptLegacyRuntime(locks, target.Path, legacy, evidence)
	if err != nil || !wrote || !SameRuntimeBinding(binding, RuntimeBinding{Kind: "adopted_quiescent", Evidence: evidence}) {
		t.Fatalf("adoption: %+v %v", binding, err)
	}
	reopened := New(reg.Path)
	stored, err := reopened.FindForRelease(target.Path)
	if err != nil {
		t.Fatal(err)
	}
	actual, err := AllocationRuntimeBinding(stored)
	if err != nil || actual.Kind != "adopted_quiescent" || !SameRuntimeBinding(actual, binding) {
		t.Fatalf("stored binding: %+v %v", actual, err)
	}
	before, _ := os.ReadFile(reg.Path)
	again, wrote, err := reopened.AdoptLegacyRuntime(locks, target.Path, stored, adoptionFixtureEvidence())
	after, _ := os.ReadFile(reg.Path)
	if err != nil || wrote || !SameRuntimeBinding(again, binding) || !bytes.Equal(before, after) {
		t.Fatal("repeat adoption rewrote evidence", err)
	}

	request := ReleaseRequest{OperationID: uuid.NewString(), Target: target, Allocation: AllocationRef{Kind: "allocated", Generation: GetString(stored, "allocation_generation")}, HooksDigest: strings.Repeat("a", 64), RuntimeBinding: &RuntimeBinding{Kind: "never_started"}}
	if _, _, err := reopened.PrepareRelease(request); err == nil {
		t.Fatal("adopted allocation released as never_started")
	}
	forged := binding
	forged.Evidence.ObservedAt = "2026-12-02T09:30:00Z"
	request.RuntimeBinding = &forged
	if _, _, err := reopened.PrepareRelease(request); err == nil {
		t.Fatal("release accepted different adoption evidence")
	}
	request.RuntimeBinding = &binding
	if _, _, err := reopened.PrepareRelease(request); err != nil {
		t.Fatal("adopted allocation not releasable", err)
	}
	if _, _, err := reopened.AdoptLegacyRuntime(locks, target.Path, stored, evidence); err == nil {
		t.Fatal("reserved target adopted")
	}
}

func TestAdoptLegacyRuntimeRefusesTrackedOwnership(t *testing.T) {
	reg, request := enrolledRequest(t)
	_, dir := lifecycleFixture(t)
	locks := acquireForTest(t, dir, request.Target.Path)
	if _, err := reg.RegisterRuntime(locks, request.Target, request.Allocation.Generation, *request.RuntimeBinding, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	stored, err := reg.FindForRelease(request.Target.Path)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := reg.AdoptLegacyRuntime(locks, request.Target.Path, stored, adoptionFixtureEvidence()); err == nil {
		t.Fatal("supervisor ownership replaced by adoption")
	}
}

func TestAdoptedBindingValidation(t *testing.T) {
	evidence := adoptionFixtureEvidence()
	if _, err := AllocationRuntimeBinding(Allocation{"runtime_binding": map[string]any{"kind": "adopted_quiescent", "evidence": evidence}}); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]any{
		"never_started with evidence": map[string]any{"kind": "never_started", "evidence": evidence},
		"adopted without evidence":    map[string]any{"kind": "adopted_quiescent"},
		"adopted with generation":     map[string]any{"kind": "adopted_quiescent", "generation": uuid.NewString(), "evidence": evidence},
		"unknown evidence field":      map[string]any{"kind": "adopted_quiescent", "evidence": map[string]any{"observed_at": evidence.ObservedAt, "gtl_version": "test", "worktree_present": true, "checks": evidence.Checks, "extra": 1}},
	} {
		if _, err := AllocationRuntimeBinding(Allocation{"runtime_binding": value}); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
	if raw, _ := json.Marshal(RuntimeBinding{Kind: "never_started"}); string(raw) != `{"kind":"never_started"}` {
		t.Fatalf("existing bindings changed shape: %s", raw)
	}
}

func registryVersion(t *testing.T, path string) int {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var data struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatal(err)
	}
	return data.Version
}

func TestAdoptedBindingIsTheOnlyReasonForSchemaFive(t *testing.T) {
	reg, request := enrolledRequest(t)
	if err := reg.UpdateField(request.Target.Path, "branch", "renamed"); err != nil {
		t.Fatal(err)
	}
	if v := registryVersion(t, reg.Path); v != 4 {
		t.Fatalf("ordinary write moved schema 4 to %d", v)
	}

	adoptReg, target, legacy := releaseRegistryFixture(t)
	_, dir := lifecycleFixture(t)
	locks := acquireForTest(t, dir, target.Path)
	if _, _, err := adoptReg.AdoptLegacyRuntime(locks, target.Path, legacy, adoptionFixtureEvidence()); err != nil {
		t.Fatal(err)
	}
	if v := registryVersion(t, adoptReg.Path); v != 5 {
		t.Fatalf("adoption wrote schema %d", v)
	}
	reopened := New(adoptReg.Path)
	if _, err := reopened.SnapshotStrict(); err != nil {
		t.Fatal("schema 5 not readable", err)
	}
	if len(reopened.Allocations()) != 1 {
		t.Fatal("schema 5 allocations not read")
	}
	if err := reopened.UpdateField(target.Path, "branch", "renamed"); err != nil {
		t.Fatal("schema 5 not writable", err)
	}
	if v := registryVersion(t, adoptReg.Path); v != 5 {
		t.Fatalf("ordinary write dropped the adopted schema to %d", v)
	}

	raw, _ := os.ReadFile(adoptReg.Path)
	downgraded := strings.Replace(string(raw), `"version": 5`, `"version": 4`, 1)
	if downgraded == string(raw) {
		t.Fatal("fixture version not found")
	}
	if err := os.WriteFile(adoptReg.Path, []byte(downgraded), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(adoptReg.Path).SnapshotStrict(); err == nil {
		t.Fatal("schema 4 registry holding adopted_quiescent accepted")
	}
}

func TestSchemaFiveReturnsToFourWithoutAdoptedBindings(t *testing.T) {
	reg, request := enrolledRequest(t)
	raw, _ := os.ReadFile(reg.Path)
	promoted := strings.Replace(string(raw), `"version": 4`, `"version": 5`, 1)
	if promoted == string(raw) {
		t.Fatal("fixture version not found")
	}
	if err := os.WriteFile(reg.Path, []byte(promoted), 0600); err != nil {
		t.Fatal(err)
	}
	if err := reg.UpdateField(request.Target.Path, "branch", "renamed"); err != nil {
		t.Fatal(err)
	}
	if v := registryVersion(t, reg.Path); v != 4 {
		t.Fatalf("registry without adopted bindings kept schema %d", v)
	}
}
