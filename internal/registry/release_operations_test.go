package registry

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	oldregistry "github.com/git-treeline/cli/internal/registry/testdata/schema2"
	"github.com/google/uuid"
)

func releaseRegistryFixture(t *testing.T) (*Registry, TargetIdentity, Allocation) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, v := range os.Environ() {
		k, _, _ := strings.Cut(v, "=")
		if strings.HasPrefix(k, "GIT_") {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	id, err := directoryIdentity(root)
	if err != nil {
		t.Fatal(err)
	}
	reg := New(filepath.Join(t.TempDir(), "registry.json"))
	legacy := []byte(fmt.Sprintf(`{"version":2,"allocations":[{"worktree":%q,"project":"fixture","port":3010,"database":"fixture_db","database_adapter":"sqlite","env":{"secret":"never-copy-this"}}]}`, root))
	if err := os.WriteFile(reg.Path, legacy, 0600); err != nil {
		t.Fatal(err)
	}
	a, err := reg.FindForRelease(root)
	if err != nil {
		t.Fatal(err)
	}
	return reg, TargetIdentity{Path: root, Directory: id}, a
}
func enrolledRequest(t *testing.T) (*Registry, ReleaseRequest) {
	t.Helper()
	reg, target, legacy := releaseRegistryFixture(t)
	a := freshFixtureEnrollment(t, reg, target, legacy)
	return reg, ReleaseRequest{OperationID: uuid.NewString(), Target: target, Allocation: AllocationRef{Kind: "allocated", Generation: GetString(a, "allocation_generation")}, HooksDigest: strings.Repeat("0", 64), RuntimeBinding: &RuntimeBinding{Kind: "never_started"}}
}
func operation(t *testing.T, r *Registry, id string) ReleaseOperation {
	t.Helper()
	o, e := r.GetRelease(id)
	if e != nil || o == nil {
		t.Fatalf("query: %v", e)
	}
	return *o
}
func begin(t *testing.T, r *Registry, id string, p ReleasePhase) PhaseToken {
	t.Helper()
	o := operation(t, r, id)
	token, e := r.BeginReleasePhase(id, p, o.Revision)
	if e != nil {
		t.Fatal(e)
	}
	return token
}
func complete(t *testing.T, r *Registry, id string, p ReleasePhase) {
	t.Helper()
	token := begin(t, r, id, p)
	var e error
	if p == PhaseAllocation {
		_, e = r.RetireReleaseAllocation(token)
	} else {
		_, e = r.RecordReleasePhase(token, PhaseResult{"completed", "ok"})
	}
	if e != nil {
		t.Fatal(e)
	}
}

func TestReleaseRegistryLegacyEnrollmentAndGenerations(t *testing.T) {
	reg, target, legacy := releaseRegistryFixture(t)
	before, _ := os.ReadFile(reg.Path)
	if o, e := reg.GetRelease(uuid.NewString()); e != nil || o != nil {
		t.Fatal(e)
	}
	if _, e := reg.ListReleases(); e != nil {
		t.Fatal(e)
	}
	after, _ := os.ReadFile(reg.Path)
	if !bytes.Equal(before, after) {
		t.Fatal("readonly query migrated legacy")
	}
	if _, e := reg.AllocateTx(target.Path, func(UsedResources) (Allocation, error) { return nil, fmt.Errorf("fixture abort") }); e == nil {
		t.Fatal("failed transaction accepted")
	}
	after, _ = os.ReadFile(reg.Path)
	if !bytes.Equal(before, after) {
		t.Fatal("failed transaction enrolled legacy")
	}
	a, e := reg.EnrollAllocation(target, legacy)
	if e != nil {
		t.Fatal(e)
	}
	generation := GetString(a, "allocation_generation")
	if !canonicalUUID(generation) {
		t.Fatal("missing generation")
	}
	if e := reg.Allocate(Allocation{"worktree": target.Path, "project": "updated"}); e != nil {
		t.Fatal(e)
	}
	if g := GetString(reg.Find(target.Path), "allocation_generation"); g != generation {
		t.Fatal("update rotated generation")
	}
	if e := reg.UpdateField(target.Path, "allocation_generation", uuid.NewString()); e == nil {
		t.Fatal("generation publicly mutable")
	}
	if _, e := reg.Release(target.Path); e != nil {
		t.Fatal(e)
	}
	if e := reg.Allocate(Allocation{"worktree": target.Path}); e != nil {
		t.Fatal(e)
	}
	if GetString(reg.Find(target.Path), "allocation_generation") == generation {
		t.Fatal("new enrollment reused generation")
	}
}

func TestReleaseRegistryBindingAndReservation(t *testing.T) {
	reg, request := enrolledRequest(t)
	o, existing, e := reg.PrepareRelease(request)
	if e != nil || existing {
		t.Fatal(e)
	}
	raw, _ := json.Marshal(o)
	if bytes.Contains(raw, []byte("never-copy-this")) {
		t.Fatal("snapshot copied arbitrary metadata")
	}
	if _, existing, e := reg.PrepareRelease(request); e != nil || !existing {
		t.Fatal("same UUID did not observe", e)
	}
	for _, change := range []func(*ReleaseRequest){func(r *ReleaseRequest) { r.Policy.DropDatabases = true }, func(r *ReleaseRequest) { r.Allocation.Generation = uuid.NewString() }, func(r *ReleaseRequest) { r.HooksDigest = strings.Repeat("1", 64) }, func(r *ReleaseRequest) { r.OperationID = strings.ToUpper(r.OperationID) }} {
		changed := request
		change(&changed)
		if _, _, e := reg.PrepareRelease(changed); e == nil {
			t.Fatal("changed binding accepted")
		}
	}
	called := false
	if _, e := reg.AllocateTx(request.Target.Path, func(UsedResources) (Allocation, error) { called = true; return Allocation{}, nil }); e == nil || called {
		t.Fatal("reserved allocation compute ran")
	}
	for _, write := range []func() error{func() error { return reg.Allocate(Allocation{"worktree": request.Target.Path}) }, func() error { return reg.UpdateField(request.Target.Path, "project", "changed") }, func() error { _, e := reg.Release(request.Target.Path); return e }, func() error { _, e := reg.ReleaseMany([]string{request.Target.Path}); return e }, func() error { return reg.SetLink(request.Target.Path, "other", "branch") }, func() error {
		_, e := reg.AssignRedisDBTx(request.Target.Path, func([]int) (int, error) { return 1, nil })
		return e
	}} {
		if e := write(); e == nil {
			t.Fatal("reservation mutation accepted")
		}
	}
	other := t.TempDir()
	if e := reg.Allocate(Allocation{"worktree": other}); e != nil {
		t.Fatal("unrelated enrollment blocked", e)
	}
	o.Snapshot.Project = "mutated"
	o.Phases[0].State = "completed"
	if got := operation(t, reg, request.OperationID); got.Snapshot.Project == "mutated" || got.Phases[0].State != "pending" {
		t.Fatal("query alias leaked")
	}
}

func TestReleaseRegistryConcurrentBeginAndInterruptedOutcome(t *testing.T) {
	reg, request := enrolledRequest(t)
	o, _, e := reg.PrepareRelease(request)
	if e != nil {
		t.Fatal(e)
	}
	var wg sync.WaitGroup
	tokens := make(chan PhaseToken, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			token, e := New(reg.Path).BeginReleasePhase(request.OperationID, PhasePreHook, o.Revision)
			if e == nil {
				tokens <- token
			}
		}()
	}
	wg.Wait()
	close(tokens)
	var token PhaseToken
	count := 0
	for t := range tokens {
		token = t
		count++
	}
	if count != 1 {
		t.Fatalf("dispatches %d", count)
	}
	before, _ := os.ReadFile(reg.Path)
	reopened := New(reg.Path)
	observed := operation(t, reopened, request.OperationID)
	if observed.Outcome() != "uncertain" || observed.Phases[0].State != "started" {
		t.Fatal("lost started outcome inferred complete")
	}
	after, _ := os.ReadFile(reg.Path)
	if !bytes.Equal(before, after) {
		t.Fatal("recovery query wrote evidence")
	}
	if _, e := reopened.BeginReleasePhase(request.OperationID, PhasePreHook, observed.Revision); e == nil {
		t.Fatal("interrupted hook replayed")
	}
	if _, e := reopened.RecordReleasePhase(token, PhaseResult{"uncertain", "unknown"}); e != nil {
		t.Fatal(e)
	}
	if _, e := reopened.RecordReleasePhase(token, PhaseResult{"completed", "ok"}); e == nil {
		t.Fatal("uncertain hook fabricated completion")
	}
}

