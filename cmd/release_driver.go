package cmd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/git-treeline/cli/internal/allocator"
	"github.com/git-treeline/cli/internal/config"
	"github.com/git-treeline/cli/internal/devresources"
	"github.com/git-treeline/cli/internal/format"
	"github.com/git-treeline/cli/internal/proxy"
	"github.com/git-treeline/cli/internal/registry"
	"github.com/git-treeline/cli/internal/runtimeowner"
	"github.com/git-treeline/cli/internal/service"
	"github.com/git-treeline/cli/internal/setup"
	"github.com/git-treeline/cli/internal/supervisor"
	"github.com/git-treeline/cli/internal/worktree"
)

type releaseDriver struct {
	registry        *registry.Registry
	runtime         releaseRuntimeAdapter
	databases       releaseDatabasesAdapter
	hooks           releaseHooksAdapter
	hosts           releaseHostsAdapter
	skipHosts       bool
	checkHosts      func(service.ManagedHostsSnapshot) error
	validateRemoval func(string) (string, error)
	remove          func(context.Context, registry.ReleaseOperation) registry.PhaseResult
}

func validateManagedDevRelease(op registry.ReleaseOperation) error {
	if !devresources.Active() {
		return nil
	}
	if err := validateManagedDevRetainedTarget(op.Target); err != nil {
		return err
	}
	if op.HooksDigest != (releaseHookPlan{}).digest() {
		return errors.New("managed dev release hooks are unavailable")
	}
	if op.Snapshot == nil {
		if op.Allocation.Kind != "unallocated" {
			return errors.New("managed dev release allocation unavailable")
		}
		if _, err := devresources.Check(); err != nil {
			return errors.New("managed dev release policy unavailable")
		}
		if _, err := os.Stat(op.Target.Path); err == nil {
			return setup.ValidateManagedDevProject(op.Target.Path, op.Target.Path, config.LoadProjectConfigReadOnlyQuiet(op.Target.Path))
		} else if !os.IsNotExist(err) || remainingReleasePhase(op, registry.PhaseWorktree) {
			return errors.New("managed dev release target unavailable")
		}
		return nil
	}
	snapshot := op.Snapshot
	allocation := registry.Allocation{
		"worktree":         op.Target.Path,
		"project":          snapshot.Project,
		"branch":           snapshot.Branch,
		"main_worktree":    snapshot.MainWorktree,
		"ports":            snapshot.Ports,
		"database_adapter": snapshot.DatabaseAdapter,
		"databases":        snapshot.Databases,
	}
	if len(snapshot.Databases) > 0 {
		allocation["database"] = snapshot.Databases[0]
	}
	if snapshot.RedisDB != nil {
		allocation["redis_db"] = *snapshot.RedisDB
	}
	policy, err := devresources.Check()
	if err != nil || policy == nil {
		return errors.New("managed dev release policy unavailable")
	}
	if err := policy.ValidateAllocation(map[string]any(allocation)); err != nil {
		return err
	}
	current, err := registry.New("").FindForRelease(op.Target.Path)
	if err != nil {
		return err
	}
	if current != nil {
		if registry.GetString(current, "allocation_generation") != op.Allocation.Generation {
			return errors.New("managed dev release allocation changed")
		}
		if err := policy.ValidateAllocation(map[string]any(current)); err != nil {
			return err
		}
		if registry.GetString(current, "database_adapter") != snapshot.DatabaseAdapter ||
			!slices.Equal(registry.ExtractDatabases(current), snapshot.Databases) ||
			(current["main_worktree"] == true) != snapshot.MainWorktree ||
			registry.GetString(current, "project") != snapshot.Project ||
			registry.GetString(current, "branch") != snapshot.Branch ||
			!slices.Equal(registry.ExtractPorts(current), snapshot.Ports) {
			return errors.New("managed dev release snapshot changed")
		}
	} else if remainingReleasePhase(op, registry.PhaseAllocation) {
		return errors.New("managed dev release allocation proof unavailable")
	}
	if _, err := os.Stat(op.Target.Path); err == nil {
		pc := config.LoadProjectConfigReadOnlyQuiet(op.Target.Path)
		if err := setup.ValidateManagedDevProject(op.Target.Path, op.Target.Path, pc); err != nil {
			return err
		}
		if err := allocator.ValidateManagedDevDatabaseBinding(pc, allocation); err != nil {
			return err
		}
		// Redis prefixes are allocation metadata, absent from cleanup snapshots.
		// Revalidate the live binding; after retirement no Redis effect remains.
		if current != nil {
			if err := devresources.ValidateRedisBinding(pc, map[string]any(current)); err != nil {
				return err
			}
		}
		if pc.DatabaseAdapter() == "sqlite" {
			for _, name := range snapshot.Databases {
				if err := devresources.ValidateSQLiteFile(op.Target.Path, name); err != nil {
					return err
				}
				if _, err := os.Lstat(filepath.Join(op.Target.Path, name) + "-journal"); !os.IsNotExist(err) {
					return errors.New("managed dev release SQLite journal unavailable for cleanup")
				}
			}
		}
	} else if !os.IsNotExist(err) || remainingReleasePhase(op, registry.PhaseWorktree) {
		return errors.New("managed dev release target unavailable")
	} else if op.Policy.DropDatabases {
		for _, phase := range op.Phases {
			if phase.Name == registry.PhaseDatabases && phase.State == "completed" {
				return nil
			}
		}
		return errors.New("managed dev release database cleanup incomplete")
	}
	return nil
}

