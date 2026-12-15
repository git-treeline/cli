// Package allocator provides resource allocation for git worktrees.
// It manages port assignment, database name generation, and Redis
// isolation (via database numbers or key prefixes) to enable parallel
// development environments.
package allocator

import (
	"fmt"
	"net"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/git-treeline/cli/internal/config"
	"github.com/git-treeline/cli/internal/devresources"
	"github.com/git-treeline/cli/internal/interpolation"
	"github.com/git-treeline/cli/internal/registry"
	"github.com/git-treeline/cli/internal/supervisor"
)

// Allocator manages resource allocation using user and project configuration.
// It tracks used resources via the registry to avoid conflicts between worktrees.
type Allocator struct {
	UserConfig    *config.UserConfig
	ProjectConfig *config.ProjectConfig
	Registry      *registry.Registry
	// FreshTarget and FreshLocks are provided only by the supported creation
	// sequence, immediately after creating a previously absent worktree.
	FreshTarget *registry.TargetIdentity
	FreshLocks  *registry.LifecycleLocks
	ReuseOnly   bool
	// SupervisorLive reports whether the given worktree has its own live
	// supervisor (its control socket responds). Used during reuse so a busy
	// allocated port held by the worktree's own dev server isn't mistaken for a
	// foreign squatter. Injectable for tests; nil falls back to a socket probe.
	SupervisorLive func(worktreePath string) bool
	// PortFree performs the final listener check. Tests inject it so managed-dev
	// policy fixtures never inspect or bind the real reserved pool.
	PortFree func(port int) bool
	// DryRun selects resources against the current registry snapshot without
	// persisting them (for previewing an allocation). When false, a new-worktree
	// allocation is chosen and written atomically inside the registry lock.
	DryRun bool
}

// supervisorResponding probes the worktree's supervisor control socket. It is
// the default SupervisorLive implementation: a response (of any kind) means the
// worktree owns whatever is listening on its allocated ports.
func supervisorResponding(worktreePath string) bool {
	_, err := supervisor.Send(supervisor.SocketPath(worktreePath), "status")
	return err == nil
}

func (al *Allocator) hasLiveSupervisor(worktreePath string) bool {
	if al.SupervisorLive != nil {
		return al.SupervisorLive(worktreePath)
	}
	return supervisorResponding(worktreePath)
}

func (al *Allocator) portFree(port int) bool {
	if al.PortFree != nil {
		return al.PortFree(port)
	}
	return IsPortFree(port)
}

// Allocation represents the resources assigned to a worktree including
// ports, database name, and Redis configuration. Reused is true when
// an existing allocation was found rather than creating a new one.
type Allocation struct {
	Project      string
	Worktree     string
	WorktreeName string
	Branch       string
	Port         int
	Ports        []int
	Databases    []string
	// ExtraKeys names the auxiliary databases of a map-form database.extra,
	// aligned with Databases[1:]. Empty for the positional list form, whose
	// extras are addressed as {database_N} instead.
	ExtraKeys       []string
	DatabaseAdapter string
	RedisDB         int
	RedisPrefix     string
	// MainWorktree marks the main repo's allocation, whose primary database
	// IS the template. Persisted so teardown can protect the clone source
	// even when the config's template name has since changed.
	MainWorktree bool
	Reused       bool
	// RedisMoved is true when a reused allocation was moved off the shared
	// db0 onto its own Redis database during this run (or, in a dry run, would
	// be), so the caller can say that REDIS_URL changes under any server still
	// running on the old one.
	RedisMoved bool
}

// PrimaryDatabase returns the first database in the allocation — the one
// cloned from database.template — or "" when the project has no database.
func (a *Allocation) PrimaryDatabase() string {
	if len(a.Databases) == 0 {
		return ""
	}
	return a.Databases[0]
}

// ExtraDatabases pairs each named auxiliary database with its rendered name.
// Returns nil when the project uses the positional list form, or when the
// keys and rendered names have fallen out of alignment (a config edit between
// allocation and read), in which case the positional list stays authoritative.
func (a *Allocation) ExtraDatabases() map[string]string {
	if len(a.ExtraKeys) == 0 || len(a.Databases) != len(a.ExtraKeys)+1 {
		return nil
	}
	out := make(map[string]string, len(a.ExtraKeys))
	for i, key := range a.ExtraKeys {
		out[key] = a.Databases[i+1]
	}
	return out
}

func (a *Allocation) ToRegistryEntry() registry.Allocation {
	entry := registry.Allocation{
		"project":          a.Project,
		"worktree":         a.Worktree,
		"worktree_name":    a.WorktreeName,
		"branch":           a.Branch,
		"port":             a.Port,
		"ports":            intsToAny(a.Ports),
		"database":         a.PrimaryDatabase(),
		"database_adapter": a.DatabaseAdapter,
	}

	for i, p := range a.Ports {
		entry[fmt.Sprintf("port_%d", i+1)] = p
	}

	// `database` stays written as the primary alone so older gtl binaries
	// sharing the registry can still drop it; `databases` carries the full list.
	if len(a.Databases) > 0 {
		dbs := make([]any, len(a.Databases))
		for i, name := range a.Databases {
			dbs[i] = name
		}
		entry["databases"] = dbs
	}

	// The named form is written alongside `databases`, never instead of it:
	// older gtl binaries sharing this registry only know the ordered array.
	if extras := a.ExtraDatabases(); extras != nil {
		named := make(map[string]any, len(extras))
		for k, v := range extras {
			named[k] = v
		}
		entry["database_extra"] = named
	}

	if a.MainWorktree {
		entry["main_worktree"] = true
	}

	if a.RedisDB > 0 {
		entry["redis_db"] = a.RedisDB
		entry["redis_prefix"] = nil
	} else {
		entry["redis_db"] = nil
		entry["redis_prefix"] = a.RedisPrefix
	}

	return entry
}