func TestReleaseRegistryOrderedRetirementAndFinalReservation(t *testing.T) {
	reg, request := enrolledRequest(t)
	o, _, e := reg.PrepareRelease(request)
	if e != nil {
		t.Fatal(e)
	}
	if _, e := reg.BeginReleasePhase(request.OperationID, PhaseHosts, o.Revision); e == nil {
		t.Fatal("phase order bypassed")
	}
	token := begin(t, reg, request.OperationID, PhasePreHook)
	if _, e := reg.RecordReleasePhase(token, PhaseResult{"blocked", "failed"}); e != nil {
		t.Fatal(e)
	}
	token = begin(t, reg, request.OperationID, PhasePreHook)
	if _, e := reg.RecordReleasePhase(token, PhaseResult{"completed", "ok"}); e != nil {
		t.Fatal(e)
	}
	complete(t, reg, request.OperationID, PhaseSupervisor)
	token = begin(t, reg, request.OperationID, PhaseAllocation)
	if _, e := reg.RecordReleasePhase(token, PhaseResult{"completed", "ok"}); e == nil {
		t.Fatal("retirement completed without atomic allocation change")
	}
	if _, e := reg.RetireReleaseAllocation(token); e != nil {
		t.Fatal(e)
	}
	if reg.Find(request.Target.Path) != nil {
		t.Fatal("allocation not retired")
	}
	if e := reg.Allocate(Allocation{"worktree": request.Target.Path}); e == nil {
		t.Fatal("reservation ended before hosts/post")
	}
	complete(t, reg, request.OperationID, PhaseHosts)
	complete(t, reg, request.OperationID, PhasePostHook)
	if operation(t, reg, request.OperationID).Outcome() != "completed" {
		t.Fatal("completion absent")
	}
	if e := reg.Allocate(Allocation{"worktree": request.Target.Path}); e != nil {
		t.Fatal(e)
	}
	if GetString(reg.Find(request.Target.Path), "allocation_generation") == request.Allocation.Generation {
		t.Fatal("reallocation reused enrollment")
	}
	if _, existing, e := reg.PrepareRelease(request); e != nil || !existing {
		t.Fatal("completed receipt not queryable", e)
	}
}

