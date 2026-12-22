// Package setup provides worktree provisioning orchestration.
// It coordinates resource allocation, database cloning, environment
// file generation, setup command execution, and editor configuration.
package setup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/git-treeline/cli/internal/allocator"
	"github.com/git-treeline/cli/internal/config"
	"github.com/git-treeline/cli/internal/database"
	"github.com/git-treeline/cli/internal/devresources"
	"github.com/git-treeline/cli/internal/editor"
	"github.com/git-treeline/cli/internal/format"
	"github.com/git-treeline/cli/internal/interpolation"
	"github.com/git-treeline/cli/internal/platform"
	"github.com/git-treeline/cli/internal/provision"
	"github.com/git-treeline/cli/internal/proxy"
	"github.com/git-treeline/cli/internal/registry"
	"github.com/git-treeline/cli/internal/resolve"
	"github.com/git-treeline/cli/internal/service"
	"github.com/git-treeline/cli/internal/style"
	"github.com/git-treeline/cli/internal/worktree"
)

// SetupCommandError is returned by Run when the worktree and allocation
// are intact but a setup command (commands.setup) failed. The caller
// should keep the worktree and allocation — only the user's build
// commands failed, not the provisioning infrastructure.
type SetupCommandError struct {
	Alloc *allocator.Allocation
	Err   error
}

func (e *SetupCommandError) Error() string { return e.Err.Error() }
func (e *SetupCommandError) Unwrap() error { return e.Err }

// Options controls setup behavior. DryRun prints what would happen without
// making changes. RefreshOnly re-applies environment files without running
// setup commands or cloning databases. StrictDB restores the hard failure
// when the worktree database degrades (template missing, clone or fallback
// failed) instead of continuing with a warning — for callers that treat
// exit 0 as "environment fully ready". AllocateOnly requires fresh creation
// ownership and stops after resource enrollment. CompleteAllocation resumes
// provisioning for an exact never-started generation under CompletionLocks.
type Options struct {
	DryRun             bool
	RefreshOnly        bool
	StrictDB           bool
	AllocateOnly       bool
	CompleteAllocation string
}

// HydrateTemplateFromSource hydrates a missing template database from a
// configured database.sources env, reusing the gtl db pull machinery. Wired
// by the cmd layer (it lives there to share `gtl provision`'s dump/restore
// path); nil means source hydration is unavailable in this context and the
// database ladder falls through to the empty-database fallback.
var HydrateTemplateFromSource func(pc *config.ProjectConfig, template, sourceEnv string) error

// DBDegradation records that worktree setup finished without a usable
// database clone: the database is either empty (fallback created) or absent
// (even the fallback failed). Setup continues past it by design — a worktree
// with a degraded database is more useful than no worktree — unless
// Options.StrictDB is set. Exposed so non-CLI surfaces (MCP) can report it.
type DBDegradation struct {
	Database string // allocated worktree database name
	State    string // "empty" | "absent"
	Reason   string
}

// Message renders the one-paragraph warning shared by the CLI block and the
// MCP result payload: state, cause, recovery, and the no-self-heal notice.
// The recovery line is deliberately generic — the reason names the specific
// remedy (gtl provision, a config key, manual creation) per ladder branch.
func (d *DBDegradation) Message() string {
	state := "was created empty (no schema, no data)"
	if d.State == "absent" {
		state = "could not be created"
	}
	return fmt.Sprintf(
		"Database %s %s: %s. This will not self-heal on later runs. Once the template database exists, run 'gtl db reset' in this worktree to re-clone from it.",
		d.Database, state, d.Reason)
}

// RegistryPath overrides the default registry location. Empty uses the
// standard path. Exposed so tests (and the MCP server) can inject a
// temporary registry without affecting global state at runtime.
var RegistryPath string

// Setup orchestrates worktree provisioning. It combines allocation, database
// cloning, environment file generation, and setup command execution.
type Setup struct {
	WorktreePath    string
	MainRepo        string
	UserConfig      *config.UserConfig
	ProjectConfig   *config.ProjectConfig
	Registry        *registry.Registry
	Allocator       *allocator.Allocator
	Log             io.Writer
	Options         Options
	CompletionLocks *registry.LifecycleLocks
	Resolver        interpolation.ResolveFunc

	// DBDegradation is set when the database step degraded instead of
	// failing (nil on a healthy run). Populated by Run; read by callers
	// that surface the warning outside the log stream (MCP).
	DBDegradation *DBDegradation

	// RedisMovedTo is the Redis database this run moved the worktree onto,
	// or 0 when it made no move. Populated by Run, on failure as well as
	// success; read by callers that surface the restart notice outside the
	// log stream (MCP).
	RedisMovedTo int

	// CommandOutput receives the stdout of setup commands and hooks. Nil
	// means os.Stdout; a caller whose stdout carries a protocol (MCP) must
	// point it elsewhere.
	CommandOutput io.Writer
}

// New creates a Setup that loads .treeline.yml from the worktree path, not the
// main repo — branch-specific config is respected. The mainRepo path is still
// used for copy_files source and SQLite template paths.
//
// All callers operate on worktrees that already exist (either just created by
// git worktree add, or resuming an existing one). The initial project detection
// before worktree creation happens in the cmd layer (e.g. cmd/new.go loads
// config from mainRepo to get the project name, then passes the worktree path
// here after creation).
func New(worktreePath string, mainRepo string, uc *config.UserConfig) *Setup {
	return NewWithOptions(worktreePath, mainRepo, uc, Options{})
}

// NewWithOptions creates a Setup with options available before configuration
// is loaded. Dry runs use the read-only config loader so legacy migrations are
// reflected in the preview without changing the worktree.
func NewWithOptions(worktreePath string, mainRepo string, uc *config.UserConfig, options Options) *Setup {
	absPath, _ := filepath.Abs(worktreePath)
	if mainRepo == "" {
		mainRepo = worktree.DetectMainRepo(absPath)
	}

	var pc *config.ProjectConfig
	if options.DryRun || options.AllocateOnly || options.CompleteAllocation != "" || devresources.Active() {
		pc = config.LoadProjectConfigReadOnly(absPath)
	} else {
		pc = config.LoadProjectConfig(absPath)
	}
	reg := registry.New(RegistryPath)
	al := allocator.New(uc, pc, reg)

	return &Setup{
		WorktreePath:  absPath,
		MainRepo:      mainRepo,
		UserConfig:    uc,
		ProjectConfig: pc,
		Registry:      reg,
		Allocator:     al,
		Log:           os.Stdout,
		Options:       options,
	}
}