func (a *Allocation) ToInterpolationMap() interpolation.Allocation {
	m := interpolation.Allocation{
		"port":          a.Port,
		"ports":         a.Ports,
		"database":      a.PrimaryDatabase(),
		"worktree_name": a.WorktreeName,
		"branch":        a.Branch,
	}
	if a.RedisDB > 0 {
		m["redis_db"] = a.RedisDB
	}
	if a.RedisPrefix != "" {
		m["redis_prefix"] = a.RedisPrefix
	}
	if len(a.Databases) > 0 {
		m["databases"] = a.Databases
	}
	if extras := a.ExtraDatabases(); extras != nil {
		m["database_extra"] = extras
	}
	for i, p := range a.Ports {
		m[fmt.Sprintf("port_%d", i+1)] = p
	}
	return m
}

func New(uc *config.UserConfig, pc *config.ProjectConfig, reg *registry.Registry) *Allocator {
	return &Allocator{UserConfig: uc, ProjectConfig: pc, Registry: reg}
}

// Allocate returns an allocation for the given worktree. If an existing
// allocation is found in the registry, it is reused (idempotent). Otherwise
// a new allocation is created. When mainWorktree is true, base resources
// (port_base, template DB) are returned directly. Redis prefixes on main
// remain absent except for opted-in managed-dev fixtures.
// Branch is optional — when provided, enables branch-specific port reservations.
func (al *Allocator) Allocate(worktreePath, worktreeName string, mainWorktree bool, branch ...string) (*Allocation, error) {
	if err := al.validatePortConfig(); err != nil {
		return nil, err
	}

	var b string
	if len(branch) > 0 {
		b = branch[0]
	}
	var devPolicy *devresources.Policy
	if devresources.Active() {
		var err error
		fresh := config.LoadProjectConfigReadOnlyQuiet(al.ProjectConfig.ProjectRoot)
		if err := devresources.ValidateProject(fresh); err != nil {
			return nil, fmt.Errorf("validating app-managed dev project: %w", err)
		}
		al.ProjectConfig = fresh
		if requested, err := devresources.RedisRequested(fresh); err != nil || requested && (al.UserConfig.RedisStrategy() != "prefixed" || al.UserConfig.RedisURL() != devresources.RedisURL) {
			return nil, fmt.Errorf("app-managed dev Redis requires the default local prefixed configuration")
		}
		if _, err := devresources.RedisPrefix(fresh, worktreePath); err != nil {
			return nil, err
		}
		devPolicy, err = devresources.Check()
		if err != nil {
			return nil, fmt.Errorf("validating app-managed dev resources: %w", err)
		}
		if _, err := devPolicy.Ports(al.ProjectConfig.Project(), b, mainWorktree, al.ProjectConfig.PortsNeeded()); err != nil {
			return nil, err
		}
	}
	if al.FreshTarget != nil || al.FreshLocks != nil {
		if al.FreshTarget == nil || al.FreshLocks == nil || al.DryRun || mainWorktree || al.FreshTarget.Path != worktreePath {
			return nil, fmt.Errorf("invalid fresh allocation context")
		}
	} else if existing, err := al.reuseExisting(worktreePath, worktreeName, mainWorktree, b, devPolicy); err != nil {
		return nil, err
	} else if existing != nil {
		return al.requireRedisDatabase(existing, devPolicy)
	}
	if al.ReuseOnly {
		return nil, fmt.Errorf("retained allocation cannot be reused without resource changes")
	}
	if mainWorktree {
		return al.allocateMain(worktreePath, worktreeName, b)
	}
	return al.allocateNew(worktreePath, worktreeName, b)
}

func (al *Allocator) validatePortConfig() error {
	base := al.UserConfig.PortBase()
	routerPort := al.UserConfig.RouterPort()

	if base == routerPort {
		return fmt.Errorf(
			"port.base (%d) conflicts with router.port (%d)\n\n"+
				"  The router needs its own port to proxy traffic. Set a different base:\n"+
				"    gtl config set port.base %d",
			base, routerPort, routerPort+1)
	}
	return nil
}