func validateManagedDevRetainedTarget(target registry.TargetIdentity) error {
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return errors.New("managed dev workspace root unavailable")
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil {
		return errors.New("managed dev workspace root unavailable")
	}
	root := filepath.Join(home, ".treeline-dev", "workspaces")
	canonicalRoot, err := registry.CanonicalLifecycleTarget(root)
	if err != nil || canonicalRoot != root {
		return errors.New("managed dev workspace root unavailable")
	}
	contained := func(path string) bool {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path {
			return false
		}
		canonical, err := registry.CanonicalLifecycleTarget(path)
		return err == nil && canonical == path && strings.HasPrefix(path, root+string(filepath.Separator))
	}
	if !contained(target.Path) {
		return errors.New("managed dev release target outside disposable workspace")
	}
	if target.Common != nil && !contained(target.Common.Path) {
		return errors.New("managed dev release Git metadata outside disposable workspace")
	}
	return nil
}

func productionReleaseExecutor(reg *registry.Registry) (*releaseExecutor, error) {
	d, err := productionReleaseDriver(reg)
	if err != nil {
		return nil, err
	}
	return &releaseExecutor{Registry: reg, Preflight: d.preflight, RunPhase: d.run, RecoverSupervisor: func(ctx context.Context, op registry.ReleaseOperation) bool { return d.runtimeFor(op).Recover(ctx, op) }}, nil
}

func productionReleaseDriver(reg *registry.Registry) (*releaseDriver, error) {
	if appManagedDev() && appManagedDevHome() != nil {
		return nil, releaseRefusal("config_unavailable")
	}
	uc := config.LoadUserConfig("")
	if uc.LoadError() != nil || !releaseHostsDomainValid(uc.RouterDomain()) {
		return nil, releaseRefusal("config_unavailable")
	}
	d := &releaseDriver{registry: reg, databases: releaseDatabasesAdapter{Registry: reg}, hooks: releaseHooksAdapter{Registry: reg, RunHook: RunCheckedHook}, hosts: releaseHostsAdapter{Registry: reg, Domain: uc.RouterDomain()}, checkHosts: service.CheckManagedHostsWrite, validateRemoval: worktree.ValidateRemoval, remove: releaseWorktreePhase}
	d.skipHosts = appManagedDev() && uc.RouterMode() == config.RouterModeDisabled
	d.runtime = releaseRuntimeAdapter{Registry: reg, Probe: func(ctx context.Context, owner runtimeowner.Owner) bool {
		return ctx.Err() == nil && runtimeowner.VerifyOwner(owner)
	}}
	return d, nil
}

func (d *releaseDriver) runtimeFor(op registry.ReleaseOperation) releaseRuntimeAdapter {
	a := d.runtime
	if a.Outcomes == nil {
		a.Outcomes = runtimeOutcomeStore(supervisor.SocketPath(op.Target.Path))
	}
	if a.Shutdown == nil {
		a.Shutdown = func(ctx context.Context, generation, operation string) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return supervisor.ShutdownSettledGeneration(supervisor.SocketPath(op.Target.Path), generation, operation, 30*time.Second)
		}
	}
	return a
}

func remainingReleasePhase(op registry.ReleaseOperation, name registry.ReleasePhase) bool {
	for _, p := range op.Phases {
		if p.Name == name {
			return p.State != "completed"
		}
	}
	return false
}