func (s *Setup) Run() (*allocator.Allocation, error) {
	s.RedisMovedTo = 0
	if s.Options.AllocateOnly && (s.Options.DryRun || s.Allocator.FreshTarget == nil || s.Allocator.FreshLocks == nil) {
		return nil, fmt.Errorf("allocation-only setup requires fresh creation ownership")
	}
	if s.Options.CompleteAllocation != "" {
		if err := s.validateAllocationCompletion(); err != nil {
			return nil, err
		}
		s.Allocator.ReuseOnly = true
	}
	worktreeName := filepath.Base(s.WorktreePath)
	isMain := s.WorktreePath == s.MainRepo
	var devPolicy *devresources.Policy
	if devresources.Active() {
		var err error
		devPolicy, err = devresources.Check()
		if err != nil {
			return nil, fmt.Errorf("validating app-managed dev resources before setup: %w", err)
		}
	}
	branch := s.detectBranch()
	if devPolicy != nil {
		if err := ValidateManagedDevProject(s.WorktreePath, s.MainRepo, s.ProjectConfig); err != nil {
			return nil, err
		}
		if err := s.validateManagedDevSQLiteFiles(s.ProjectConfig, allocator.ExpectedDatabases(s.ProjectConfig, worktreeName, isMain)); err != nil {
			return nil, err
		}
		if existing := s.Registry.Find(s.WorktreePath); existing != nil {
			if err := devPolicy.ValidateAllocation(map[string]any(existing)); err != nil {
				return nil, fmt.Errorf("refusing retained app-managed dev allocation before setup: %w", err)
			}
			expected, err := devPolicy.Ports(s.ProjectConfig.Project(), branch, isMain, s.ProjectConfig.PortsNeeded())
			if err != nil || registry.GetString(existing, "project") != s.ProjectConfig.Project() ||
				registry.GetString(existing, "branch") != branch || existing["main_worktree"] == true != isMain ||
				!slices.Equal(registry.ExtractPorts(existing), expected) ||
				allocator.ValidateManagedDevResourceBinding(s.ProjectConfig, existing) != nil {
				return nil, fmt.Errorf("refusing retained app-managed dev allocation before setup: project, branch, port mapping, or database identity changed")
			}
		}
	}
	if err := s.ProjectConfig.Validate(); err != nil {
		return nil, err
	}
	if !s.Options.DryRun && !s.Options.AllocateOnly && s.Options.CompleteAllocation == "" && devPolicy == nil {
		if err := s.handleProjectRename(); err != nil {
			return nil, err
		}
		if pruned, _, err := s.Registry.Prune(); err == nil && pruned > 0 {
			s.log("Reclaimed %d stale allocation(s)", pruned)
		}
	}

	resolverPkg := resolve.New(s.Registry, s.WorktreePath, branch)
	s.Resolver = resolverPkg.Resolve
	hadExisting := s.Registry.Find(s.WorktreePath) != nil
	s.Allocator.DryRun = s.Options.DryRun
	alloc, err := s.Allocator.Allocate(s.WorktreePath, worktreeName, isMain, branch)
	if err != nil {
		return nil, err
	}

	alloc.Branch = branch
	if alloc.RedisMoved && !s.Options.DryRun {
		s.RedisMovedTo = alloc.RedisDB
	}
	if s.Options.AllocateOnly {
		return alloc, nil
	}
	redisURL := s.Allocator.BuildRedisURL(alloc)

	if s.Options.DryRun {
		return alloc, s.printDryRun(alloc, redisURL)
	}

	if alloc.Reused {
		if alloc.Branch != "" && s.Options.CompleteAllocation == "" {
			_ = s.Registry.UpdateField(s.WorktreePath, "branch", alloc.Branch)
		}
		s.log("Reusing existing allocation for '%s'", worktreeName)
		if alloc.RedisMoved {
			s.log("Moved '%s' onto its own Redis database (db %d); restart its dev server and workers to pick up the new REDIS_URL", worktreeName, alloc.RedisDB)
		}
	} else if hadExisting && !alloc.Reused {
		if len(alloc.Ports) > 1 {
			s.log("Previous ports were in use by another process, re-allocated to %s for '%s'", format.JoinInts(alloc.Ports, ", "), worktreeName)
		} else {
			s.log("Previous port was in use by another process, re-allocated to %d for '%s'", alloc.Port, worktreeName)
		}
	} else if len(alloc.Ports) > 1 {
		s.log("Allocating ports %s for '%s'", format.JoinInts(alloc.Ports, ", "), worktreeName)
	} else {
		s.log("Allocating port %d for '%s'", alloc.Port, worktreeName)
	}
	// Both main and non-main allocations are now persisted atomically inside the
	// allocator's registry transaction, so there is nothing to write here.
	if err := s.runPostAllocation(alloc, redisURL); err != nil {
		var sce *SetupCommandError
		if errors.As(err, &sce) {
			// Setup commands failed but allocation + worktree are intact.
			// Populate the alloc reference for the caller and skip release.
			// A degraded database is very likely WHY the commands failed
			// (migrations against an empty DB), so the warning must not be
			// lost on this path.
			if s.DBDegradation != nil {
				s.printDBDegradation()
			}
			sce.Alloc = alloc
			return nil, sce
		}
		if !alloc.Reused {
			_, _ = s.Registry.Release(s.WorktreePath)
			s.log("Rolled back allocation due to error")
		} else if alloc.RedisMoved {
			// The move stands: the database stays reserved for this worktree
			// and whatever next renders its env file writes the new REDIS_URL.
			s.log("Setup failed after the Redis move; re-run `gtl setup` for '%s', then restart its dev server and workers", worktreeName)
		}
		return nil, err
	}

	_, _ = fmt.Fprintln(s.Log)
	_, _ = fmt.Fprintln(s.Log, style.Successf("Done!")+" Worktree '"+worktreeName+"' ready:")
	if len(alloc.Ports) > 1 {
		_, _ = fmt.Fprintln(s.Log, style.Dimf("  Ports:    %s", format.JoinInts(alloc.Ports, ", ")))
	} else {
		_, _ = fmt.Fprintln(s.Log, style.Dimf("  Port:     %d", alloc.Port))
	}
	if db := alloc.PrimaryDatabase(); db != "" {
		_, _ = fmt.Fprintln(s.Log, style.Dimf("  Database: %s", db))
	}
	_, _ = fmt.Fprintln(s.Log, style.Dimf("  Redis:    %s", redisURL))
	_, _ = fmt.Fprintln(s.Log, style.Dimf("  Local:    http://localhost:%d", alloc.Port))
	if s.UserConfig.RouterMode() != config.RouterModeDisabled && service.IsRunning() {
		routerURL := proxy.BuildRouterURL(0, s.ProjectConfig.Project(), branch, s.UserConfig.RouterDomain(), s.UserConfig.RouterPort(), true, service.IsPortForwardConfigured())
		_, _ = fmt.Fprintln(s.Log, style.Dimf("  Router:   %s", routerURL))
	}
	_, _ = fmt.Fprintln(s.Log, style.Dimf("  Dir:      %s", s.WorktreePath))

	// After the summary, so "Database: x" in the block above is never the
	// last word on a database that is actually empty or absent.
	if s.DBDegradation != nil {
		s.printDBDegradation()
	}

	return alloc, nil
}