func (al *Allocator) reuseExisting(worktreePath, worktreeName string, mainWorktree bool, branch string, devPolicy *devresources.Policy) (*Allocation, error) {
	entry := al.Registry.Find(worktreePath)
	if entry == nil {
		return nil, nil
	}
	if al.ReuseOnly && (mainWorktree || entry["main_worktree"] == true || registry.GetString(entry, "project") != al.ProjectConfig.Project() || registry.GetString(entry, "branch") != branch ||
		!slices.Equal(registry.ExtractDatabases(entry), ExpectedDatabases(al.ProjectConfig, worktreeName, false)) ||
		!slices.Equal(registry.ExtractExtraDatabaseKeys(entry), al.extraKeysFor(ExpectedDatabases(al.ProjectConfig, worktreeName, false))) ||
		devPolicy == nil && registry.GetString(entry, "database_adapter") != al.ProjectConfig.DatabaseAdapter()) {
		return nil, fmt.Errorf("retained allocation no longer matches project configuration")
	}
	if devPolicy != nil {
		if err := devPolicy.ValidateAllocation(map[string]any(entry)); err != nil {
			return nil, fmt.Errorf("refusing retained app-managed dev allocation: %w", err)
		}
		if err := ValidateManagedDevResourceBinding(al.ProjectConfig, entry); err != nil {
			return nil, err
		}
		expected, err := devPolicy.Ports(al.ProjectConfig.Project(), branch, mainWorktree, al.ProjectConfig.PortsNeeded())
		if err != nil || registry.GetString(entry, "project") != al.ProjectConfig.Project() ||
			registry.GetString(entry, "branch") != branch || entry["main_worktree"] == true != mainWorktree ||
			!slices.Equal(registry.ExtractPorts(entry), expected) {
			return nil, fmt.Errorf("refusing retained app-managed dev allocation: project, branch, or port mapping changed")
		}
	}

	ports := registry.ExtractPorts(entry)
	if len(ports) == 0 {
		if devPolicy != nil {
			return nil, fmt.Errorf("refusing retained app-managed dev allocation: invalid ports")
		}
		return nil, nil
	}

	alloc := &Allocation{
		Project:         registry.GetString(entry, "project"),
		Worktree:        worktreePath,
		WorktreeName:    worktreeName,
		Branch:          registry.GetString(entry, "branch"),
		Port:            ports[0],
		Ports:           ports,
		Databases:       registry.ExtractDatabases(entry),
		ExtraKeys:       registry.ExtractExtraDatabaseKeys(entry),
		DatabaseAdapter: registry.GetString(entry, "database_adapter"),
		MainWorktree:    entry["main_worktree"] == true,
		Reused:          true,
	}

	if prefix := registry.GetString(entry, "redis_prefix"); prefix != "" {
		alloc.RedisPrefix = prefix
	}
	if db := getFloat(entry, "redis_db"); db > 0 {
		alloc.RedisDB = int(db)
	}

	if len(alloc.Ports) != al.ProjectConfig.PortsNeeded() {
		if devPolicy != nil {
			return nil, fmt.Errorf("refusing retained app-managed dev allocation: port count changed")
		}
		return nil, nil
	}

	project := al.ProjectConfig.Project()
	if devPolicy == nil {
		if mainWorktree {
			if base, ok := al.resolveReservation(project, branch); ok && base != ports[0] {
				return nil, nil
			}
		} else if branch != "" {
			if base, ok := al.resolveBranchReservation(project, branch); ok && base != ports[0] {
				return nil, nil
			}
		}

		reserved := al.UserConfig.ReservedPorts()
		if reserved[ports[0]] {
			isOwnReservation := false
			if mainWorktree {
				if base, ok := al.resolveReservation(project, branch); ok && base == ports[0] {
					isOwnReservation = true
				}
			} else if branch != "" {
				if base, ok := al.resolveBranchReservation(project, branch); ok && base == ports[0] {
					isOwnReservation = true
				}
			}
			if !isOwnReservation {
				return nil, nil
			}
		}
	}

	// A previously-allocated port that is busy is only a conflict when someone
	// *other* than this worktree holds it. When the worktree's own supervisor is
	// live, a busy port is the expected steady state (its dev server is running)
	// — reusing the same ports keeps routes pointing at the right place instead
	// of rewriting the env file out from under a running server.
	ownSupervisorChecked := false
	ownSupervisorLive := false
	for _, p := range ports {
		if al.portFree(p) {
			continue
		}
		if al.ReuseOnly {
			return nil, fmt.Errorf("retained allocation port %d is busy", p)
		}
		if devPolicy != nil {
			return nil, fmt.Errorf("refusing busy app-managed dev port %d", p)
		}
		if !ownSupervisorChecked {
			ownSupervisorLive = al.hasLiveSupervisor(worktreePath)
			ownSupervisorChecked = true
		}
		if !ownSupervisorLive {
			return nil, nil
		}
	}
	if devPolicy != nil {
		fresh := config.LoadProjectConfigReadOnlyQuiet(al.ProjectConfig.ProjectRoot)
		if err := devresources.ValidateProject(fresh); err != nil || fresh.Project() != project || fresh.PortsNeeded() != len(ports) || ValidateManagedDevResourceBinding(fresh, entry) != nil {
			return nil, fmt.Errorf("app-managed dev project changed before allocation reuse")
		}
		policy, err := devresources.Check()
		if err != nil || policy.ValidateAllocation(map[string]any(entry)) != nil {
			return nil, fmt.Errorf("app-managed dev resource policy changed before allocation reuse")
		}
	}

	return alloc, nil
}

