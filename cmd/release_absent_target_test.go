package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/git-treeline/cli/internal/database"
	"github.com/git-treeline/cli/internal/registry"
	"github.com/git-treeline/cli/internal/service"
	"github.com/git-treeline/cli/internal/worktree"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

const releaseAbsentHooksConfig = "project: lifecycle_fixture\nhooks:\n  pre_release:\n    - touch release-hook-ran\ndatabase:\n  adapter: postgresql\n  template: app_template\n"

type releaseAbsentFixture struct {
	executor *releaseExecutor
	driver   *releaseDriver
	intent   registry.ReleaseRequest
	repo     string
	linked   string
}

// newReleaseAbsentFixture is a linked Git worktree holding a tracked PostgreSQL
// allocation whose release was blocked at its first phase by a since-fixed
// preflight rule. The main worktree carries the same .treeline.yml bytes.
func newReleaseAbsentFixture(t *testing.T, config string, dropDB bool) *releaseAbsentFixture {
	t.Helper()
	commandLifecycleEnvironment(t)
	clearPGEnvironment(t)
	repo, linked := releaseSafetyFixture(t)
	for _, root := range []string{repo, linked} {
		if err := os.WriteFile(filepath.Join(root, ".treeline.yml"), []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	reg := registry.New("")
	commandLifecycleAllocate(t, reg, linked)
	if err := reg.Allocate(registry.Allocation{"worktree": linked, "project": "lifecycle_fixture", "database": "app", "databases": []string{"app"}, "database_adapter": "postgresql"}); err != nil {
		t.Fatal(err)
	}
	allocation, err := reg.FindForRelease(linked)
	if err != nil || allocation == nil {
		t.Fatal(err)
	}
	target, err := registry.CaptureReleaseTarget(linked)
	if err != nil || target.Common == nil {
		t.Fatal("target", err)
	}
	plan, err := loadReleaseHookPlan(linked)
	if err != nil {
		t.Fatal(err)
	}
	intent := registry.ReleaseRequest{
		OperationID: uuid.NewString(), Target: target,
		Allocation:     registry.AllocationRef{Kind: "allocated", Generation: registry.GetString(allocation, "allocation_generation")},
		RuntimeBinding: &registry.RuntimeBinding{Kind: "never_started"},
		Policy:         registry.ReleasePolicy{DropDatabases: dropDB, RemoveWorktree: true},
		HooksDigest:    plan.digest(),
	}
	if dropDB {
		intent.DatabaseConfigRevision = commandDatabaseRevision(t, linked)
	}
	hosts := filepath.Join(t.TempDir(), "hosts")
	if err := os.WriteFile(hosts, []byte("127.0.0.1 localhost\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	d := &releaseDriver{registry: reg,
		runtime:   releaseRuntimeAdapter{Registry: reg},
		databases: releaseDatabasesAdapter{Registry: reg},
		hooks: releaseHooksAdapter{Registry: reg, RunHook: func(context.Context, string, string) checkedHookOutcome {
			t.Fatal("a release hook ran")
			return hookUncertain
		}},
		hosts:           releaseHostsAdapter{Registry: reg, Domain: "example.test", Read: func() (service.ManagedHostsSnapshot, error) { return service.ReadManagedHostsStrict(hosts) }},
		validateRemoval: worktree.ValidateRemoval,
		remove: func(context.Context, registry.ReleaseOperation) registry.PhaseResult {
			t.Fatal("worktree removal ran")
			return registry.PhaseResult{}
		},
	}
	e := &releaseExecutor{Registry: reg, Acquire: func(context.Context, []string) (*registry.LifecycleLocks, error) {
		return &registry.LifecycleLocks{}, nil
	}, RunPhase: d.run}
	// The since-fixed rule: refuse at the first gate, as v0.59.2–v0.61.0 did.
	e.Preflight = func(context.Context, registry.ReleaseOperation) (registry.PhaseResult, string) {
		return registry.PhaseResult{State: "blocked", Code: "failed"}, reasonDatabaseUnbound
	}
	op, err := e.Start(context.Background(), intent)
	requireReleaseExecutionCode(t, err, "preflight_blocked")
	if op == nil || op.Phases[0].Name != registry.PhasePreHook || op.Phases[0].State != "blocked" {
		t.Fatalf("not blocked at its first phase: %+v", op)
	}
	e.Preflight = d.preflight
	return &releaseAbsentFixture{executor: e, driver: d, intent: intent, repo: repo, linked: linked}
}

// resume runs the public resume command and returns its raw stdout as well.
func (f *releaseAbsentFixture) resume(t *testing.T) (releaseStatus, string, string, error) {
	t.Helper()
	factory := func(reg *registry.Registry) (*releaseExecutor, error) {
		f.executor.Registry = reg
		return f.executor, nil
	}
	var stdout, stderr bytes.Buffer
	root := &cobra.Command{Use: "fixture", SilenceErrors: true, SilenceUsage: true}
	root.AddCommand(newReleaseResumeCommand(f.executor.Registry.Path, factory))
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetArgs([]string{"resume", f.intent.OperationID})
	err := root.Execute()
	var status releaseStatus
	if decodeErr := json.Unmarshal(stdout.Bytes(), &status); decodeErr != nil {
		t.Fatalf("invalid release response %q: %v", stdout.String(), decodeErr)
	}
	return status, stdout.String(), stderr.String(), err
}

func requireReleaseRetired(t *testing.T, f *releaseAbsentFixture) {
	t.Helper()
	if allocation, err := f.executor.Registry.FindForRelease(f.linked); err != nil || allocation != nil {
		t.Fatal("allocation not retired", err)
	}
	if err := f.executor.Registry.CheckReleaseReservations([]string{f.linked}); err != nil {
		t.Fatal("reservation not cleared", err)
	}
}

func requireReleaseHeld(t *testing.T, f *releaseAbsentFixture) {
	t.Helper()
	if allocation, err := f.executor.Registry.FindForRelease(f.linked); err != nil || allocation == nil {
		t.Fatal("allocation retired on refusal", err)
	}
	if err := f.executor.Registry.CheckReleaseReservations([]string{f.linked}); err == nil {
		t.Fatal("reservation cleared on refusal")
	}
}

func TestReleaseResumeFinishesAbsentTarget(t *testing.T) {
	for _, entry := range []string{"prunable", "pruned"} {
		t.Run(entry, func(t *testing.T) {
			f := newReleaseAbsentFixture(t, releaseDefaultDatabaseConfig, true)
			if err := os.RemoveAll(f.linked); err != nil {
				t.Fatal(err)
			}
			if entry == "pruned" {
				releaseSafetyGit(t, f.repo, "worktree", "prune")
			}
			fake := &releaseDatabaseFake{}
			f.driver.databases.NewAdapter = func(name string, args []string) (database.Adapter, error) {
				if name != "postgresql" || len(args) != 0 {
					t.Fatalf("connection not bound to the captured config: %s %q", name, args)
				}
				return fake, nil
			}
			status, _, stderr, err := f.resume(t)
			if err != nil || status.Outcome != "completed" || status.Operation == nil {
				t.Fatalf("resume %+v %v", status, err)
			}
			if stderr != "gtl: release notice: target_absent: "+releaseNoticeText[reasonTargetAbsent]+"\n" {
				t.Fatalf("stderr %q", stderr)
			}
			if !reflect.DeepEqual(fake.drops, []string{"app"}) {
				t.Fatalf("drops %q", fake.drops)
			}
			for _, phase := range status.Operation.Phases {
				if phase.State != "completed" || phase.Code != "ok" {
					t.Fatalf("phase %+v", phase)
				}
			}
			requireReleaseRetired(t, f)
			if _, err := os.Lstat(f.linked); !os.IsNotExist(err) {
				t.Fatal("absent target recreated", err)
			}
		})
	}
}

func TestReleaseResumeAbsentTargetSkipsConfiguredHooksWithNotice(t *testing.T) {
	f := newReleaseAbsentFixture(t, releaseAbsentHooksConfig, true)
	if err := os.RemoveAll(f.linked); err != nil {
		t.Fatal(err)
	}
	fake := &releaseDatabaseFake{}
	f.driver.databases.NewAdapter = func(string, []string) (database.Adapter, error) { return fake, nil }
	status, _, stderr, err := f.resume(t)
	if err != nil || status.Outcome != "completed" {
		t.Fatalf("resume %+v %v", status, err)
	}
	if stderr != "gtl: release notice: target_absent_hooks_skipped: "+releaseNoticeText[reasonTargetAbsentHooks]+"\n" {
		t.Fatalf("stderr %q", stderr)
	}
	if !reflect.DeepEqual(fake.drops, []string{"app"}) {
		t.Fatalf("drops %q", fake.drops)
	}
	for _, root := range []string{f.repo, f.linked} {
		if _, err := os.Stat(filepath.Join(root, "release-hook-ran")); !os.IsNotExist(err) {
			t.Fatal("hook ran elsewhere", err)
		}
	}
	requireReleaseRetired(t, f)
}

func TestReleaseResumeAbsentTargetWithoutDropLeavesDatabase(t *testing.T) {
	f := newReleaseAbsentFixture(t, releaseDefaultDatabaseConfig, false)
	if err := os.RemoveAll(f.linked); err != nil {
		t.Fatal(err)
	}
	f.driver.databases.NewAdapter = func(string, []string) (database.Adapter, error) {
		t.Fatal("database bound without a requested drop")
		return nil, nil
	}
	status, _, _, err := f.resume(t)
	if err != nil || status.Outcome != "completed" {
		t.Fatalf("resume %+v %v", status, err)
	}
	for _, phase := range status.Operation.Phases {
		if phase.Name == registry.PhaseDatabases {
			t.Fatal("database phase added")
		}
	}
	requireReleaseRetired(t, f)
}

func TestReleaseResumeAbsentTargetRefusesPGEnvironment(t *testing.T) {
	f := newReleaseAbsentFixture(t, releaseDefaultDatabaseConfig, true)
	if err := os.RemoveAll(f.linked); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PGHOST", "never-print-this-value")
	status, _, stderr, err := f.resume(t)
	if err == nil || status.Outcome != "preflight_blocked" {
		t.Fatalf("resume %+v %v", status, err)
	}
	if stderr != "gtl: release refused: pg_environment: "+releaseReasonText[reasonPGEnvironment]+"\n" {
		t.Fatalf("stderr %q", stderr)
	}
	requireReleaseHeld(t, f)
}

func TestReleaseResumeAbsentTargetRefusesChangedMainConfig(t *testing.T) {
	f := newReleaseAbsentFixture(t, releaseDefaultDatabaseConfig, true)
	if err := os.RemoveAll(f.linked); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.repo, ".treeline.yml"), []byte(releaseDefaultDatabaseConfig+"  host: elsewhere\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.driver.databases.NewAdapter = func(string, []string) (database.Adapter, error) {
		t.Fatal("database bound to a different config")
		return nil, nil
	}
	status, _, stderr, err := f.resume(t)
	if err == nil || status.Outcome != "preflight_blocked" || status.Operation.Phases[0].Code != "config_changed" {
		t.Fatalf("resume %+v %v", status, err)
	}
	if stderr != "gtl: release refused: target_absent_config: "+releaseReasonText[reasonTargetAbsentConfig]+"\n" {
		t.Fatalf("stderr %q", stderr)
	}
	requireReleaseHeld(t, f)
}

func TestReleaseResumeRefusesTargetThatIsNotAbsent(t *testing.T) {
	for _, change := range []string{"replaced directory", "symlink", "locked entry"} {
		t.Run(change, func(t *testing.T) {
			f := newReleaseAbsentFixture(t, releaseDefaultDatabaseConfig, true)
			if change == "locked entry" {
				releaseSafetyGit(t, f.repo, "worktree", "lock", f.linked)
			}
			if err := os.RemoveAll(f.linked); err != nil {
				t.Fatal(err)
			}
			switch change {
			case "replaced directory":
				if err := os.Mkdir(f.linked, 0o700); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				if err := os.Symlink(filepath.Join(f.repo, "missing"), f.linked); err != nil {
					t.Fatal(err)
				}
			}
			f.driver.databases.NewAdapter = func(string, []string) (database.Adapter, error) {
				t.Fatal("database bound for a target that is not absent")
				return nil, nil
			}
			before, err := os.ReadFile(f.executor.Registry.Path)
			if err != nil {
				t.Fatal(err)
			}
			status, stdout, stderr, err := f.resume(t)
			if err == nil || status.Outcome != "phase_refused" {
				t.Fatalf("resume %+v %v", status, err)
			}
			retained, _ := f.executor.Registry.GetRelease(f.intent.OperationID)
			var want bytes.Buffer
			if err := json.NewEncoder(&want).Encode(releaseStatus{Schema: 1, OperationID: f.intent.OperationID, Outcome: "phase_refused", Operation: retained}); err != nil {
				t.Fatal(err)
			}
			if stdout != want.String() {
				t.Fatalf("stdout changed: %s", stdout)
			}
			if stderr != "gtl: release refused: target_changed: "+releaseReasonText[reasonTargetChanged]+"\n" {
				t.Fatalf("stderr %q", stderr)
			}
			if after, err := os.ReadFile(f.executor.Registry.Path); err != nil || !bytes.Equal(before, after) {
				t.Fatal("refusal changed the registry", err)
			}
			requireReleaseHeld(t, f)
		})
	}
}

func TestPruneLeavesAllocationHeldByRelease(t *testing.T) {
	f := newReleaseAbsentFixture(t, releaseDefaultDatabaseConfig, true)
	if err := os.RemoveAll(f.linked); err != nil {
		t.Fatal(err)
	}
	reg := f.executor.Registry
	gone := filepath.Join(filepath.Dir(f.linked), "never-created")
	if err := reg.Allocate(registry.Allocation{"worktree": gone, "project": "other"}); err != nil {
		t.Fatal(err)
	}
	candidates := prunableAllocations(reg)
	if len(candidates) != 1 || registry.GetString(candidates[0], "worktree") != gone {
		t.Fatalf("preview %+v", candidates)
	}
	if id := reg.ReleaseHolding(registry.Allocation{"worktree": f.linked}); id != f.intent.OperationID {
		t.Fatalf("holder %q", id)
	}
	count, err := reg.Prune()
	if err != nil || count != 1 {
		t.Fatalf("prune %d %v", count, err)
	}
	requireReleaseHeld(t, f)
	f.driver.databases.NewAdapter = func(string, []string) (database.Adapter, error) { return &releaseDatabaseFake{}, nil }
	if status, _, _, err := f.resume(t); err != nil || status.Outcome != "completed" {
		t.Fatalf("resume after prune %+v %v", status, err)
	}
	requireReleaseRetired(t, f)
}