func (s *Setup) validateAllocationCompletion() error {
	if s.Options.DryRun || s.Options.AllocateOnly || s.Options.RefreshOnly || s.CompletionLocks == nil ||
		!slices.Contains(s.CompletionLocks.Paths(), s.WorktreePath) || !slices.Contains(s.CompletionLocks.Paths(), s.MainRepo) ||
		s.WorktreePath == s.MainRepo || worktree.DetectMainRepo(s.WorktreePath) != s.MainRepo {
		return fmt.Errorf("allocation completion requires a locked linked worktree")
	}
	if _, err := registry.CaptureReleaseTarget(s.WorktreePath); err != nil {
		return err
	}
	entry, err := s.Registry.FindForRelease(s.WorktreePath)
	if err != nil {
		return err
	}
	binding, err := registry.AllocationRuntimeBinding(entry)
	if err != nil || entry == nil || entry["main_worktree"] == true || registry.GetString(entry, "worktree") != s.WorktreePath ||
		registry.GetString(entry, "allocation_generation") != s.Options.CompleteAllocation || binding.Kind != "never_started" {
		return fmt.Errorf("allocation completion identity or never-started ownership changed")
	}
	return nil
}

// ValidateManagedDevProject performs the read-only project and containment
// admission shared by managed-dev creation, setup, and runtime entry points.
// An absent worktree target may be admitted before creation, but every existing
// repository and all of its Git metadata must already be contained in the
// private development workspace root.
func ValidateManagedDevProject(worktreePath, mainRepo string, pc *config.ProjectConfig) error {
	if err := devresources.ValidateProject(pc); err != nil {
		return fmt.Errorf("app-managed dev project is not an approved fixture: %w", err)
	}
	if err := validateManagedDevSetupTarget(worktreePath, mainRepo); err != nil {
		return err
	}
	if err := validateManagedDevEnvFiles(worktreePath, mainRepo, pc); err != nil {
		return err
	}
	return validateManagedDevCopyFiles(worktreePath, mainRepo, pc)
}

func validateManagedDevSetupTarget(worktreePath, mainRepo string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("app-managed dev workspace root unavailable")
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil {
		return fmt.Errorf("app-managed dev workspace root unavailable: %w", err)
	}
	root := filepath.Join(home, ".treeline-dev", "workspaces")
	for _, directory := range []string{filepath.Dir(root), root} {
		info, err := os.Lstat(directory)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0o022 != 0 {
			return fmt.Errorf("app-managed dev workspace root must be a real private directory")
		}
		owner, owned := info.Sys().(*syscall.Stat_t)
		if !owned || owner.Uid != uint32(os.Getuid()) {
			return fmt.Errorf("app-managed dev workspace root must be a real private directory")
		}
	}
	contained := func(path string) bool {
		return path != root && strings.HasPrefix(path, root+string(filepath.Separator))
	}
	for name, path := range map[string]string{"worktree": worktreePath, "main repository": mainRepo} {
		canonical, err := registry.CanonicalLifecycleTarget(path)
		if err != nil || !contained(canonical) {
			return fmt.Errorf("app-managed dev %s must stay inside %s", name, root)
		}
		if _, err := os.Stat(canonical); os.IsNotExist(err) && name == "worktree" {
			continue
		} else if err != nil {
			return fmt.Errorf("validating app-managed dev %s: %w", name, err)
		}
		target, err := registry.CaptureReleaseTarget(path)
		if err != nil {
			return fmt.Errorf("validating app-managed dev %s: %w", name, err)
		}
		if !contained(target.Path) || target.Common == nil || !contained(target.Common.Path) {
			return fmt.Errorf("app-managed dev %s and Git metadata must stay inside %s", name, root)
		}
		gitDir, err := managedDevGitPath(target.Path, "--absolute-git-dir")
		if err != nil || !contained(gitDir) {
			return fmt.Errorf("app-managed dev %s Git directory must stay inside %s", name, root)
		}
		if err := validateManagedDevAlternates(target.Common.Path, contained); err != nil {
			return fmt.Errorf("validating app-managed dev %s object storage: %w", name, err)
		}
	}
	return nil
}

func managedDevGitPath(root string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, "git", append([]string{"-c", "core.fsmonitor=false", "-C", root, "rev-parse"}, args...)...)
	for _, value := range os.Environ() {
		if !strings.HasPrefix(value, "GIT_") && !strings.HasPrefix(value, "LC_ALL=") {
			command.Env = append(command.Env, value)
		}
	}
	command.Env = append(command.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	output, err := command.Output()
	if err != nil || !strings.HasSuffix(string(output), "\n") {
		return "", fmt.Errorf("git metadata unavailable")
	}
	return filepath.EvalSymlinks(strings.TrimSuffix(string(output), "\n"))
}

func validateManagedDevAlternates(common string, contained func(string) bool) error {
	objects, err := filepath.EvalSymlinks(filepath.Join(common, "objects"))
	if err != nil || !contained(objects) {
		return fmt.Errorf("git object directory escapes the private workspace root")
	}
	path := filepath.Join(common, "objects", "info", "alternates")
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() > 64<<10 {
		return fmt.Errorf("object alternates are not safely readable")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(data)) != "" {
		return fmt.Errorf("object alternates are not permitted for the managed dev fixture")
	}
	return nil
}

func validateManagedDevEnvFiles(worktreePath, mainRepo string, pc *config.ProjectConfig) error {
	worktree, err := registry.CanonicalLifecycleTarget(worktreePath)
	if err != nil {
		return err
	}
	main, err := registry.CanonicalLifecycleTarget(mainRepo)
	if err != nil {
		return err
	}
	check := func(root, relative, kind string) error {
		path := filepath.Join(root, relative)
		parent, err := registry.CanonicalLifecycleTarget(filepath.Dir(path))
		canonical := filepath.Join(parent, filepath.Base(path))
		if err != nil || canonical == root || !strings.HasPrefix(canonical, root+string(filepath.Separator)) {
			return fmt.Errorf("app-managed dev %s escapes its repository", kind)
		}
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("app-managed dev %s is not a regular file", kind)
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Nlink != 1 {
			return fmt.Errorf("app-managed dev %s must not be hard-linked", kind)
		}
		return nil
	}
	if err := check(worktree, pc.EnvFileTarget(), "env target"); err != nil {
		return err
	}
	for _, source := range []string{pc.EnvFileSource(), ".env"} {
		if err := check(main, source, "env seed"); err != nil {
			return err
		}
	}
	return nil
}

func validateManagedDevCopyFiles(worktreePath, mainRepo string, pc *config.ProjectConfig) error {
	worktree, err := registry.CanonicalLifecycleTarget(worktreePath)
	if err != nil {
		return err
	}
	main, err := registry.CanonicalLifecycleTarget(mainRepo)
	if err != nil {
		return err
	}
	check := func(root, relative, kind string) error {
		path := filepath.Join(root, relative)
		parent, err := registry.CanonicalLifecycleTarget(filepath.Dir(path))
		canonical := filepath.Join(parent, filepath.Base(path))
		if err != nil || canonical == root || !strings.HasPrefix(canonical, root+string(filepath.Separator)) {
			return fmt.Errorf("app-managed dev copy %s escapes its repository", kind)
		}
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("app-managed dev copy %s is not a regular file", kind)
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Nlink != 1 {
			return fmt.Errorf("app-managed dev copy %s must not be hard-linked", kind)
		}
		return nil
	}
	for _, relative := range pc.CopyFiles() {
		if err := check(main, relative, "source"); err != nil {
			return err
		}
		if err := check(worktree, relative, "destination"); err != nil {
			return err
		}
	}
	return nil
}