func (al *Allocator) allocateMain(worktreePath, worktreeName, branch string) (*Allocation, error) {
	count := al.ProjectConfig.PortsNeeded()
	if err := al.validatePortCount(count); err != nil {
		return nil, err
	}

	project := al.ProjectConfig.Project()

	// The main worktree works against the template database itself rather
	// than a per-worktree clone, so its primary is the template — but its
	// auxiliary databases still render, with {database} = the template:
	// otherwise a shared env block referencing {database_2} would write the
	// literal token into the main repo's env file.
	mainDatabases := ExpectedDatabases(al.ProjectConfig, worktreeName, true)

	// build selects the main worktree's port block against a snapshot of
	// already-used ports. Like allocateNew it runs inside the registry lock for a
	// real allocation — so the read of used ports, the choice, and the write are
	// one atomic transaction and two concurrent main-repo setups can't pick the
	// same block from a stale snapshot — and against the current snapshot for a
	// dry-run preview, which never persists. A main worktree stays on Redis db0
	// unless its project declares `redis.strategy: database`; the user strategy
	// alone does not move it, since it cannot know whether the app applies a
	// prefix.
	build := func(used registry.UsedResources) (*Allocation, error) {
		var ports []int
		var policy *devresources.Policy
		if devresources.Active() {
			var err error
			fresh := config.LoadProjectConfigReadOnlyQuiet(al.ProjectConfig.ProjectRoot)
			if err := devresources.ValidateProject(fresh); err != nil || fresh.Project() != project || fresh.PortsNeeded() != count || fresh.DatabaseAdapter() != al.ProjectConfig.DatabaseAdapter() || !slices.Equal(ExpectedDatabases(fresh, worktreeName, true), mainDatabases) {
				return nil, fmt.Errorf("app-managed dev project changed before allocation")
			}
			policy, err = devresources.Check()
			if err != nil {
				return nil, fmt.Errorf("revalidating app-managed dev resources: %w", err)
			}
			ports, err = policy.Ports(project, branch, true, count)
			if err != nil {
				return nil, err
			}
			if err := al.validateManagedDevPortsFree(ports, used.Ports); err != nil {
				return nil, err
			}
		} else if base, ok := al.resolveReservation(project, branch); ok {
			if verr := al.validateReservedPorts(base, count, used.Ports); verr != nil {
				return nil, verr
			}
			ports = make([]int, count)
			for i := range count {
				ports[i] = base + i
			}
		} else {
			ports = al.nextAvailablePortsFromUsed(al.UserConfig.PortBase(), count, used.Ports)
		}
		if ports == nil {
			return nil, fmt.Errorf("no available port block of size %d found (all ports in use or reserved)", count)
		}
		allocation := &Allocation{
			Project:         project,
			Worktree:        worktreePath,
			WorktreeName:    worktreeName,
			Port:            ports[0],
			Ports:           ports,
			Databases:       mainDatabases,
			ExtraKeys:       al.extraKeysFor(mainDatabases),
			DatabaseAdapter: al.ProjectConfig.DatabaseAdapter(),
			MainWorktree:    true,
		}
		if policy != nil {
			allocation.Branch = branch
			var err error
			allocation.RedisPrefix, err = devresources.RedisPrefix(al.ProjectConfig, worktreePath)
			if err != nil {
				return nil, err
			}
			if allocation.DatabaseAdapter != "sqlite" && len(allocation.Databases) == 0 {
				allocation.Databases = nil
				allocation.ExtraKeys = nil
				allocation.DatabaseAdapter = ""
			}
			if err := policy.ValidateAllocation(map[string]any(allocation.ToRegistryEntry())); err != nil {
				return nil, err
			}
			if err := ValidateManagedDevResourceBinding(config.LoadProjectConfigReadOnlyQuiet(al.ProjectConfig.ProjectRoot), allocation.ToRegistryEntry()); err != nil {
				return nil, err
			}
		} else if al.ProjectConfig.RedisStrategy() == "database" {
			var err error
			if allocation.RedisDB, err = al.nextAvailableRedisDBFrom(used.RedisDbs); err != nil {
				return nil, err
			}
		}
		return allocation, nil
	}

	if al.DryRun {
		return build(registry.UsedResources{Ports: al.Registry.UsedPorts(), RedisDbs: al.Registry.UsedRedisDbs()})
	}

	var alloc *Allocation
	if _, err := al.Registry.AllocateTx(worktreePath, func(used registry.UsedResources) (registry.Allocation, error) {
		a, berr := build(used)
		if berr != nil {
			return nil, berr
		}
		alloc = a
		return a.ToRegistryEntry(), nil
	}); err != nil {
		return nil, err
	}
	return alloc, nil
}

