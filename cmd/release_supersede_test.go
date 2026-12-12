package cmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/git-treeline/cli/internal/registry"
	"github.com/git-treeline/cli/internal/service"
	"github.com/git-treeline/cli/internal/worktree"
	"github.com/google/uuid"
)

// linkedReleaseFixture is an allocated linked worktree and a factory for the
// production adapters, with only the hosts file redirected to a fixture.
func linkedReleaseFixture(t *testing.T, hosts string) (*registry.Registry, string, releaseExecutorFactory) {
	t.Helper()
	_, linked := releaseSafetyFixture(t)
	if err := os.WriteFile(filepath.Join(linked, ".treeline.yml"), []byte("project: lifecycle_fixture\nhooks: {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	reg := registry.New("")
	commandLifecycleAllocate(t, reg, linked)
	return reg, linked, func(reg *registry.Registry) (*releaseExecutor, error) {
		e := &releaseExecutor{Registry: reg}
		d := &releaseDriver{registry: reg, runtime: releaseRuntimeAdapter{Registry: reg}, databases: releaseDatabasesAdapter{Registry: reg},
			hooks: releaseHooksAdapter{Registry: reg},
			hosts: releaseHostsAdapter{Registry: reg, Domain: "example.test",
				Read:     func() (service.ManagedHostsSnapshot, error) { return service.ReadManagedHostsStrict(hosts) },
				Leftover: func(note string) { e.Notes = append(e.Notes, note) }},
			validateRemoval: worktree.ValidateRemoval, remove: releaseWorktreePhase}
		e.Preflight, e.RunPhase = d.preflight, d.run
		return e, nil
	}
}

func releaseLinked(t *testing.T, reg *registry.Registry, linked string, factory releaseExecutorFactory) (releaseStatus, string, error) {
	t.Helper()
	id := uuid.NewString()
	intent, _, err := executeReleaseInspect(t, reg.Path, linked, "--operation-id", id, "--remove-worktree", "--force-dirty")
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	return executePublicReleaseStderr(t, newReleaseStartCommand(reg.Path, factory), publicRequestJSON(t, intent))
}

func TestReleaseCompletesWithoutHostsAccess(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write any hosts file")
	}
	for name, note := range map[string]string{
		"not writable": "gtl: release note: hosts_privilege: ",
		"malformed":    "gtl: release note: managed_hosts: ",
	} {
		t.Run(name, func(t *testing.T) {
			hosts := filepath.Join(t.TempDir(), "hosts")
			reg, linked, factory := linkedReleaseFixture(t, hosts)
			// The block's markers depend on the fixture's gtl home.
			content := releaseHostsContent("gone-worktree.example.test", "lifecycle-fixture.example.test")
			if name == "malformed" {
				content = strings.Split(content, "# END")[0]
			}
			if err := os.WriteFile(hosts, []byte(content), 0400); err != nil {
				t.Fatal(err)
			}
			status, stderr, err := releaseLinked(t, reg, linked, factory)
			if err != nil || status.Outcome != "completed" {
				t.Fatalf("release: %+v %v", status, err)
			}
			if !strings.HasPrefix(stderr, note) || strings.Count(stderr, "\n") != 1 || strings.Contains(stderr, "example.test") {
				t.Fatalf("note: %q", stderr)
			}
			if _, err := os.Stat(linked); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("worktree remains: %v", err)
			}
			if after, err := os.ReadFile(hosts); err != nil || string(after) != content {
				t.Fatalf("hosts file changed: %v", err)
			}
			// The next sync writes exactly this list, so the entry goes with it.
			if left := routeHostnames("example.test"); len(left) != 0 {
				t.Fatalf("released route would be synced again: %v", left)
			}
		})
	}
}

func TestSyncRouteHostsClearsTheLastEntry(t *testing.T) {
	for _, want := range [][]string{nil, {"a.example.test"}} {
		calls := 0
		if err := syncRouteHosts(want, func(got []string) error {
			calls++
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("synced %v, want %v", got, want)
			}
			return nil
		}); err != nil || calls != 1 {
			t.Fatalf("calls=%d err=%v", calls, err)
		}
	}
	if err := syncRouteHosts(nil, func([]string) error { return errors.New("fixture") }); err == nil {
		t.Fatal("failed cleanup reported as synced")
	}
}