func (s *Setup) validateManagedDevSQLiteFiles(pc *config.ProjectConfig, names []string) error {
	if pc.DatabaseAdapter() != "sqlite" {
		return nil
	}
	if err := devresources.ValidateSQLiteFile(s.MainRepo, pc.DatabaseTemplate()); err != nil {
		return fmt.Errorf("refusing app-managed dev SQLite template: %w", err)
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(filepath.Join(s.MainRepo, pc.DatabaseTemplate()) + suffix); !os.IsNotExist(err) {
			return fmt.Errorf("app-managed dev SQLite template must be offline without companion files")
		}
	}
	for _, name := range names {
		if err := devresources.ValidateSQLiteFile(s.WorktreePath, name); err != nil {
			return fmt.Errorf("refusing app-managed dev SQLite destination: %w", err)
		}
		if _, err := os.Lstat(filepath.Join(s.WorktreePath, name)); os.IsNotExist(err) {
			for _, suffix := range []string{"-wal", "-shm", "-journal"} {
				if _, err := os.Lstat(filepath.Join(s.WorktreePath, name) + suffix); !os.IsNotExist(err) {
					return fmt.Errorf("app-managed dev SQLite destination has companion files without a database")
				}
			}
		}
	}
	return nil
}

func (s *Setup) revalidateManagedDevAllocation(alloc *allocator.Allocation) error {
	policy, err := devresources.Check()
	if err != nil || policy == nil {
		return fmt.Errorf("app-managed dev resource policy changed before setup effects")
	}
	fresh := config.LoadProjectConfigReadOnlyQuiet(s.WorktreePath)
	if err := ValidateManagedDevProject(s.WorktreePath, s.MainRepo, fresh); err != nil {
		return err
	}
	isMain := s.WorktreePath == s.MainRepo
	expected, err := policy.Ports(fresh.Project(), alloc.Branch, isMain, fresh.PortsNeeded())
	if err != nil || fresh.Project() != alloc.Project || !slices.Equal(expected, alloc.Ports) ||
		alloc.MainWorktree != isMain || alloc.Worktree != s.WorktreePath ||
		allocator.ValidateManagedDevResourceBinding(fresh, alloc.ToRegistryEntry()) != nil ||
		fresh.DatabaseTemplate() != s.ProjectConfig.DatabaseTemplate() ||
		!slices.Equal(fresh.DatabaseConnArgs(), s.ProjectConfig.DatabaseConnArgs()) ||
		policy.ValidateAllocation(map[string]any(alloc.ToRegistryEntry())) != nil {
		return fmt.Errorf("app-managed dev allocation or project changed before setup effects")
	}
	if err := s.validateManagedDevSQLiteFiles(fresh, alloc.Databases); err != nil {
		return err
	}
	s.ProjectConfig = fresh
	if s.Allocator != nil {
		s.Allocator.ProjectConfig = fresh
	}
	return nil
}

func (s *Setup) runPostAllocation(alloc *allocator.Allocation, redisURL string) error {
	if devresources.Active() {
		if requested, err := devresources.RedisRequested(s.ProjectConfig); err != nil || requested && redisURL != devresources.RedisURL {
			return fmt.Errorf("app-managed dev Redis connection changed before setup effects")
		}
		if err := s.revalidateManagedDevAllocation(alloc); err != nil {
			return err
		}
	}
	if err := s.copyFiles(); err != nil {
		return fmt.Errorf("copying configured files: %w", err)
	}

	interpMap := alloc.ToInterpolationMap()
	envVars, err := s.buildEnvVars(interpMap, redisURL)
	if err != nil {
		return fmt.Errorf("resolving env vars: %w", err)
	}
	if err := s.writeEnvFile(envVars); err != nil {
		return fmt.Errorf("writing env file: %w", err)
	}

	if s.Options.RefreshOnly {
		s.configureEditor(alloc)
		return nil
	}

	if alloc.PrimaryDatabase() != "" && (!alloc.Reused || s.Options.CompleteAllocation != "") {
		if s.ProjectConfig.DatabaseSyncOnCreate() && s.Options.CompleteAllocation == "" {
			if err := s.syncTemplateDatabase(); err != nil {
				return err
			}
		}
		if err := s.cloneDatabase(alloc); err != nil {
			return err
		}
	}

	if err := s.runHooks("pre_setup"); err != nil {
		return err
	}

	if err := s.runSetupCommands(); err != nil {
		return &SetupCommandError{Err: err}
	}

	s.configureEditor(alloc)

	if err := s.runHooks("post_setup"); err != nil {
		s.warn("post_setup hook failed: %s", err)
	}

	return nil
}

func (s *Setup) printDryRun(alloc *allocator.Allocation, redisURL string) error {
	worktreeName := filepath.Base(s.WorktreePath)

	if alloc.Reused {
		s.log("[dry-run] Would reuse existing allocation for '%s'", worktreeName)
		if alloc.RedisMoved {
			s.log("[dry-run] Would move '%s' onto its own Redis database (db %d)", worktreeName, alloc.RedisDB)
		}
	} else {
		s.log("[dry-run] Would allocate for '%s'", worktreeName)
	}

	if len(alloc.Ports) > 1 {
		s.detail("  Ports:    %s", format.JoinInts(alloc.Ports, ", "))
	} else {
		s.detail("  Port:     %d", alloc.Port)
	}
	if db := alloc.PrimaryDatabase(); db != "" {
		s.detail("  Database: %s", db)
	}
	s.detail("  Redis:    %s", redisURL)
	s.detail("  Dir:      %s", s.WorktreePath)

	interpMap := alloc.ToInterpolationMap()
	envVars, _ := s.buildEnvVars(interpMap, redisURL)
	s.detail("  Env vars:")
	for k, v := range envVars {
		s.detail("    %s=%s", k, v)
	}

	return nil
}