func TestReleaseRegistryReplacementAndMissingPathNeverComplete(t *testing.T) {
	reg, request := enrolledRequest(t)
	o, _, e := reg.PrepareRelease(request)
	if e != nil {
		t.Fatal(e)
	}
	if e := os.Rename(request.Target.Path, request.Target.Path+"-old"); e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = os.RemoveAll(request.Target.Path + "-old") })
	if e := os.Mkdir(request.Target.Path, 0700); e != nil {
		t.Fatal(e)
	}
	if _, e := reg.BeginReleasePhase(request.OperationID, PhasePreHook, o.Revision); e == nil {
		t.Fatal("replaced target acted on")
	}
	if operation(t, reg, request.OperationID).Outcome() != "prepared" {
		t.Fatal("query changed replaced target receipt")
	}
	if e := os.Remove(request.Target.Path); e != nil {
		t.Fatal(e)
	}
	if _, e := reg.BeginReleasePhase(request.OperationID, PhasePreHook, o.Revision); e == nil {
		t.Fatal("missing directory inferred completion")
	}
}

func TestReleaseRegistryUnallocatedGitOnlyOperation(t *testing.T) {
	reg, enrollmentTarget, legacy := releaseRegistryFixture(t)
	if _, err := reg.EnrollAllocation(enrollmentTarget, legacy); err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	git := func(root string, args ...string) {
		t.Helper()
		c := exec.Command("git", append([]string{"-C", root}, args...)...)
		c.Env = append(os.Environ(), "GIT_AUTHOR_NAME=fixture", "GIT_AUTHOR_EMAIL=fixture@example.com", "GIT_COMMITTER_NAME=fixture", "GIT_COMMITTER_EMAIL=fixture@example.com")
		if b, e := c.CombinedOutput(); e != nil {
			t.Fatalf("Git: %s %v", b, e)
		}
	}
	git(base, "init", "-q")
	git(base, "commit", "--allow-empty", "-qm", "fixture")
	linked := filepath.Join(t.TempDir(), "linked")
	git(base, "worktree", "add", "-qb", "linked", linked)
	linked, _ = filepath.EvalSymlinks(linked)
	base, _ = filepath.EvalSymlinks(base)
	id, _ := directoryIdentity(linked)
	common := filepath.Join(base, ".git")
	ci, _ := directoryIdentity(common)
	request := ReleaseRequest{OperationID: uuid.NewString(), Target: TargetIdentity{Path: linked, Directory: id, Common: &CommonIdentity{common, ci}}, Allocation: AllocationRef{Kind: "unallocated"}, Policy: ReleasePolicy{RemoveWorktree: true}, HooksDigest: strings.Repeat("0", 64)}
	bad := request
	bad.Policy.DropDatabases = true
	if _, _, e := reg.PrepareRelease(bad); e == nil {
		t.Fatal("unallocated database policy accepted")
	}
	o, _, e := reg.PrepareRelease(request)
	if e != nil {
		t.Fatal(e)
	}
	if len(o.Phases) != 1 || o.Phases[0].Name != PhaseWorktree || o.Snapshot != nil {
		t.Fatal("invented unallocated effects")
	}
	token := begin(t, reg, request.OperationID, PhaseWorktree)
	if _, e := reg.RecordReleasePhase(token, PhaseResult{"completed", "ok"}); e == nil {
		t.Fatal("existing directory counted as removed")
	}
	git(base, "worktree", "remove", linked)
	if _, e := reg.RecordReleasePhase(token, PhaseResult{"completed", "ok"}); e != nil {
		t.Fatal(e)
	}
	if operation(t, reg, request.OperationID).Outcome() != "completed" {
		t.Fatal("known removal incomplete")
	}
}