// preflight returns the gate result and, when it refuses, a reason code (the
// reason* constants) naming why. The code is printed, never recorded: the receipt keeps its codes.
func (d *releaseDriver) preflight(ctx context.Context, op registry.ReleaseOperation) (registry.PhaseResult, string) {
	blocked := registry.PhaseResult{State: "blocked", Code: "failed"}
	if err := validateManagedDevRelease(op); err != nil {
		return blocked, reasonManagedDev
	}
	if ctx.Err() != nil {
		return blocked, reasonCancelled
	}
	if d.registry == nil {
		return blocked, reasonUnconfigured
	}
	absent, configRoot := false, ""
	if registry.VerifyReleaseTarget(op.Target) != nil {
		var ok bool
		if configRoot, ok = absentReleaseTarget(op); !ok {
			return blocked, reasonTargetChanged
		}
		absent = true
	}
	current, err := d.registry.GetRelease(op.OperationID)
	if err != nil || current == nil || !reflect.DeepEqual(*current, op) {
		return blocked, reasonOperationChanged
	}
	notice := ""
	if absent {
		notice = reasonTargetAbsent
		if op.HooksDigest != (releaseHookPlan{}).digest() {
			notice = reasonTargetAbsentHooks
		}
	}
	if remainingReleasePhase(op, registry.PhaseWorktree) && !absent {
		if d.validateRemoval == nil {
			return blocked, reasonUnconfigured
		}
		if _, err := d.validateRemoval(op.Target.Path); err != nil {
			return registry.PhaseResult{State: "blocked", Code: "identity_changed"}, reasonRemovalRefused
		}
	}
	if op.Allocation.Kind == "unallocated" {
		return registry.PhaseResult{State: "completed", Code: "ok"}, notice
	}
	if op.Snapshot == nil || op.RuntimeBinding == nil {
		return blocked, reasonAllocationChanged
	}
	if !absent && (remainingReleasePhase(op, registry.PhasePreHook) || remainingReleasePhase(op, registry.PhasePostHook)) {
		plan, err := loadReleaseHookPlan(op.Target.Path)
		if err != nil || plan.digest() != op.HooksDigest {
			return registry.PhaseResult{State: "blocked", Code: "config_changed"}, reasonHooksChanged
		}
		if (len(plan.pre) > 0 || len(plan.post) > 0) && d.hooks.RunHook == nil {
			return blocked, reasonUnconfigured
		}
	}
	if remainingReleasePhase(op, registry.PhaseSupervisor) && op.RuntimeBinding.Kind != "never_started" {
		a := d.runtimeFor(op)
		record, ok := a.record(ctx, op)
		if !ok || record.Owner == nil {
			return blocked, reasonSupervisor
		}
		if record.State != runtimeowner.Completed && (record.State != runtimeowner.Owned || a.Probe == nil || !a.Probe(ctx, *record.Owner)) {
			return blocked, reasonSupervisor
		}
	}
	if remainingReleasePhase(op, registry.PhaseDatabases) {
		keep, err := d.databases.survivors(op)
		if err != nil {
			return blocked, reasonAllocationChanged
		}
		root := op.Target.Path
		if absent {
			if op.Snapshot.DatabaseAdapter == "sqlite" {
				return blocked, reasonTargetAbsentSQLite
			}
			if root = configRoot; root == "" {
				return registry.PhaseResult{State: "blocked", Code: "config_changed"}, reasonTargetAbsentConfig
			}
		}
		_, err = format.DropDatabasesChecked(ctx, root, *op.Snapshot, keep, format.DatabaseCleanupCheck{ConfigRevision: op.DatabaseConfigRevision, ValidateOnly: true, NewAdapter: d.databases.NewAdapter, BeforeDrop: func() error {
			if !releaseTargetUnchanged(op, absent) {
				return errors.New("target changed")
			}
			return validateManagedDevRelease(op)
		}})
		if err != nil {
			if errors.Is(err, format.ErrDatabaseCleanupConfig) {
				if absent {
					return registry.PhaseResult{State: "blocked", Code: "config_changed"}, reasonTargetAbsentConfig
				}
				return registry.PhaseResult{State: "blocked", Code: "config_changed"}, reasonConfigChanged
			}
			return blocked, databaseCleanupReason(err)
		}
	}
	if !d.skipHosts && remainingReleasePhase(op, registry.PhaseHosts) {
		domain := strings.ToLower(d.hosts.Domain)
		if !releaseHostsDomainValid(domain) {
			return registry.PhaseResult{State: "blocked", Code: "config_changed"}, reasonManagedHosts
		}
		desired, err := d.hosts.desiredExcluding(domain, &op)
		if err != nil {
			return blocked, reasonManagedHosts
		}
		read := d.hosts.Read
		if read == nil {
			read = func() (service.ManagedHostsSnapshot, error) { return service.ReadManagedHostsStrict("") }
		}
		snapshot, err := read()
		if err != nil {
			return blocked, reasonManagedHosts
		}
		released := strings.ToLower(proxy.RouteKey(op.Snapshot.Project, op.Snapshot.Branch) + "." + domain)
		// Unknown managed aliases may reflect changed routing configuration.
		// Do not certify cleanup using a newly selected domain after restart.
		managed := normalizedReleaseHosts(snapshot.Hostnames())
		for _, host := range managed {
			if host != released && !slices.Contains(desired, host) {
				return registry.PhaseResult{State: "blocked", Code: "config_changed"}, reasonManagedHosts
			}
		}
		if op.Snapshot.Project != "" && slices.Contains(managed, released) && !slices.Equal(managed, desired) {
			if d.checkHosts == nil {
				return blocked, reasonUnconfigured
			}
			if err := d.checkHosts(snapshot); err != nil {
				if errors.Is(err, service.ErrHostsPrivilegeRequired) {
					return registry.PhaseResult{State: "blocked", Code: "privilege_required"}, reasonHostsPrivilege
				}
				return blocked, reasonManagedHosts
			}
		}
	}
	return registry.PhaseResult{State: "completed", Code: "ok"}, notice
}