func (s *Setup) copyFiles() error {
	managed := devresources.Active()
	if managed {
		if err := validateManagedDevCopyFiles(s.WorktreePath, s.MainRepo, s.ProjectConfig); err != nil {
			return err
		}
	}
	files := s.ProjectConfig.CopyFiles()
	if len(files) == 0 {
		return nil
	}
	sourceRoot, err := openRoot(s.MainRepo, "copy_files source")
	if err != nil {
		return err
	}
	defer func() { _ = sourceRoot.Close() }()
	destinationRoot, err := openRoot(s.WorktreePath, "copy_files destination")
	if err != nil {
		return err
	}
	defer func() { _ = destinationRoot.Close() }()

	for _, file := range files {
		sourceName, err := containedRootName(sourceRoot, file, "copy_files source", true)
		if err != nil {
			return err
		}
		info, err := sourceRoot.Stat(sourceName)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("checking copy_files source %q within main repository: %w", file, err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("copy source %s is not a regular file", file)
		}
		destinationName, err := containedRootName(destinationRoot, file, "copy_files destination", false)
		if err != nil {
			return err
		}
		if err := destinationRoot.MkdirAll(filepath.Dir(destinationName), 0o755); err != nil {
			return fmt.Errorf("creating copy_files destination directory for %q within worktree: %w", file, err)
		}
		var data []byte
		if managed {
			data, info, err = readManagedCopySource(sourceRoot, sourceName)
		} else {
			data, err = sourceRoot.ReadFile(sourceName)
		}
		if err != nil {
			return fmt.Errorf("reading copy_files source %q within main repository: %w", file, err)
		}
		if managed {
			if err := validateManagedDevCopyFiles(s.WorktreePath, s.MainRepo, s.ProjectConfig); err != nil {
				return err
			}
		}
		if err := atomicWriteRoot(destinationRoot, destinationName, data, info.Mode().Perm()); err != nil {
			return fmt.Errorf("writing copy_files destination %q within worktree: %w", file, err)
		}
		s.log("Copied %s", file)
	}
	return nil
}

func readManagedCopySource(root *os.Root, path string) ([]byte, os.FileInfo, error) {
	before, err := root.Lstat(path)
	if err != nil || before.Mode()&os.ModeSymlink != 0 || !before.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("source is not a regular file")
	}
	stat, ok := before.Sys().(*syscall.Stat_t)
	if !ok || stat.Nlink != 1 {
		return nil, nil, fmt.Errorf("source must not be hard-linked")
	}
	handle, err := root.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	// This descriptor is read-only; the read result determines success.
	defer func() { _ = handle.Close() }()
	opened, err := handle.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(before, opened) {
		return nil, nil, fmt.Errorf("source identity changed")
	}
	data, err := io.ReadAll(handle)
	return data, opened, err
}

func (s *Setup) buildEnvVars(alloc interpolation.Allocation, redisURL string) (map[string]string, error) {
	branch, _ := alloc["branch"].(string)
	routerDomain := s.UserConfig.RouterDomain()
	if s.UserConfig.RouterMode() == config.RouterModeDisabled {
		routerDomain = ""
	}
	InjectRouterTokens(alloc, s.ProjectConfig.Project(), branch, routerDomain, s.UserConfig.TunnelDomain(""))
	if s.Resolver != nil {
		return BuildEnvVarsWithResolver(s.ProjectConfig, alloc, redisURL, s.Resolver)
	}
	return BuildEnvVars(s.ProjectConfig, alloc, redisURL), nil
}

// InjectRouterTokens adds router_url, router_host, tunnel_host, and
// tunnel_url to an allocation map so the corresponding env tokens can be
// resolved. router_* tokens are blank when the local router is disabled;
// tunnel_* tokens are blank when no tunnel domain is configured.
// router_domain is also populated as a backwards-compatible alias for
// router_host.
func InjectRouterTokens(alloc interpolation.Allocation, project, branch, routerDomain, tunnelDomain string) {
	routeKey := proxy.RouteKey(project, branch)

	if routerDomain == "" {
		alloc["router_url"] = ""
		alloc["router_host"] = ""
		alloc["router_domain"] = ""
	} else {
		alloc["router_url"] = fmt.Sprintf("https://%s.%s", routeKey, routerDomain)
		alloc["router_host"] = routerDomain
		alloc["router_domain"] = routerDomain
	}

	if tunnelDomain != "" {
		alloc["tunnel_host"] = tunnelDomain
		alloc["tunnel_url"] = fmt.Sprintf("https://%s.%s", routeKey, tunnelDomain)
	}
}

// BuildEnvVars resolves the env template from a project config against an
// allocation. Exported so gtl start can inject vars into the child process
// without going through a full Setup.
func BuildEnvVars(pc *config.ProjectConfig, alloc interpolation.Allocation, redisURL string) map[string]string {
	tmpl := pc.EnvTemplate()
	result := make(map[string]string, len(tmpl))
	for key, pattern := range tmpl {
		result[key] = interpolation.Interpolate(pattern, alloc, redisURL, pc.Project())
	}
	return result
}

// BuildEnvVarsWithResolver resolves env templates including {resolve:...}
// cross-worktree tokens. Returns an error if any resolve target is missing.
func BuildEnvVarsWithResolver(pc *config.ProjectConfig, alloc interpolation.Allocation, redisURL string, resolver interpolation.ResolveFunc) (map[string]string, error) {
	tmpl := pc.EnvTemplate()
	result := make(map[string]string, len(tmpl))
	for key, pattern := range tmpl {
		val, err := interpolation.InterpolateWithResolver(pattern, alloc, redisURL, pc.Project(), resolver)
		if err != nil {
			return nil, err
		}
		result[key] = val
	}
	return result, nil
}

// RegenerateEnvFile re-resolves env vars (including {resolve:...} tokens) and
// rewrites the env file for an existing allocation. Used by gtl link/unlink to
// immediately apply link changes without running full setup.
func RegenerateEnvFile(worktreePath string, uc *config.UserConfig) error {
	_, err := SyncRuntimeEnv(worktreePath, uc)
	return err
}

func (s *Setup) writeEnvFile(vars map[string]string) error {
	target := s.ProjectConfig.EnvFileTarget()
	worktreeRoot, err := openRoot(s.WorktreePath, "env_file.path")
	if err != nil {
		return err
	}
	defer func() { _ = worktreeRoot.Close() }()
	targetName, err := containedRootName(worktreeRoot, target, "env_file.path", false)
	if err != nil {
		return err
	}
	if err := worktreeRoot.MkdirAll(filepath.Dir(targetName), 0o755); err != nil {
		return fmt.Errorf("creating env_file.path directory for %q within worktree: %w", target, err)
	}

	// Seed from the main repo's env file only on first provisioning. On a
	// re-run (setup/refresh) the worktree env already exists and may hold
	// manual edits — copying the seed over it would destroy them before the
	// managed-env pass below re-applies Treeline's vars. Update-in-place instead.
	if _, err := worktreeRoot.Stat(targetName); err != nil {
		if !os.IsNotExist(err) {
			return fmt.Errorf("checking env_file.path %q within worktree: %w", target, err)
		}
		mainRoot, openErr := openRoot(s.MainRepo, "env_file.seed_from")
		if openErr != nil {
			return openErr
		}
		defer func() { _ = mainRoot.Close() }()
		sourceName, nameErr := seedEnvName(mainRoot, s.ProjectConfig, true)
		if nameErr != nil {
			return nameErr
		}
		if data, err := mainRoot.ReadFile(sourceName); err == nil {
			if err := atomicWriteRoot(worktreeRoot, targetName, data, platform.PrivateFileMode); err != nil {
				return fmt.Errorf("seeding env file: %w", err)
			}
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("reading env_file.seed_from %q within main repository: %w", s.ProjectConfig.EnvFileSource(), err)
		}
	}

	addParallelWorkers(vars, s.ProjectConfig, s.UserConfig, worktreeRoot, targetName, filepath.Join(s.WorktreePath, targetName))
	if err := writeManagedEnvRoot(worktreeRoot, targetName, filepath.Join(s.WorktreePath, targetName), vars); err != nil {
		return err
	}

	s.log("%s written", target)
	return nil
}