func (al *Allocator) allocateNew(worktreePath, worktreeName, branch string) (*Allocation, error) {
	count := al.ProjectConfig.PortsNeeded()
	if err := al.validatePortCount(count); err != nil {
		return nil, err
	}

	project := al.ProjectConfig.Project()
	databases := al.buildDatabaseNames(worktreeName)
	adapter := al.ProjectConfig.DatabaseAdapter()

	// build chooses ports and Redis isolation against a snapshot of already-used
	// resources. It is run inside the registry lock for a real allocation — so
	// the read of used resources, the choice, and the write are one atomic
	// transaction and two concurrent runs can't pick the same port block or
	// Redis DB — and against the current snapshot for a dry-run preview, which
	// never persists.
	build := func(used registry.UsedResources) (*Allocation, error) {
		var ports []int
		var policy *devresources.Policy
		if devresources.Active() {
			var err error
			fresh := config.LoadProjectConfigReadOnlyQuiet(al.ProjectConfig.ProjectRoot)
			if err := devresources.ValidateProject(fresh); err != nil || fresh.Project() != project || fresh.PortsNeeded() != count || fresh.DatabaseAdapter() != adapter || !slices.Equal(ExpectedDatabases(fresh, worktreeName, false), databases) {
				return nil, fmt.Errorf("app-managed dev project changed before allocation")
			}
			policy, err = devresources.Check()
			if err != nil {
				return nil, fmt.Errorf("revalidating app-managed dev resources: %w", err)
			}
			ports, err = policy.Ports(project, branch, false, count)
			if err != nil {
				return nil, err
			}
			if err := al.validateManagedDevPortsFree(ports, used.Ports); err != nil {
				return nil, err
			}
		} else if branch != "" {
			if base, ok := al.resolveBranchReservation(project, branch); ok {
				if verr := al.validateReservedPorts(base, count, used.Ports); verr != nil {
					return nil, verr
				}
				ports = make([]int, count)
				for i := range count {
					ports[i] = base + i
				}
			}
		}
		if ports == nil {
			ports = al.nextAvailablePortsFromUsed(al.UserConfig.PortBase()+al.UserConfig.PortIncrement(), count, used.Ports)
		}
		if ports == nil {
			return nil, fmt.Errorf("no available port block of size %d found (all ports in use or reserved)", count)
		}
		redisDB, redisPrefix := 0, ""
		if policy != nil {
			var err error
			redisPrefix, err = devresources.RedisPrefix(al.ProjectConfig, worktreePath)
			if err != nil {
				return nil, err
			}
		} else {
			var rerr error
			redisDB, redisPrefix, rerr = al.allocateRedisFrom(worktreeName, used.RedisDbs)
			if rerr != nil {
				return nil, rerr
			}
		}
		allocation := &Allocation{
			Project:         project,
			Worktree:        worktreePath,
			WorktreeName:    worktreeName,
			Port:            ports[0],
			Ports:           ports,
			Branch:          branch,
			Databases:       databases,
			ExtraKeys:       al.extraKeysFor(databases),
			DatabaseAdapter: adapter,
			RedisDB:         redisDB,
			RedisPrefix:     redisPrefix,
		}
		if policy != nil {
			if allocation.DatabaseAdapter != "sqlite" && len(allocation.Databases) == 0 {
				allocation.Databases = nil
				allocation.ExtraKeys = nil
				allocation.DatabaseAdapter = ""
			}
			if err := policy.ValidateAllocation(map[string]any(allocation.ToRegistryEntry())); err != nil {
				return nil, err
			}
			if err := ValidateManagedDevResourceBinding(config.LoadProjectConfigReadOnlyQuiet(al.ProjectConfig.ProjectRoot), allocation.ToRegistryEntry()); err != nil {
				return nil, err
			}
		}
		return allocation, nil
	}

	if al.DryRun {
		return build(registry.UsedResources{
			Ports:    al.Registry.UsedPorts(),
			RedisDbs: al.Registry.UsedRedisDbs(),
		})
	}

	allocate := func(compute func(registry.UsedResources) (registry.Allocation, error)) (registry.Allocation, error) {
		if al.FreshTarget != nil {
			return al.Registry.EnrollFreshAllocationTx(al.FreshLocks, *al.FreshTarget, compute)
		}
		return al.Registry.AllocateTx(worktreePath, compute)
	}
	var alloc *Allocation
	if _, err := allocate(func(used registry.UsedResources) (registry.Allocation, error) {
		a, berr := build(used)
		if berr != nil {
			return nil, berr
		}
		alloc = a
		return a.ToRegistryEntry(), nil
	}); err != nil {
		return nil, err
	}
	return alloc, nil
}

func (al *Allocator) validateManagedDevPortsFree(ports, usedPorts []int) error {
	used := make(map[int]bool, len(usedPorts))
	for _, port := range usedPorts {
		used[port] = true
	}
	for _, port := range ports {
		if used[port] {
			return fmt.Errorf("app-managed dev port %d is already allocated", port)
		}
		if !al.portFree(port) {
			return fmt.Errorf("app-managed dev port %d is busy", port)
		}
	}
	return nil
}

// validatePortCount rejects non-positive port counts (which would otherwise
// produce an empty port block and panic on ports[0]) and counts that exceed the
// increment (blocks would overlap the next worktree's range).
func (al *Allocator) validatePortCount(count int) error {
	if count <= 0 {
		return fmt.Errorf("port_count must be at least 1, got %d; set a positive port_count in %s",
			count, config.ProjectConfigFile)
	}
	if count > al.UserConfig.PortIncrement() {
		return fmt.Errorf("port_count (%d) exceeds port.increment (%d); increase port.increment in your config.json to at least %d",
			count, al.UserConfig.PortIncrement(), count)
	}
	return nil
}

// validateReservedPorts subjects a reserved port block to the same hard
// exclusions the scan path enforces: it must not collide with the router port,
// a browser-blocked (WHATWG bad) port, or a port already allocated to another
// worktree. A reservation tripping any of these is a real misconfiguration, so
// fail loud rather than hand out a port that can't work.
func (al *Allocator) validateReservedPorts(base, count int, usedPorts []int) error {
	usedSet := make(map[int]bool, len(usedPorts))
	for _, p := range usedPorts {
		usedSet[p] = true
	}
	routerPort := al.UserConfig.RouterPort()
	for i := range count {
		port := base + i
		switch {
		case port == routerPort:
			return fmt.Errorf("reserved port %d conflicts with router.port (%d); choose a different reservation base", port, routerPort)
		case browserBlockedPorts[port]:
			return fmt.Errorf("reserved port %d is browser-blocked (WHATWG bad port) and browsers will refuse it; choose a different reservation base", port)
		case usedSet[port]:
			return fmt.Errorf("reserved port %d is already allocated to another worktree; choose a different reservation base", port)
		}
	}
	return nil
}