func TestReleaseRegistryMalformedEvidenceRefusesWithoutRewrite(t *testing.T) {
	for _, damage := range []string{"missing generation", "duplicate generation", "out of order", "unknown snapshot field", "missing policy", "started missing attempt", "retired enrollment present"} {
		t.Run(damage, func(t *testing.T) {
			reg, request := enrolledRequest(t)
			if _, _, e := reg.PrepareRelease(request); e != nil {
				t.Fatal(e)
			}
			raw, _ := os.ReadFile(reg.Path)
			var data map[string]any
			_ = json.Unmarshal(raw, &data)
			allocations := data["allocations"].([]any)
			op := data["release_operations"].([]any)[0].(map[string]any)
			phases := op["phases"].([]any)
			switch damage {
			case "missing generation":
				delete(allocations[0].(map[string]any), "allocation_generation")
			case "duplicate generation":
				a := map[string]any{"worktree": filepath.Join(t.TempDir(), "other"), "allocation_generation": request.Allocation.Generation}
				data["allocations"] = append(allocations, a)
			case "out of order":
				phases[1].(map[string]any)["name"] = "managed_hosts"
			case "unknown snapshot field":
				op["snapshot"].(map[string]any)["env"] = "must-not-copy"
			case "missing policy":
				delete(op["policy"].(map[string]any), "force_dirty")
			case "started missing attempt":
				phases[0].(map[string]any)["state"] = "started"
			case "retired enrollment present":
				for _, p := range phases {
					v := p.(map[string]any)
					v["state"] = "completed"
					v["attempt"] = uuid.NewString()
					v["code"] = "ok"
				}
			}
			before, _ := json.Marshal(data)
			if e := os.WriteFile(reg.Path, before, 0600); e != nil {
				t.Fatal(e)
			}
			if _, e := reg.GetRelease(request.OperationID); e == nil {
				t.Fatal("malformed evidence accepted")
			}
			if e := reg.Allocate(Allocation{"worktree": t.TempDir()}); e == nil {
				t.Fatal("malformed evidence overwritten")
			}
			after, _ := os.ReadFile(reg.Path)
			if !bytes.Equal(before, after) {
				t.Fatal("refusal rewrote evidence")
			}
		})
	}
}

func TestReleaseRegistryCapacityNeverEvictsUnresolved(t *testing.T) {
	reg, request := enrolledRequest(t)
	first, _, e := reg.PrepareRelease(request)
	if e != nil {
		t.Fatal(e)
	}
	data, e := reg.readReleaseStore()
	if e != nil {
		t.Fatal(e)
	}
	for len(data.ReleaseOperations) < maxReleaseOperations {
		o := cloneOperation(first)
		o.OperationID = uuid.NewString()
		o.Allocation.Generation = uuid.NewString()
		for i := range o.Phases {
			o.Phases[i].State = "completed"
			o.Phases[i].Code = "ok"
			o.Phases[i].Attempt = uuid.NewString()
		}
		data.ReleaseOperations = append(data.ReleaseOperations, o)
	}
	raw, _ := json.Marshal(data)
	if e := os.WriteFile(reg.Path, raw, 0600); e != nil {
		t.Fatal(e)
	}
	next := request
	next.OperationID = uuid.NewString()
	if _, _, e := reg.PrepareRelease(next); e == nil || !strings.Contains(e.Error(), "capacity") {
		t.Fatalf("capacity refusal missing: %v", e)
	}
	records, e := reg.ListReleases()
	if e != nil || len(records) != maxReleaseOperations {
		t.Fatal("capacity dropped records", e)
	}
	if operation(t, reg, request.OperationID).Outcome() != "prepared" {
		t.Fatal("unresolved record evicted")
	}
	after, _ := os.ReadFile(reg.Path)
	if !bytes.Equal(raw, after) {
		t.Fatal("capacity refusal rewrote store")
	}
}

// This is the hardened schema-2 predecessor from this feature branch, not
// the released v0.58 CLI, whose release effects predate this preflight.
func TestReleaseRegistryHardenedPredecessorCompatibility(t *testing.T) {
	source, e := os.ReadFile("testdata/schema2/registry.go")
	if e != nil {
		t.Fatal(e)
	}
	if fmt.Sprintf("%x", sha256.Sum256(source)) != "eed8ca25243098a200ab7ebdab1c7c2edced02d86e1fe5c9eaa20fa6f2ca20c4" {
		t.Fatal("pinned hardened predecessor source changed")
	}
	reg, request := enrolledRequest(t)
	if _, _, e := reg.PrepareRelease(request); e != nil {
		t.Fatal(e)
	}
	before, _ := os.ReadFile(reg.Path)
	old := oldregistry.New(reg.Path)
	if a, e := old.FindStrict(request.Target.Path); e != nil || a == nil {
		t.Fatal("older read-only allocation view failed", e)
	}
	if _, e := old.ReleasePreflight(); e == nil {
		t.Fatal("prior release accepted future schema")
	}
	if e := old.Allocate(oldregistry.Allocation{"worktree": request.Target.Path}); e == nil {
		t.Fatal("old writer accepted schema3")
	}
	after, _ := os.ReadFile(reg.Path)
	if !bytes.Equal(before, after) {
		t.Fatal("old writer changed new evidence")
	}
}

func TestReleaseRegistryIgnoredHookOutcomeRequiresExplicitPolicy(t *testing.T) {
	for _, ignore := range []bool{false, true} {
		t.Run(fmt.Sprint(ignore), func(t *testing.T) {
			reg, request := enrolledRequest(t)
			request.Policy.IgnoreHookFailure = ignore
			if _, _, e := reg.PrepareRelease(request); e != nil {
				t.Fatal(e)
			}
			token := begin(t, reg, request.OperationID, PhasePreHook)
			_, e := reg.RecordReleasePhase(token, PhaseResult{"completed", "ignored_hook_failure"})
			if (e == nil) != ignore {
				t.Fatalf("ignored failure policy: %v", e)
			}
			if ignore {
				token = begin(t, reg, request.OperationID, PhaseSupervisor)
				if _, e := reg.RecordReleasePhase(token, PhaseResult{"completed", "ignored_hook_failure"}); e == nil {
					t.Fatal("ignored runtime failure accepted")
				}
			}
		})
	}
}