func (s *Setup) syncTemplateDatabase() error {
	migrateCmd := s.ProjectConfig.MigrateCommand()
	if migrateCmd == "" {
		s.warn("database.sync_on_create is set but commands.migrate is not configured in .treeline.yml — skipping template sync")
		return nil
	}

	err := UpdateTemplateDatabase(context.Background(), s.MainRepo, s.ProjectConfig, s.Log)
	var configErr *TemplateConfigError
	if !s.Options.StrictDB && errors.As(err, &configErr) {
		s.warn("Template database was NOT refreshed: %s. Continuing with the existing template.\n%s", configErr.Message, configErr.Hint)
		return nil
	}
	return err
}

func (s *Setup) handleProjectRename() error {
	// Never treat an unreadable or unparseable config as a rename: Project()
	// falls back to the directory name in that case, which would look like a
	// rename and drop the recorded database. Refuse rather than risk data loss.
	if err := s.ProjectConfig.LoadError(); err != nil {
		return err
	}
	entry := s.Registry.Find(s.WorktreePath)
	if entry == nil {
		return nil
	}
	entryProject := registry.GetString(entry, "project")
	if entryProject == s.ProjectConfig.Project() {
		return nil
	}
	oldDB := registry.GetString(entry, "database")
	template := s.ProjectConfig.DatabaseTemplate()
	isMain := s.WorktreePath == s.MainRepo
	switch {
	case oldDB != "" && (oldDB == template || isMain):
		// A template database is never dropped on rename. For a main repo the
		// registry's "database" IS the template (allocateMain stores
		// DatabaseTemplate() verbatim), and the project name doesn't feed into
		// the template's name — so a rename records the same DB again and the
		// drop would only destroy the clone source cloneDatabase needs next.
		// The name compare catches a worktree whose pattern resolved to the
		// template; the isMain check catches a main repo whose template config
		// was renamed in the same edit (stored name no longer matches). Keep it
		// and just re-provision — cloneDatabase skips when the DB already exists.
		s.log("Project renamed %s → %s, keeping template database %s (use `gtl rename` for a proper project rename)", entryProject, s.ProjectConfig.Project(), oldDB)
		s.dropStaleExtraDatabases(entry)
	case oldDB != "":
		s.log("Project renamed %s → %s, dropping database %s", entryProject, s.ProjectConfig.Project(), oldDB)
		adapterName := registry.GetString(entry, "database_adapter")
		if adapter, err := database.ForAdapter(adapterName, s.ProjectConfig.DatabaseConnArgs()); err == nil {
			dbPath := oldDB
			if adapterName == "sqlite" {
				dbPath = filepath.Join(s.WorktreePath, oldDB)
			}
			if exists, err := adapter.Exists(dbPath); err == nil && exists {
				if err := adapter.Drop(dbPath); err != nil {
					s.warn("failed to drop %s: %v", oldDB, err)
				}
			}
		}
		s.dropStaleExtraDatabases(entry)
	default:
		s.log("Project renamed %s → %s, re-provisioning", entryProject, s.ProjectConfig.Project())
	}
	if _, err := s.Registry.Release(s.WorktreePath); err != nil {
		return fmt.Errorf("releasing stale registry entry: %w", err)
	}
	return nil
}

// dropStaleExtraDatabases drops the auxiliary databases of a stale registry
// entry that is about to be discarded. Extras are framework-built and
// disposable; once the entry is released nothing tracks them anymore, so
// leaving them behind would orphan them permanently.
func (s *Setup) dropStaleExtraDatabases(entry registry.Allocation) {
	names := registry.ExtractDatabases(entry)
	if len(names) < 2 {
		return
	}
	adapterName := registry.GetString(entry, "database_adapter")
	adapter, err := database.ForAdapter(adapterName, s.ProjectConfig.DatabaseConnArgs())
	if err != nil {
		s.warn("cannot drop auxiliary databases %s: %v", strings.Join(names[1:], ", "), err)
		return
	}
	for _, name := range names[1:] {
		if s.ProjectConfig.IsTemplateDatabase(name) {
			s.log("Keeping template database %s (clone source)", name)
			continue
		}
		dbPath := name
		if adapterName == "sqlite" {
			dbPath = filepath.Join(s.WorktreePath, name)
		}
		s.log("Dropping auxiliary database %s", name)
		if err := adapter.Drop(dbPath); err != nil {
			s.warn("failed to drop %s: %v", name, err)
		}
	}
}

func (s *Setup) cloneDatabase(alloc *allocator.Allocation) error {
	adapterName := s.ProjectConfig.DatabaseAdapter()
	factory := database.ForAdapter
	if devresources.Active() {
		factory = database.ForCheckedCleanup
	}
	adapter, err := factory(adapterName, s.ProjectConfig.DatabaseConnArgs())
	if err != nil {
		return err
	}
	return s.cloneDatabaseWith(adapter, adapterName, alloc)
}