func prepareLinkedRelease(t *testing.T, reg *registry.Registry, linked string) string {
	t.Helper()
	id := uuid.NewString()
	intent, _, err := executeReleaseInspect(t, reg.Path, linked, "--operation-id", id, "--remove-worktree", "--force-dirty")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := reg.PrepareRelease(intent); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestNewReleaseSupersedesOperationWithoutEffect(t *testing.T) {
	for _, code := range []string{"prepared", "failed", "privilege_required", "config_changed", "identity_changed"} {
		t.Run(code, func(t *testing.T) {
			reg, linked, factory := linkedReleaseFixture(t, filepath.Join(t.TempDir(), "absent"))
			stuck := prepareLinkedRelease(t, reg, linked)
			if code != "prepared" {
				if _, err := reg.RecordReleasePhase(commandLifecycleBegin(t, reg, stuck), registry.PhaseResult{State: "blocked", Code: code}); err != nil {
					t.Fatal(err)
				}
			}
			status, stderr, err := releaseLinked(t, reg, linked, factory)
			if err != nil || status.Outcome != "completed" || !strings.HasPrefix(stderr, "gtl: release note: superseded: ") {
				t.Fatalf("release: %+v %q %v", status, stderr, err)
			}
			if _, err := os.Stat(linked); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("worktree remains: %v", err)
			}
			old, err := executePublicRelease(t, newReleaseResumeCommand(reg.Path, factory), "", stuck)
			if err == nil || old.Outcome != "not_found" {
				t.Fatalf("superseded operation resumed: %+v %v", old, err)
			}
		})
	}
}

func TestBlockedOperationStillResumesByID(t *testing.T) {
	reg, linked, factory := linkedReleaseFixture(t, filepath.Join(t.TempDir(), "absent"))
	stuck := prepareLinkedRelease(t, reg, linked)
	if _, err := reg.RecordReleasePhase(commandLifecycleBegin(t, reg, stuck), registry.PhaseResult{State: "blocked", Code: "privilege_required"}); err != nil {
		t.Fatal(err)
	}
	status, err := executePublicRelease(t, newReleaseResumeCommand(reg.Path, factory), "", stuck)
	if err != nil || status.Outcome != "completed" {
		t.Fatalf("resume: %+v %v", status, err)
	}
}

func TestNewReleaseRefusesOperationThatMayHaveHadAnEffect(t *testing.T) {
	for _, state := range []string{"started", "uncertain", "completed", "completed then blocked"} {
		t.Run(state, func(t *testing.T) {
			reg, linked, factory := linkedReleaseFixture(t, filepath.Join(t.TempDir(), "absent"))
			// Captured while the target is free, as a racing caller would.
			intent, _, err := executeReleaseInspect(t, reg.Path, linked, "--operation-id", uuid.NewString(), "--remove-worktree", "--force-dirty")
			if err != nil {
				t.Fatal(err)
			}
			holder := prepareLinkedRelease(t, reg, linked)
			token := commandLifecycleBegin(t, reg, holder)
			result := registry.PhaseResult{State: "completed", Code: "ok"}
			if state == "uncertain" {
				result = registry.PhaseResult{State: "uncertain", Code: "unknown"}
			}
			if state != "started" {
				op, err := reg.RecordReleasePhase(token, result)
				if err != nil {
					t.Fatal(err)
				}
				if state == "completed then blocked" {
					next, err := reg.BeginReleasePhase(holder, registry.PhaseSupervisor, op.Revision)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := reg.RecordReleasePhase(next, registry.PhaseResult{State: "blocked", Code: "failed"}); err != nil {
						t.Fatal(err)
					}
				}
			}
			before, _ := os.ReadFile(reg.Path)
			_, _, inspected, inspectErr := executeReleaseInspectStderr(t, reg.Path, linked, "--operation-id", uuid.NewString(), "--remove-worktree", "--force-dirty")
			status, started, startErr := executePublicReleaseStderr(t, newReleaseStartCommand(reg.Path, factory), publicRequestJSON(t, intent))
			if inspectErr == nil || inspectErr.Error() != "reservation_refused" || startErr == nil || status.Outcome != "reservation_refused" || status.Operation != nil {
				t.Fatalf("inspect=%v start=%+v", inspectErr, status)
			}
			for _, stderr := range []string{inspected, started} {
				if !strings.HasPrefix(stderr, "gtl: release refused: reservation_held: ") || !strings.HasSuffix(stderr, " "+holder+"\n") {
					t.Fatalf("refusal does not name the holder: %q", stderr)
				}
			}
			if err := runReleaseSingle([]string{linked}); err == nil || !strings.Contains(err.Error(), holder) {
				t.Fatalf("plain release admitted: %v", err)
			}
			if after, _ := os.ReadFile(reg.Path); !bytes.Equal(before, after) {
				t.Fatal("refusal changed the registry")
			}
		})
	}
}