func TestReleaseRegistryFailedBeginCommitGrantsNoToken(t *testing.T) {
	reg, request := enrolledRequest(t)
	o, _, e := reg.PrepareRelease(request)
	if e != nil {
		t.Fatal(e)
	}
	data, e := reg.readReleaseStore()
	if e != nil {
		t.Fatal(e)
	}
	data.Allocations[0]["padding"] = ""
	raw, _ := json.Marshal(data)
	data.Allocations[0]["padding"] = strings.Repeat("x", maxReleaseStoreBytes-len(raw))
	before, _ := json.Marshal(data)
	if len(before) != maxReleaseStoreBytes {
		t.Fatal("invalid capacity fixture")
	}
	if e := os.WriteFile(reg.Path, before, 0600); e != nil {
		t.Fatal(e)
	}
	token, e := reg.BeginReleasePhase(request.OperationID, PhasePreHook, o.Revision)
	if e == nil || token != (PhaseToken{}) {
		t.Fatalf("failed commit granted dispatch: %+v %v", token, e)
	}
	after, _ := os.ReadFile(reg.Path)
	if !bytes.Equal(before, after) {
		t.Fatal("failed begin changed evidence")
	}
	if operation(t, reg, request.OperationID).Phases[0].State != "pending" {
		t.Fatal("failed begin recorded dispatch")
	}
}

func TestReleaseRegistryDuplicateOperationKeysRefuse(t *testing.T) {
	for _, key := range []string{"operation_id", "force_dirty", "path"} {
		t.Run(key, func(t *testing.T) {
			reg, request := enrolledRequest(t)
			if _, _, e := reg.PrepareRelease(request); e != nil {
				t.Fatal(e)
			}
			data, e := reg.readReleaseStore()
			if e != nil {
				t.Fatal(e)
			}
			raw, _ := json.Marshal(data)
			var field string
			switch key {
			case "operation_id":
				field = fmt.Sprintf(`"operation_id":%q`, request.OperationID)
			case "force_dirty":
				field = `"force_dirty":false`
			case "path":
				field = fmt.Sprintf(`"path":%q`, request.Target.Path)
			}
			damaged := []byte(strings.Replace(string(raw), field, field+","+field, 1))
			if bytes.Equal(raw, damaged) {
				t.Fatal("duplicate fixture missing")
			}
			if e := os.WriteFile(reg.Path, damaged, 0600); e != nil {
				t.Fatal(e)
			}
			if _, e := reg.GetRelease(request.OperationID); e == nil {
				t.Fatal("duplicate JSON key accepted")
			}
			after, _ := os.ReadFile(reg.Path)
			if !bytes.Equal(damaged, after) {
				t.Fatal("query changed evidence")
			}
		})
	}
}

func TestReleaseRegistryRejectsChangedEnrolledSnapshot(t *testing.T) {
	for _, field := range []string{"worktree", "port", "project"} {
		t.Run(field, func(t *testing.T) {
			reg, request := enrolledRequest(t)
			if _, _, e := reg.PrepareRelease(request); e != nil {
				t.Fatal(e)
			}
			data, e := reg.readReleaseStore()
			if e != nil {
				t.Fatal(e)
			}
			switch field {
			case "worktree":
				data.Allocations[0][field] = t.TempDir()
			case "port":
				data.Allocations[0][field] = float64(4001)
			case "project":
				data.Allocations[0][field] = "changed"
			}
			before, _ := json.Marshal(data)
			if e := os.WriteFile(reg.Path, before, 0600); e != nil {
				t.Fatal(e)
			}
			if _, e := reg.GetRelease(request.OperationID); e == nil {
				t.Fatal("changed enrolled binding accepted")
			}
			if _, e := reg.BeginReleasePhase(request.OperationID, PhasePreHook, 1); e == nil {
				t.Fatal("changed enrollment dispatched")
			}
			after, _ := os.ReadFile(reg.Path)
			if !bytes.Equal(before, after) {
				t.Fatal("refusal changed evidence")
			}
		})
	}
}