// cloneDatabaseWith is the database ladder: clone from the template when it
// exists; when it doesn't, try to provision it (same idempotent step as
// `gtl provision`); failing that, create an empty database with the allocated
// name; failing even that, record the degradation and let setup continue.
// Database trouble never fails worktree creation unless Options.StrictDB is
// set — the same boundary SetupCommandError draws for user commands.
// Split from cloneDatabase so tests can inject a fake adapter.
func (s *Setup) cloneDatabaseWith(adapter database.Adapter, adapterName string, alloc *allocator.Allocation) error {
	managed := devresources.Active()
	validate := func() error {
		if !managed {
			return nil
		}
		if err := s.revalidateManagedDevAllocation(alloc); err != nil {
			return err
		}
		if adapterName != s.ProjectConfig.DatabaseAdapter() {
			return fmt.Errorf("app-managed dev database adapter changed before setup effects")
		}
		return nil
	}
	if err := validate(); err != nil {
		return err
	}
	template := s.ProjectConfig.DatabaseTemplate()
	if template == "" {
		return nil
	}

	primary := alloc.PrimaryDatabase()
	target := primary

	// SQLite uses file paths relative to the worktree/main repo
	if adapterName == "sqlite" {
		target = filepath.Join(s.WorktreePath, primary)
		template = filepath.Join(s.MainRepo, template)
	}

	fallback := func(reason string) error {
		if err := validate(); err != nil {
			return err
		}
		err := s.fallbackEmptyDatabase(adapter, primary, target, reason)
		if boundaryErr := validate(); boundaryErr != nil {
			return boundaryErr
		}
		return err
	}

	exists, err := adapter.Exists(target)
	if boundaryErr := validate(); boundaryErr != nil {
		return boundaryErr
	}
	if managed && err != nil && (adapterName == "postgresql" || errors.Is(err, os.ErrPermission)) {
		return err
	}
	if err != nil {
		return s.degradeDatabase(primary, "absent", fmt.Sprintf("cannot check for database %s: %v", primary, err))
	}
	if exists {
		s.log("Database %s already exists, skipping", primary)
		return nil
	}

	if s.Options.CompleteAllocation != "" && s.ProjectConfig.DatabaseSyncOnCreate() {
		if err := s.syncTemplateDatabase(); err != nil {
			return err
		}
	}
	templateExists, err := adapter.Exists(template)
	if boundaryErr := validate(); boundaryErr != nil {
		return boundaryErr
	}
	if managed && err != nil && (adapterName == "postgresql" || errors.Is(err, os.ErrPermission)) {
		return err
	}
	if err != nil {
		return s.degradeDatabase(primary, "absent", fmt.Sprintf("cannot check for template database %s: %v", s.ProjectConfig.DatabaseTemplate(), err))
	}
	if !templateExists {
		if managed && adapterName == "postgresql" {
			return fmt.Errorf("app-managed dev PostgreSQL template must already exist")
		}
		if managed && alloc.MainWorktree {
			return fmt.Errorf("app-managed dev SQLite main template is missing; setup cannot create the clone source")
		}
		mode, err := s.provisionTemplate(adapter, adapterName, template)
		if err != nil {
			return fallback(err.Error())
		}
		if mode == provision.DBModeEmpty {
			// The template now exists but holds no schema or data, so the
			// clone below produces an equally empty worktree database —
			// record that so no surface reports a healthy clone.
			if err := s.degradeDatabase(primary, "empty", fmt.Sprintf("template database %s was created empty (set provision.database.source or provision.database.hydrate to fill it)", s.ProjectConfig.DatabaseTemplate())); err != nil {
				return err
			}
		}
	}

	s.log("Cloning database %s → %s", s.ProjectConfig.DatabaseTemplate(), primary)
	if err := validate(); err != nil {
		return err
	}
	err = adapter.Clone(template, target)
	if boundaryErr := validate(); boundaryErr != nil {
		return boundaryErr
	}
	if managed && err != nil && (adapterName == "postgresql" || errors.Is(err, os.ErrPermission)) {
		return err
	}
	if err != nil {
		return fallback(err.Error())
	}
	return nil
}

// provisionTemplate brings a missing template database into existence via the
// provision database step, returning the mode it used. A nil error means the
// template exists now; an error explains why it still doesn't (the ladder
// falls through to the empty-database fallback with that reason).
func (s *Setup) provisionTemplate(adapter database.Adapter, adapterName, template string) (provision.DBMode, error) {
	templateName := s.ProjectConfig.DatabaseTemplate()
	if adapterName != "postgresql" {
		// Provision's database step drives pg tooling only (see gtl provision's
		// adapter guard); for SQLite a missing template file has no auto path.
		return "", fmt.Errorf("template database %s does not exist", templateName)
	}

	cfg := s.ProjectConfig.Provision()
	if !cfg.Present {
		// No provision: section — the repo never opted into gtl creating the
		// template. Creating it empty here would poison every later run: the
		// template would exist, clone cleanly, and no run would warn again.
		return "", fmt.Errorf("template database %s does not exist and no provision: section is configured (create it manually or add provision.database to .treeline.yml)", templateName)
	}
	if cfg.Database.Template != templateName {
		// provision: creates a different database than the one we clone from;
		// running it wouldn't help.
		return "", fmt.Errorf("template database %s does not exist", templateName)
	}
	if cfg.Database.Source != "" {
		if !cfg.Database.Auto {
			return "", fmt.Errorf("template database %s does not exist and hydrates from remote source %q, which is not run automatically (run 'gtl provision', or set provision.database.auto: true)", templateName, cfg.Database.Source)
		}
		if HydrateTemplateFromSource == nil {
			return "", fmt.Errorf("template database %s does not exist and source hydration is unavailable here (run 'gtl provision')", templateName)
		}
	}

	action := databaseAction(cfg)
	if action == nil {
		return "", fmt.Errorf("template database %s does not exist", templateName)
	}
	if s.Options.StrictDB && action.DBMode == provision.DBModeEmpty {
		// Provisioning could only produce an empty template, which strict mode
		// rejects anyway — fail before mutating the host.
		return "", fmt.Errorf("template database %s does not exist and provisioning would only create it empty", templateName)
	}

	// Same per-template serialization as Clone: a concurrent `gtl new` waits
	// here, then the re-probe below sees the template and skips.
	unlock, err := database.LockTemplate(templateName)
	if err != nil {
		return "", fmt.Errorf("template database %s does not exist (locking it failed: %v)", templateName, err)
	}
	defer unlock()

	// Re-probe under the lock: a concurrent run (or a manual createdb+migrate)
	// may have produced the template since the caller's check. Reporting the
	// planned mode for a template we didn't create would warn "created empty"
	// about a perfectly good database.
	if exists, err := adapter.Exists(templateName); err == nil && exists {
		return "", nil
	}

	s.log("Template database %s does not exist — provisioning", templateName)
	deps := provision.Deps{
		GOOS:     runtime.GOOS,
		DBExists: adapter.Exists,
		CreateDB: adapter.Create,
		RunInDir: func(dir, command string) error {
			cmd := exec.Command("sh", "-c", command)
			cmd.Dir = dir
			cmd.Stdout = s.Log
			cmd.Stderr = s.Log
			return cmd.Run()
		},
		HydrateFromSource: func(t, env string) error {
			return HydrateTemplateFromSource(s.ProjectConfig, t, env)
		},
		Log:  s.log,
		Warn: s.warn,
	}
	if err := provision.Run([]provision.Action{*action}, s.MainRepo, deps); err != nil {
		// The step may have created the template before failing (hydrate runs
		// after createdb; a source restore can die halfway). We know it did
		// not exist when we took the lock, so drop the partial remains —
		// leaving them would make every later run clone a broken template
		// without a warning.
		if exists, probeErr := adapter.Exists(templateName); probeErr == nil && exists {
			if dropErr := adapter.Drop(templateName); dropErr != nil {
				s.warn("could not remove partially provisioned template %s: %v", templateName, dropErr)
			} else {
				s.log("Removed partially provisioned template %s", templateName)
			}
		}
		return "", fmt.Errorf("provisioning template database %s failed: %v", templateName, err)
	}
	return action.DBMode, nil
}

// databaseAction extracts the database step from the provision plan, or nil
// when the config doesn't produce one.
func databaseAction(cfg config.ProvisionConfig) *provision.Action {
	for _, a := range provision.PlanConfig(cfg, runtime.GOOS) {
		if a.Kind == provision.ActionDatabase {
			return &a
		}
	}
	return nil
}