// absentReleaseTarget reports whether a retained target no longer exists at
// all, rather than having been replaced (registry.VerifyAbsentReleaseTarget).
// It returns the primary worktree, whose config may stand in for the target's
// only when its bytes match the retained database revision.
func absentReleaseTarget(op registry.ReleaseOperation) (string, bool) {
	primary, err := registry.VerifyAbsentReleaseTarget(op.Target)
	return primary, err == nil
}

// releaseTargetUnchanged rechecks the target as the preflight found it: still
// the captured directory, or, for an absent target, still absent.
func releaseTargetUnchanged(op registry.ReleaseOperation, absent bool) bool {
	if absent {
		_, ok := absentReleaseTarget(op)
		return ok
	}
	return registry.VerifyReleaseTarget(op.Target) == nil
}

// releaseTargetPresentOrAbsent admits the captured directory or no directory
// at all. The supervisor stop is bound to the exact runtime generation, whose
// process can outlive its directory; a replaced directory still refuses.
func releaseTargetPresentOrAbsent(op registry.ReleaseOperation) bool {
	if registry.VerifyReleaseTarget(op.Target) == nil {
		return true
	}
	_, ok := absentReleaseTarget(op)
	return ok
}

func (d *releaseDriver) run(ctx context.Context, op registry.ReleaseOperation, phase registry.ReleasePhase) registry.PhaseResult {
	if err := validateManagedDevRelease(op); err != nil {
		return registry.PhaseResult{State: "blocked", Code: "failed"}
	}
	if registry.VerifyReleaseTarget(op.Target) != nil {
		if configRoot, ok := absentReleaseTarget(op); ok {
			return d.runAbsent(ctx, op, phase, configRoot)
		}
	}
	switch phase {
	case registry.PhasePreHook, registry.PhasePostHook:
		return d.hooks.Run(ctx, op, phase)
	case registry.PhaseSupervisor:
		return d.runtimeFor(op).Run(ctx, op)
	case registry.PhaseDatabases:
		return d.databases.Run(ctx, op)
	case registry.PhaseHosts:
		if d.skipHosts {
			return registry.PhaseResult{State: "completed", Code: "ok"}
		}
		return d.hosts.Run(ctx, op)
	case registry.PhaseWorktree:
		if d.remove != nil {
			return d.remove(ctx, op)
		}
	}
	return registry.PhaseResult{State: "blocked", Code: "failed"}
}

// runAbsent runs a phase for a target that no longer exists. Hooks cannot run
// without their directory and removal has nothing left to remove: both are
// recorded completed/ok, the only values the receipt contract has, and the
// preflight notice says so. The supervisor stop, database drop, retirement and
// hosts update do not need the directory and run as requested.
func (d *releaseDriver) runAbsent(ctx context.Context, op registry.ReleaseOperation, phase registry.ReleasePhase, configRoot string) registry.PhaseResult {
	switch phase {
	case registry.PhasePreHook, registry.PhasePostHook, registry.PhaseWorktree:
		if ctx.Err() != nil {
			return registry.PhaseResult{State: "blocked", Code: "failed"}
		}
		return registry.PhaseResult{State: "completed", Code: "ok"}
	case registry.PhaseSupervisor:
		return d.runtimeFor(op).Run(ctx, op)
	case registry.PhaseDatabases:
		if op.Snapshot == nil || op.Snapshot.DatabaseAdapter == "sqlite" || configRoot == "" {
			return registry.PhaseResult{State: "blocked", Code: "failed"}
		}
		return d.databases.runAt(ctx, op, configRoot, true)
	case registry.PhaseHosts:
		if d.skipHosts {
			return registry.PhaseResult{State: "completed", Code: "ok"}
		}
		return d.hosts.Run(ctx, op)
	}
	return registry.PhaseResult{State: "blocked", Code: "failed"}
}