func TestReleaseRegistryCleanupSnapshotRejectsLossyFields(t *testing.T) {
	for key, value := range map[string]any{"port": 1.5, "ports": []any{float64(3010), 1.5}, "redis_db": 1.5, "databases": []any{"good", float64(2)}, "database_adapter": float64(2), "main_worktree": "true"} {
		t.Run(key, func(t *testing.T) {
			reg, request := enrolledRequest(t)
			data, e := reg.readReleaseStore()
			if e != nil {
				t.Fatal(e)
			}
			data.Allocations[0][key] = value
			before, _ := json.Marshal(data)
			if e := os.WriteFile(reg.Path, before, 0600); e != nil {
				t.Fatal(e)
			}
			if o, _, e := reg.PrepareRelease(request); e == nil || o.OperationID != "" {
				t.Fatalf("lossy snapshot granted operation: %+v %v", o, e)
			}
			after, _ := os.ReadFile(reg.Path)
			if !bytes.Equal(before, after) {
				t.Fatal("refusal changed evidence")
			}
		})
	}
	reg, request := enrolledRequest(t)
	data, e := reg.readReleaseStore()
	if e != nil {
		t.Fatal(e)
	}
	a := data.Allocations[0]
	a["main_worktree"] = true
	a["ports"] = []any{float64(3010), float64(3011)}
	a["databases"] = []any{"primary", "auxiliary"}
	a["redis_db"] = float64(2)
	raw, _ := json.Marshal(data)
	if e := os.WriteFile(reg.Path, raw, 0600); e != nil {
		t.Fatal(e)
	}
	o, _, e := reg.PrepareRelease(request)
	if e != nil {
		t.Fatal(e)
	}
	if !o.Snapshot.MainWorktree || len(o.Snapshot.Ports) != 2 || len(o.Snapshot.Databases) != 2 || *o.Snapshot.RedisDB != 2 {
		t.Fatal("genuine cleanup metadata lost")
	}
}

func allocatedRemovalRequest(t *testing.T) (*Registry, ReleaseRequest, string) {
	t.Helper()
	reg, target, allocation := releaseRegistryFixture(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	releaseFixtureGit(t, base, "init", "-q")
	releaseFixtureGit(t, base, "commit", "--allow-empty", "-qm", "fixture")
	releaseFixtureGit(t, base, "worktree", "add", "-qb", "linked", target.Path)
	common := filepath.Join(base, ".git")
	identity, err := directoryIdentity(common)
	if err != nil {
		t.Fatal(err)
	}
	target.Common = &CommonIdentity{common, identity}
	allocation = freshFixtureEnrollment(t, reg, target, allocation)
	return reg, ReleaseRequest{OperationID: uuid.NewString(), Target: target,
		Allocation:     AllocationRef{Kind: "allocated", Generation: GetString(allocation, "allocation_generation")},
		RuntimeBinding: &RuntimeBinding{Kind: "never_started"}, Policy: ReleasePolicy{RemoveWorktree: true}, HooksDigest: strings.Repeat("0", 64)}, base
}

func releaseFixtureGit(t *testing.T, root string, args ...string) {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", root}, args...)...)
	command.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=fixture", "GIT_AUTHOR_EMAIL=fixture@example.com", "GIT_COMMITTER_NAME=fixture", "GIT_COMMITTER_EMAIL=fixture@example.com")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("Git fixture: %s %v", output, err)
	}
}

func TestReleaseRegistryAllocatedRemovalWaitsForHostsAndPostHook(t *testing.T) {
	for _, drop := range []bool{false, true} {
		t.Run(fmt.Sprintf("databases=%t", drop), func(t *testing.T) {
			reg, request, base := allocatedRemovalRequest(t)
			request.Policy.DropDatabases = drop
			if drop {
				request.DatabaseConfigRevision = strings.Repeat("a", 64)
			}
			prepared, _, err := reg.PrepareRelease(request)
			if err != nil {
				t.Fatal(err)
			}
			complete(t, reg, request.OperationID, PhasePreHook)
			complete(t, reg, request.OperationID, PhaseSupervisor)
			if drop {
				complete(t, reg, request.OperationID, PhaseDatabases)
			}
			complete(t, reg, request.OperationID, PhaseAllocation)
			if allocation, err := reg.FindForRelease(request.Target.Path); err != nil || allocation != nil {
				t.Fatalf("allocation retirement: %v %v", allocation, err)
			}
			for _, phase := range []ReleasePhase{PhaseHosts, PhasePostHook} {
				token := begin(t, reg, request.OperationID, phase)
				if _, err := reg.RecordReleasePhase(token, PhaseResult{"blocked", "failed"}); err != nil {
					t.Fatal(err)
				}
				reopened := New(reg.Path)
				current := operation(t, reopened, request.OperationID)
				if current.Outcome() != "blocked" || !sameJSON(current.Snapshot, prepared.Snapshot) {
					t.Fatal("failed trailing effect lost cleanup snapshot or blocked outcome")
				}
				if err := verifyTarget(request.Target, false); err != nil {
					t.Fatalf("failed trailing effect lost worktree: %v", err)
				}
				if _, err := reopened.BeginReleasePhase(request.OperationID, PhaseWorktree, current.Revision); err == nil {
					t.Fatal("removal dispatched before trailing effect completed")
				}
				called := false
				if _, err := reopened.AllocateTx(request.Target.Path, func(UsedResources) (Allocation, error) {
					called = true
					return Allocation{}, nil
				}); err == nil || called {
					t.Fatal("retired target reservation released before worktree removal")
				}
				other := request
				other.OperationID = uuid.NewString()
				other.Allocation = AllocationRef{Kind: "unallocated"}
				other.Policy.DropDatabases = false
				if _, _, err := reopened.PrepareRelease(other); err == nil {
					t.Fatal("retired target accepted a second release")
				}
				complete(t, reopened, request.OperationID, phase)
			}
			pending := operation(t, reg, request.OperationID)
			if pending.Outcome() == "completed" || pending.Phases[len(pending.Phases)-1].Name != PhaseWorktree {
				t.Fatal("completion did not wait for final removal")
			}
			token := begin(t, reg, request.OperationID, PhaseWorktree)
			if _, err := reg.RecordReleasePhase(token, PhaseResult{"completed", "ok"}); err == nil {
				t.Fatal("existing directory acknowledged as removed")
			}
			releaseFixtureGit(t, base, "worktree", "remove", request.Target.Path)
			if operation(t, New(reg.Path), request.OperationID).Outcome() != "uncertain" {
				t.Fatal("missing directory inferred completed removal without acknowledgment")
			}
			if _, err := reg.RecordReleasePhase(token, PhaseResult{"completed", "ok"}); err != nil {
				t.Fatal(err)
			}
			completed := operation(t, New(reg.Path), request.OperationID)
			if completed.Outcome() != "completed" || !sameJSON(completed.Snapshot, prepared.Snapshot) {
				t.Fatal("final acknowledged removal lost completed receipt or snapshot")
			}
			if _, existing, err := reg.PrepareRelease(request); err != nil || !existing {
				t.Fatalf("missing-path completed receipt not queryable: %v", err)
			}
		})
	}
}