// resolveReservation checks for a port reservation for a main repo.
// Tries project/branch first (e.g. "salt/staging"), then project-only ("salt").
func (al *Allocator) resolveReservation(project, branch string) (int, bool) {
	reservations := al.UserConfig.PortReservations()
	if len(reservations) == 0 {
		return 0, false
	}
	if branch != "" {
		if port, ok := reservations[project+"/"+branch]; ok {
			return port, true
		}
	}
	if port, ok := reservations[project]; ok {
		return port, true
	}
	return 0, false
}

// resolveBranchReservation checks for a branch-specific reservation only
// (e.g. "salt/staging"). Project-only keys don't match worktrees.
func (al *Allocator) resolveBranchReservation(project, branch string) (int, bool) {
	reservations := al.UserConfig.PortReservations()
	if branch == "" || len(reservations) == 0 {
		return 0, false
	}
	port, ok := reservations[project+"/"+branch]
	return port, ok
}

func (al *Allocator) BuildRedisURL(alloc *Allocation) string {
	m := alloc.ToInterpolationMap()
	return interpolation.BuildRedisURL(al.UserConfig.RedisURL(), m)
}

// CommonDevPorts are well-known framework default ports that should be kept
// free for the proxy to claim. Third-party services (OAuth, Mapbox, Stripe
// webhooks) are typically whitelisted for these origins — if treeline allocates
// one, the proxy can't sit on it and the origin-preservation story breaks.
var CommonDevPorts = map[int]bool{
	3000: true, // Rails, Node/Express, Create React App, Vite fallback
	4000: true, // Ember, some Express setups
	4200: true, // Angular CLI
	5000: true, // Flask, .NET
	5173: true, // Vite default
	5174: true, // Vite secondary
	8000: true, // Django, PHP built-in server
	8080: true, // Tomcat, generic HTTP alternative
	8888: true, // Jupyter
}

// IsCommonDevPort reports whether the port is a well-known framework default
// that should be kept free for the proxy.
func IsCommonDevPort(port int) bool {
	return CommonDevPorts[port]
}

// browserBlockedPorts is the WHATWG fetch spec "bad port" set. Browsers
// silently refuse connections to these ports with no useful error message.
var browserBlockedPorts = map[int]bool{
	1: true, 7: true, 9: true, 11: true, 13: true, 15: true,
	17: true, 19: true, 20: true, 21: true, 22: true, 23: true,
	25: true, 37: true, 42: true, 43: true, 53: true, 69: true,
	77: true, 79: true, 87: true, 95: true, 101: true, 102: true,
	103: true, 104: true, 109: true, 110: true, 111: true, 113: true,
	115: true, 117: true, 119: true, 123: true, 135: true, 137: true,
	139: true, 143: true, 161: true, 179: true, 389: true, 427: true,
	465: true, 512: true, 513: true, 514: true, 515: true, 526: true,
	530: true, 531: true, 532: true, 540: true, 548: true, 554: true,
	556: true, 563: true, 587: true, 601: true, 636: true, 989: true,
	990: true, 993: true, 995: true, 1719: true, 1720: true, 1723: true,
	2049: true, 3659: true, 4045: true, 4190: true, 5060: true, 5061: true,
	6000: true, 6566: true, 6665: true, 6666: true, 6667: true, 6668: true,
	6669: true, 6679: true, 6697: true, 10080: true,
}

// nextAvailablePortsFromUsed scans for a free contiguous port block starting at
// start, treating usedPorts as already claimed. It keeps the live IsPortFree
// bind-verify as belt-and-suspenders even when called inside the registry lock:
// the lock guarantees no other gtl run races us, but a foreign process can still
// hold a port, so a bound candidate advances to the next block.
func (al *Allocator) nextAvailablePortsFromUsed(start, count int, usedPorts []int) []int {
	usedSet := make(map[int]bool)
	for _, p := range usedPorts {
		usedSet[p] = true
	}
	reserved := al.UserConfig.ReservedPorts()
	routerPort := al.UserConfig.RouterPort()

	candidate := start
	maxPort := 65535
	for candidate+count-1 <= maxPort {
		block := make([]int, count)
		conflict := false
		for i := range count {
			port := candidate + i
			block[i] = port
			if usedSet[port] || reserved[port] || port == routerPort || browserBlockedPorts[port] || CommonDevPorts[port] || !al.portFree(port) {
				conflict = true
			}
		}
		if !conflict {
			return block
		}
		candidate += al.UserConfig.PortIncrement()
	}
	return nil
}

// IsPortFree attempts a TCP listen to verify nothing is bound on the port.
func IsPortFree(port int) bool {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return false
	}
	_ = ln.Close()
	return true
}