// fallbackEmptyDatabase creates an empty database with the allocated name so
// the worktree's env vars point at something real, then records the
// degradation. reason says why the template path didn't produce a clone.
func (s *Setup) fallbackEmptyDatabase(adapter database.Adapter, primary, target, reason string) error {
	if s.Options.StrictDB {
		return fmt.Errorf("database not cloned (--strict): %s", reason)
	}
	if err := adapter.Create(target); err != nil {
		if devresources.Active() && errors.Is(err, os.ErrPermission) {
			return err
		}
		return s.degradeDatabase(primary, "absent", fmt.Sprintf("%s; creating an empty database also failed: %v", reason, err))
	}
	s.log("Created empty database %s", primary)
	return s.degradeDatabase(primary, "empty", reason)
}

// degradeDatabase records a degraded database outcome and lets setup continue,
// or fails outright under StrictDB. An earlier recorded cause (e.g. "template
// created empty" before a failed clone) is kept, not overwritten — the first
// cause is usually the actionable one.
func (s *Setup) degradeDatabase(primary, state, reason string) error {
	if s.Options.StrictDB {
		return fmt.Errorf("database not cloned (--strict): %s", reason)
	}
	if prev := s.DBDegradation; prev != nil && prev.Database == primary {
		reason = prev.Reason + "; " + reason
	}
	s.DBDegradation = &DBDegradation{Database: primary, State: state, Reason: reason}
	return nil
}

// printDBDegradation renders the degradation warning as the last block of
// setup output, where it won't scroll away under setup-command noise.
func (s *Setup) printDBDegradation() {
	d := s.DBDegradation
	s.log("")
	if d.State == "absent" {
		s.warn("Database %s was NOT created — %s", d.Database, d.Reason)
	} else {
		s.warn("Database %s was created EMPTY (no schema, no data) — %s", d.Database, d.Reason)
	}
	s.warn("This will not self-heal on later runs.")
	s.warn("Once the template database exists, run 'gtl db reset' in this worktree to re-clone from it.")
}

func (s *Setup) runHooks(name string) error {
	hooks := s.ProjectConfig.Hooks()
	if hooks == nil {
		return nil
	}
	cmds, ok := hooks[name]
	if !ok || len(cmds) == 0 {
		return nil
	}
	return runHookCommands(name, cmds, s.WorktreePath, s.commandOutput(), func(f string, a ...any) {
		s.log(f, a...)
	})
}

func (s *Setup) commandOutput() io.Writer {
	if s.CommandOutput != nil {
		return s.CommandOutput
	}
	return os.Stdout
}

// RunHookCommands executes a list of hook commands in the given directory.
// The log function receives formatted status messages. Returns on first failure.
func RunHookCommands(hookName string, cmds []string, dir string, log func(string, ...any)) error {
	return runHookCommands(hookName, cmds, dir, os.Stdout, log)
}

func runHookCommands(hookName string, cmds []string, dir string, stdout io.Writer, log func(string, ...any)) error {
	for _, cmdStr := range cmds {
		if log != nil {
			log("Hook [%s]: %s", hookName, cmdStr)
		}
		cmd := exec.Command("sh", "-c", cmdStr)
		cmd.Dir = dir
		cmd.Stdout = stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("hook %s failed: %s: %w", hookName, cmdStr, err)
		}
	}
	return nil
}

func (s *Setup) runSetupCommands() error {
	for _, cmdStr := range s.ProjectConfig.SetupCommands() {
		s.log("Running: %s", cmdStr)
		cmd := exec.Command("sh", "-c", cmdStr)
		cmd.Dir = s.WorktreePath
		cmd.Stdout = s.commandOutput()
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("setup command failed: %s: %w", cmdStr, err)
		}
	}
	return nil
}

func (s *Setup) configureEditor(alloc *allocator.Allocation) {
	results := ConfigureEditor(s.WorktreePath, s.ProjectConfig, s.UserConfig, alloc.Port, alloc.Branch)
	for _, r := range results {
		if r.Err != nil {
			_, _ = fmt.Fprintln(s.Log, style.Warnf("%s: %v", r.Label, r.Err))
		} else if r.Path != "" {
			s.log("%s written to %s", r.Label, filepath.Base(r.Path))
		}
	}
}

// EditorResult captures the outcome of writing to one editor target.
type EditorResult struct {
	Label string
	Path  string
	Err   error
}

// ConfigureEditor resolves editor settings from project/user config and writes
// to all detected editor targets. Extracted so both gtl setup and gtl editor refresh
// can share the same logic.
func ConfigureEditor(worktreePath string, pc *config.ProjectConfig, uc *config.UserConfig, port int, branch string) []EditorResult {
	editorCfg := pc.Editor()
	if editorCfg == nil {
		return nil
	}

	project := pc.Project()
	routerDomain := uc.RouterDomain()
	routerURL := ""
	if uc.RouterMode() != config.RouterModeDisabled {
		routeKey := proxy.RouteKey(project, branch)
		routerURL = fmt.Sprintf("https://%s.%s", routeKey, routerDomain)
	}

	replacer := strings.NewReplacer(
		"{project}", project,
		"{port}", fmt.Sprintf("%d", port),
		"{branch}", branch,
		"{url}", fmt.Sprintf("http://localhost:%d", port),
		"{router_url}", routerURL,
	)

	title := ""
	if t := editorCfg["title"]; t != "" {
		title = replacer.Replace(t)
	}

	color := ""
	if c := editorCfg["color"]; c != "" {
		if c == "auto" {
			color = editor.ColorForBranch(branch)
		} else {
			color = c
		}
	}
	if uc := uc.EditorColor(project, branch); uc != "" {
		color = uc
	}

	theme := editorCfg["theme"]
	if ut := uc.EditorTheme(project, branch); ut != "" {
		theme = ut
	}

	if title == "" && color == "" && theme == "" {
		return nil
	}

	var results []EditorResult

	vsSettings := editor.VSCodeSettings{
		Title: title,
		Color: color,
		Theme: theme,
	}
	target, err := editor.WriteVSCode(worktreePath, vsSettings)
	results = append(results, EditorResult{Label: "Editor settings", Path: target, Err: err})

	if color != "" && editor.DetectJetBrains(worktreePath) {
		target, err := editor.WriteJetBrains(worktreePath, color)
		results = append(results, EditorResult{Label: "JetBrains project color", Path: target, Err: err})
	}

	return results
}

func (s *Setup) detectBranch() string {
	return worktree.CurrentBranch(s.WorktreePath)
}

func (s *Setup) log(format string, args ...any) {
	if format == "" {
		_, _ = fmt.Fprintln(s.Log)
		return
	}
	_, _ = fmt.Fprintln(s.Log, style.Actionf(format, args...))
}

// detail writes a subordinate line without the ==> prefix.
func (s *Setup) detail(format string, args ...any) {
	_, _ = fmt.Fprintf(s.Log, format+"\n", args...)
}

// warn writes a warning line using the Warning: prefix.
func (s *Setup) warn(format string, args ...any) {
	_, _ = fmt.Fprintln(s.Log, style.Warnf(format, args...))
}