func TestReleaseRegistryPriorAllocatedRemovalOrderRefusesWithoutRewrite(t *testing.T) {
	for _, drop := range []bool{false, true} {
		t.Run(fmt.Sprintf("databases=%t", drop), func(t *testing.T) {
			reg, request, _ := allocatedRemovalRequest(t)
			request.Policy.DropDatabases = drop
			if drop {
				request.DatabaseConfigRevision = strings.Repeat("a", 64)
			}
			if _, _, err := reg.PrepareRelease(request); err != nil {
				t.Fatal(err)
			}
			data, err := reg.readReleaseStore()
			if err != nil {
				t.Fatal(err)
			}
			phases := []ReleasePhase{PhasePreHook, PhaseSupervisor}
			if drop {
				phases = append(phases, PhaseDatabases)
			}
			phases = append(phases, PhaseWorktree, PhaseAllocation, PhaseHosts, PhasePostHook)
			for index, phase := range phases {
				data.ReleaseOperations[0].Phases[index] = PhaseRecord{Name: phase, State: "pending"}
			}
			before, err := json.Marshal(data)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(reg.Path, before, 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := reg.GetRelease(request.OperationID); err == nil {
				t.Fatal("prior development phase order accepted")
			}
			if _, _, err := reg.PrepareRelease(request); err == nil {
				t.Fatal("prior development phase order resumed")
			}
			if err := reg.Allocate(Allocation{"worktree": t.TempDir()}); err == nil {
				t.Fatal("prior development phase order overwritten")
			}
			after, err := os.ReadFile(reg.Path)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("refusal rewrote prior evidence: %v", err)
			}
		})
	}
}