// CheckPortsListening returns true if at least one of the given ports has
// an active TCP listener.
func CheckPortsListening(ports []int) bool {
	for _, port := range ports {
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("localhost:%d", port), 200*1e6)
		if err == nil {
			_ = conn.Close()
			return true
		}
	}
	return false
}

// redisStrategy is the strategy that governs this project's worktrees: the one
// the project declares in .treeline.yml, otherwise the machine-wide user
// setting. The project wins because only it knows whether its app can honor a
// key prefix; a machine default cannot.
func (al *Allocator) redisStrategy() string {
	if s := al.ProjectConfig.RedisStrategy(); s != "" {
		return s
	}
	return al.UserConfig.RedisStrategy()
}

// requireRedisDatabase moves a reused allocation onto its own Redis database
// when the project declares `redis.strategy: database` and the allocation
// holds none: it was made before the declaration and shares db0 with every
// other such worktree. Without this the declaration would never reach a
// worktree that already exists, since reuse keeps what is stored. Only the
// Redis fields change; ports and databases are kept.
//
// The project's declaration is what triggers it, not the user's strategy. The
// declaration says the app cannot be isolated any other way, and validation
// has already established that its env does not use {redis_prefix}, which the
// move empties. The user setting is a default for new allocations; a worktree
// made under another default may belong to an app that applies its prefix, so
// it is left as it is.
//
// It only ever adds isolation. An allocation that holds a database keeps it
// whatever the strategy. A main worktree moves too: its app runs the same
// workers, and on db0 they would share a queue with every other project's main
// checkout. App-managed dev allocations are bound to their prefix by policy,
// so they are left alone.
//
// The move is not undone if the caller then fails. The registry is written
// before the env file, so a failure in between leaves the worktree holding a
// database its REDIS_URL does not point at yet: a reserved slot, corrected by
// the next successful setup. Freeing it instead would risk the one thing this
// exists to prevent, two worktrees on one database.
func (al *Allocator) requireRedisDatabase(alloc *Allocation, devPolicy *devresources.Policy) (*Allocation, error) {
	if devPolicy != nil || alloc.RedisDB > 0 || al.ProjectConfig.RedisStrategy() != "database" {
		return alloc, nil
	}
	if al.ReuseOnly {
		return nil, fmt.Errorf("retained allocation no longer matches project configuration")
	}
	var db int
	var err error
	if al.DryRun {
		db, err = al.nextAvailableRedisDBFrom(al.Registry.UsedRedisDbs())
	} else {
		db, err = al.Registry.AssignRedisDBTx(alloc.Worktree, al.nextAvailableRedisDBFrom)
	}
	if err != nil {
		return nil, err
	}
	alloc.RedisDB, alloc.RedisPrefix, alloc.RedisMoved = db, "", true
	return alloc, nil
}

// allocateRedisFrom picks Redis isolation against a caller-supplied set of
// already-used database indices. The transactional allocateNew path passes the
// in-lock snapshot so DB selection cannot silently collide with a concurrent run.
func (al *Allocator) allocateRedisFrom(worktreeName string, usedDbs []int) (int, string, error) {
	if al.redisStrategy() == "database" {
		db, err := al.nextAvailableRedisDBFrom(usedDbs)
		if err != nil {
			return 0, "", err
		}
		return db, "", nil
	}
	return 0, fmt.Sprintf("%s:%s", al.ProjectConfig.Project(), worktreeName), nil
}

// nextAvailableRedisDBFrom returns the lowest free Redis database index in the
// range 1..capacity-1 (db0 is reserved for the main/template worktree), treating
// usedDbs as taken. It fails loud when every slot is in use rather than silently
// colliding onto a shared database — capacity exhaustion is a real error, not a
// fallback. Uniqueness is guaranteed only when usedDbs is a fresh in-lock
// snapshot: a logical DB number can't be bind-tested, so the lock is the guarantee.
func (al *Allocator) nextAvailableRedisDBFrom(usedDbs []int) (int, error) {
	usedSet := make(map[int]bool)
	for _, db := range usedDbs {
		usedSet[db] = true
	}
	capacity := al.UserConfig.RedisDatabases()
	for db := 1; db < capacity; db++ {
		if !usedSet[db] {
			return db, nil
		}
	}
	return 0, al.redisExhaustedError(capacity, len(usedSet))
}

// redisExhaustedError explains that the "database" strategy has run out of
// Redis slots and points at the durable fixes. Growing the pool always works.
// The other way out depends on who chose the strategy: a user can switch the
// machine to key prefixes, but a project that declares "database" is not
// governed by that setting, so its way out is to free slots. A real setup has
// already pruned allocations whose directory is gone (a dry run has not), so
// that means releasing worktrees that still exist.
func (al *Allocator) redisExhaustedError(capacity, used int) error {
	alternative := "    • Switch to key-prefix isolation (no database ceiling):\n" +
		"        gtl config set redis.strategy prefixed\n" +
		"        gtl reallocate --all-registry --apply"
	if al.ProjectConfig.RedisStrategy() == "database" {
		alternative = "    • Free slots — " + config.ProjectConfigFile + " sets `redis.strategy: database`, so this\n" +
			"      project cannot fall back to key prefixes. Release worktrees you no\n" +
			"      longer use (`gtl status` lists which hold a Redis DB):\n" +
			"        gtl release <path>\n" +
			"        gtl prune --merged"
	}
	return fmt.Errorf(
		"no free Redis database: all %d slot(s) on %s are in use (%d worktree(s) allocated)\n\n"+
			"  The \"database\" strategy isolates each worktree onto its own Redis DB, but\n"+
			"  this Redis only has %d databases (indices 0–%d; db0 is reserved). Options:\n\n"+
			"    • Grow the pool — raise `databases` in redis.conf, restart Redis, then:\n"+
			"        gtl config set redis.databases <N>\n"+
			"        gtl reallocate --all-registry --apply\n\n"+
			"%s",
		capacity-1, config.RedisEndpointDisplay(al.UserConfig.RedisURL()), used, capacity, capacity-1, alternative)
}