func TestPlainReleaseSupersedesOperationWithoutEffect(t *testing.T) {
	for _, batch := range []bool{false, true} {
		reg, linked, factory := linkedReleaseFixture(t, filepath.Join(t.TempDir(), "absent"))
		acquireCommandLifecycleLocks = registry.AcquireLifecycleLocks
		previous := trackedReleaseExecutorFactory
		trackedReleaseExecutorFactory = factory
		t.Cleanup(func() { trackedReleaseExecutorFactory = previous })
		prepareLinkedRelease(t, reg, linked)
		var err error
		if batch {
			err = runReleaseBatch("lifecycle_fixture", false)
		} else {
			err = runReleaseSingle([]string{linked})
		}
		if err != nil {
			t.Fatalf("batch=%v: %v", batch, err)
		}
		if _, err := os.Stat(linked); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("batch=%v: worktree remains: %v", batch, err)
		}
	}
}

func TestRacingStartsRunOneRelease(t *testing.T) {
	e, intent := releaseExecutorFixture(t)
	if _, _, err := e.Registry.PrepareRelease(intent); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	owners := map[string]int{}
	errs := make([]error, 2)
	ready := make(chan struct{})
	var wg sync.WaitGroup
	for i := range errs {
		next := intent
		next.OperationID = uuid.NewString()
		racer := &releaseExecutor{Registry: registry.New(e.Registry.Path), Acquire: registry.AcquireLifecycleLocks, Preflight: e.Preflight,
			RunPhase: func(_ context.Context, op registry.ReleaseOperation, _ registry.ReleasePhase) registry.PhaseResult {
				mu.Lock()
				defer mu.Unlock()
				owners[op.OperationID]++
				return registry.PhaseResult{State: "completed", Code: "ok"}
			}}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-ready
			_, errs[i] = racer.Start(context.Background(), next)
		}()
	}
	close(ready)
	wg.Wait()
	if (errs[0] == nil) == (errs[1] == nil) || len(owners) != 1 {
		t.Fatalf("errors=%v operations with effects=%v", errs, owners)
	}
	ops, err := e.Registry.ListReleases()
	if err != nil || len(ops) != 1 || ops[0].Outcome() != "completed" {
		t.Fatalf("retained: %+v %v", ops, err)
	}
}

func TestForgetAndPruneCommandsWithReservedMissingWorktree(t *testing.T) {
	for _, untouched := range []bool{true, false} {
		reg, linked, _ := linkedReleaseFixture(t, filepath.Join(t.TempDir(), "absent"))
		holder := prepareLinkedRelease(t, reg, linked)
		if !untouched {
			commandLifecycleBegin(t, reg, holder)
		}
		allocation, err := reg.FindForRelease(linked)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(linked); err != nil {
			t.Fatal(err)
		}
		if !untouched {
			free, reserved := splitReserved(reg, []registry.Allocation{allocation, {"worktree": t.TempDir()}})
			if len(free) != 1 || !reflect.DeepEqual(reserved, []registry.ReservedAllocation{{Worktree: linked, OperationID: holder}}) {
				t.Fatalf("free=%v reserved=%+v", free, reserved)
			}
			previous := pruneForce
			pruneForce = true
			t.Cleanup(func() { pruneForce = previous })
			if err := pruneCmd.RunE(pruneCmd, nil); err != nil {
				t.Fatalf("reserved allocation failed the prune: %v", err)
			}
		}
		err = registryForgetCmd.RunE(registryForgetCmd, []string{linked})
		if untouched && err != nil || !untouched && (err == nil || !strings.Contains(err.Error(), holder)) {
			t.Fatalf("untouched=%v forget: %v", untouched, err)
		}
		if left := len(reg.Allocations()); (left == 0) != untouched {
			t.Fatalf("untouched=%v allocations left: %d", untouched, left)
		}
	}
}