func freshFixtureEnrollment(t *testing.T, reg *Registry, target TargetIdentity, allocation Allocation) Allocation {
	t.Helper()
	if err := os.Remove(reg.Path); err != nil {
		t.Fatal(err)
	}
	_, lockDir := lifecycleFixture(t)
	locks := acquireForTest(t, lockDir, target.Path)
	defer func() {
		if err := locks.Close(); err != nil {
			t.Error(err)
		}
	}()
	result, err := reg.EnrollFreshAllocation(locks, target, allocation)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

// Even without the lifecycle lock, the registry transaction alone decides: a
// superseded operation can begin nothing, and one that began is not superseded.
func TestReleaseRegistrySupersedesOnlyUntouchedOperations(t *testing.T) {
	reg, request := enrolledRequest(t)
	first, _, err := reg.PrepareRelease(request)
	if err != nil {
		t.Fatal(err)
	}
	next := request
	next.OperationID = uuid.NewString()
	if ids, err := reg.CheckNewRelease(request.Target.Path); err != nil || len(ids) != 1 || ids[0] != request.OperationID {
		t.Fatalf("supersedable operations: %v %v", ids, err)
	}
	if _, _, err := reg.PrepareRelease(next); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.BeginReleasePhase(first.OperationID, PhasePreHook, first.Revision); err == nil {
		t.Fatal("superseded operation began a phase")
	}
	ops, err := reg.ListReleases()
	if err != nil || len(ops) != 1 || ops[0].OperationID != next.OperationID {
		t.Fatalf("retained operations: %+v %v", ops, err)
	}
	begin(t, reg, next.OperationID, PhasePreHook)
	before, _ := os.ReadFile(reg.Path)
	last := request
	last.OperationID = uuid.NewString()
	var held *ReservationError
	if _, _, err := reg.PrepareRelease(last); !errors.As(err, &held) || held.OperationID != next.OperationID {
		t.Fatalf("started operation superseded: %v", err)
	}
	if after, _ := os.ReadFile(reg.Path); !bytes.Equal(before, after) {
		t.Fatal("refusal changed the registry")
	}
}

func TestReleaseRegistryRefusedReplacementKeepsUntouchedOperation(t *testing.T) {
	reg, request := enrolledRequest(t)
	if _, _, err := reg.PrepareRelease(request); err != nil {
		t.Fatal(err)
	}
	bad := request
	bad.OperationID = uuid.NewString()
	bad.Allocation.Generation = uuid.NewString()
	if _, _, err := reg.PrepareRelease(bad); err == nil {
		t.Fatal("changed generation accepted")
	}
	if operation(t, reg, request.OperationID).Outcome() != "prepared" {
		t.Fatal("refused replacement dropped the operation")
	}
}

// The store's shape is shared with other installed gtl versions: superseding
// must leave schema 4 with the same fields, and one reservation per target.
func TestReleaseRegistrySupersedingKeepsTheStoredShape(t *testing.T) {
	shape := func(reg *Registry) string {
		raw, err := os.ReadFile(reg.Path)
		if err != nil {
			t.Fatal(err)
		}
		var store struct {
			Version    int                          `json:"version"`
			Operations []map[string]json.RawMessage `json:"release_operations"`
		}
		if err := json.Unmarshal(raw, &store); err != nil || len(store.Operations) != 1 {
			t.Fatalf("store: %v, %d operations", err, len(store.Operations))
		}
		keys := []string{fmt.Sprint(store.Version)}
		for key := range store.Operations[0] {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		return strings.Join(keys, " ") + string(store.Operations[0]["phases"])
	}
	reg, request := enrolledRequest(t)
	if _, _, err := reg.PrepareRelease(request); err != nil {
		t.Fatal(err)
	}
	before := shape(reg)
	request.OperationID = uuid.NewString()
	if _, _, err := reg.PrepareRelease(request); err != nil {
		t.Fatal(err)
	}
	if after := shape(reg); before != after {
		t.Fatalf("stored shape changed:\n%s\n%s", before, after)
	}
}

func TestPruneAndForgetDropOnlyUntouchedReservations(t *testing.T) {
	for _, gone := range []bool{true, false} {
		for _, state := range []string{"pending", "blocked", "started", "uncertain", "completed"} {
			t.Run(fmt.Sprintf("%s gone=%v", state, gone), func(t *testing.T) {
				reg, request := enrolledRequest(t)
				other := filepath.Join(t.TempDir(), "gone")
				if err := reg.Allocate(Allocation{"worktree": other, "project": "other"}); err != nil {
					t.Fatal(err)
				}
				if _, _, err := reg.PrepareRelease(request); err != nil {
					t.Fatal(err)
				}
				if state != "pending" {
					token := begin(t, reg, request.OperationID, PhasePreHook)
					code := map[string]string{"blocked": "privilege_required", "uncertain": "unknown", "completed": "ok"}[state]
					if state != "started" {
						if _, err := reg.RecordReleasePhase(token, PhaseResult{state, code}); err != nil {
							t.Fatal(err)
						}
					}
				}
				if gone {
					if err := os.RemoveAll(request.Target.Path); err != nil {
						t.Fatal(err)
					}
				}
				untouched := state == "pending" || state == "blocked"
				stored, _ := os.ReadFile(reg.Path)

				for name, prune := range map[string]func() (int, []ReservedAllocation, error){"prune": reg.Prune, "stale": reg.PruneStale} {
					if err := os.WriteFile(reg.Path, stored, 0600); err != nil {
						t.Fatal(err)
					}
					// PruneStale also selects the fixture's directory, which is no checkout.
					selected := gone || name == "stale"
					wantCount, wantReserved := 1, 0
					if selected && untouched {
						wantCount = 2
					} else if selected {
						wantReserved = 1
					}
					count, reserved, err := prune()
					if err != nil || count != wantCount || len(reserved) != wantReserved {
						t.Fatalf("%s: count=%d reserved=%+v err=%v", name, count, reserved, err)
					}
					if wantReserved == 1 && reserved[0] != (ReservedAllocation{request.Target.Path, request.OperationID}) {
						t.Fatalf("%s named %+v", name, reserved[0])
					}
					ops, err := reg.ListReleases()
					if err != nil || (len(ops) == 0) != (selected && untouched) {
						t.Fatalf("%s left operations %+v: %v", name, ops, err)
					}
				}

				if err := os.WriteFile(reg.Path, stored, 0600); err != nil {
					t.Fatal(err)
				}
				removed, err := reg.Forget(request.Target.Path)
				if untouched {
					if ops, listErr := reg.ListReleases(); err != nil || !removed || listErr != nil || len(ops) != 0 {
						t.Fatalf("forget: removed=%v err=%v ops=%+v %v", removed, err, ops, listErr)
					}
					return
				}
				var held *ReservationError
				if removed || !errors.As(err, &held) || held.OperationID != request.OperationID {
					t.Fatalf("forget: removed=%v err=%v", removed, err)
				}
				if after, _ := os.ReadFile(reg.Path); !bytes.Equal(stored, after) {
					t.Fatal("refused forget changed the registry")
				}
			})
		}
	}
}