var sanitizeRe = regexp.MustCompile(`[^a-zA-Z0-9_]`)
var collapseRe = regexp.MustCompile(`_+`)

// sanitizeIdentifier converts an arbitrary string into a database/redis-safe
// identifier: only [a-zA-Z0-9_], no leading/trailing underscores, no runs.
func sanitizeIdentifier(s string) string {
	s = sanitizeRe.ReplaceAllString(s, "_")
	s = collapseRe.ReplaceAllString(s, "_")
	return strings.Trim(s, "_")
}

// ExpectedDatabases uses the allocation naming rules without allocating resources.
func ExpectedDatabases(pc *config.ProjectConfig, worktreeName string, main bool) []string {
	al := &Allocator{ProjectConfig: pc}
	if !main {
		return al.buildDatabaseNames(worktreeName)
	}
	if template := pc.DatabaseTemplate(); template != "" {
		return append([]string{template}, al.renderExtraNames(template, sanitizeIdentifier(worktreeName))...)
	}
	return nil
}

// ValidateManagedDevResourceBinding keeps retained resources tied to the current
// configuration. Structural resource admission remains the policy's responsibility.
func ValidateManagedDevResourceBinding(pc *config.ProjectConfig, entry registry.Allocation) error {
	if err := ValidateManagedDevDatabaseBinding(pc, entry); err != nil {
		return err
	}
	return devresources.ValidateRedisBinding(pc, map[string]any(entry))
}

func ValidateManagedDevDatabaseBinding(pc *config.ProjectConfig, entry registry.Allocation) error {
	if err := devresources.ValidateProject(pc); err != nil {
		return err
	}
	var expected []string
	adapter := ""
	if pc.DatabaseAdapter() == "sqlite" || pc.DatabaseTemplate() != "" {
		adapter = pc.DatabaseAdapter()
		expected = ExpectedDatabases(pc, filepath.Base(registry.GetString(entry, "worktree")), entry["main_worktree"] == true)
	}
	if registry.GetString(entry, "project") != pc.Project() || registry.GetString(entry, "database_adapter") != adapter || !slices.Equal(registry.ExtractDatabases(entry), expected) {
		return fmt.Errorf("app-managed dev database allocation no longer matches project configuration")
	}
	return nil
}

// buildDatabaseNames renders database.pattern into concrete names, in order.
// Databases exist only alongside a template to clone the primary from, so with
// none configured the worktree gets no databases at all. A primary whose
// pattern sanitizes to nothing also yields no databases — a shifted list
// would silently reassign every {database_N} token and the drop path's
// primary/auxiliary split. In entries after the first, {database} resolves to
// the primary's final (sanitized) name.
func (al *Allocator) buildDatabaseNames(worktreeName string) []string {
	template := al.ProjectConfig.DatabaseTemplate()
	if template == "" {
		return nil
	}

	worktree := sanitizeIdentifier(worktreeName)
	primary := sanitizeIdentifier(strings.NewReplacer(
		"{template}", template,
		"{worktree}", worktree,
		"{project}", al.ProjectConfig.Project(),
	).Replace(al.ProjectConfig.DatabasePatterns()[0]))
	if primary == "" {
		return nil
	}

	return append([]string{primary}, al.renderExtraNames(primary, worktree)...)
}

// extraKeysFor returns the map-form extra keys when they line up with the
// names just rendered. A mismatch means the project uses the list form (or
// rendered no databases at all), where extras are positional and unnamed.
func (al *Allocator) extraKeysFor(databases []string) []string {
	keys := al.ProjectConfig.DatabaseExtraKeys()
	if len(keys) == 0 || len(databases) != len(keys)+1 {
		return nil
	}
	return keys
}

// renderExtraNames renders the database.extra patterns against an
// already-final primary name. worktree must already be sanitized.
func (al *Allocator) renderExtraNames(primary, worktree string) []string {
	patterns := al.ProjectConfig.DatabasePatterns()
	if len(patterns) == 1 {
		return nil
	}

	replacer := strings.NewReplacer(
		"{database}", primary,
		"{database.name}", primary,
		"{template}", al.ProjectConfig.DatabaseTemplate(),
		"{worktree}", worktree,
		"{project}", al.ProjectConfig.Project(),
	)
	names := make([]string, 0, len(patterns)-1)
	for _, p := range patterns[1:] {
		names = append(names, sanitizeIdentifier(replacer.Replace(p)))
	}
	return names
}

func intsToAny(ints []int) []any {
	result := make([]any, len(ints))
	for i, v := range ints {
		result[i] = v
	}
	return result
}

func getFloat(entry registry.Allocation, key string) float64 {
	if v, ok := entry[key].(float64); ok {
		return v
	}
	return 0
}
