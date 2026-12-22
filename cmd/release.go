package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/git-treeline/cli/internal/config"
	"github.com/git-treeline/cli/internal/confirm"
	"github.com/git-treeline/cli/internal/format"
	"github.com/git-treeline/cli/internal/proxy"
	"github.com/git-treeline/cli/internal/registry"
	"github.com/git-treeline/cli/internal/service"
	"github.com/git-treeline/cli/internal/setup"
	"github.com/git-treeline/cli/internal/style"
	"github.com/git-treeline/cli/internal/supervisor"
	"github.com/git-treeline/cli/internal/worktree"
	"github.com/spf13/cobra"
)

var (
	releaseDropDB         bool
	releaseProject        string
	releaseAll            bool
	releaseForce          bool
	releaseDryRun         bool
	releaseRemoveWorktree bool
)

func init() {
	releaseCmd.Flags().BoolVar(&releaseDropDB, "drop-db", false, "Also drop the database")
	releaseCmd.Flags().BoolVar(&releaseRemoveWorktree, "remove-worktree", false, "Also remove the git worktree directory")
	releaseCmd.Flags().StringVar(&releaseProject, "project", "", "Release all allocations for a project")
	releaseCmd.Flags().BoolVar(&releaseAll, "all", false, "Release all allocations across all projects")
	releaseCmd.Flags().BoolVarP(&releaseForce, "force", "f", false, "Skip confirmation prompt")
	releaseCmd.Flags().BoolVar(&releaseDryRun, "dry-run", false, "Show what would be released without doing it")
	rootCmd.AddCommand(releaseCmd)
}

var releaseCmd = &cobra.Command{
	Use:   "release [PATH]",
	Short: "Release allocated resources for a worktree",
	Args: func(cmd *cobra.Command, args []string) error {
		if archiveCommand(cmd) {
			return nil // answered as JSON
		}
		return cobra.MaximumNArgs(1)(cmd, args)
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		if releaseArchive {
			return runArchiveCommand(cmd, args)
		}
		if releaseArchiveCheck || releaseArchiveJSON || releaseArchiveDiscard != "" {
			return fmt.Errorf("--check, --discard and --json require --archive")
		}
		modes := 0
		if len(args) > 0 {
			modes++
		}
		if releaseProject != "" {
			modes++
		}
		if releaseAll {
			modes++
		}
		if modes > 1 {
			return cliErr(cmd, errMutuallyExclusive("PATH, --project, and --all"))
		}

		if releaseProject != "" {
			return cliErr(cmd, runReleaseBatch(releaseProject, false))
		}
		if releaseAll {
			return cliErr(cmd, runReleaseBatch("", true))
		}

		return cliErr(cmd, runReleaseSingleContext(cmd.Context(), args))
	},
}

func runReleaseSingle(args []string) error {
	return runReleaseSingleContext(context.Background(), args)
}

func runReleaseSingleContext(ctx context.Context, args []string) error {
	path := "."
	if len(args) > 0 {
		path = args[0]
	}
	absPath, err := registry.CanonicalLifecycleTarget(path)
	if err != nil {
		return err
	}

	reg := registry.New("")
	var locks *registry.LifecycleLocks
	if !releaseDryRun {
		locks, err = acquireCommandLifecycleLocks(ctx, []string{absPath})
		if err != nil {
			return err
		}
		// Cleanup does not change the completed operation or its receipt.
		defer func() { _ = locks.Close() }()
	}
	alloc, err := reg.FindForRelease(absPath)
	if err != nil {
		return fmt.Errorf("cannot read release allocation: %w", err)
	}
	if err := checkReleaseReservation(reg, absPath, alloc); err != nil {
		return fmt.Errorf("cannot read release allocation: %w", err)
	}
	if releaseRemoveWorktree {
		if _, err := os.Stat(absPath); err == nil {
			if _, err := worktree.ValidateRemoval(absPath); err != nil {
				return err
			}
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	if alloc == nil {
		if releaseRemoveWorktree {
			if _, err := os.Stat(absPath); err == nil {
				unpushed := worktree.UnpushedCommitCount(absPath)
				if unpushed > 0 {
					branch := worktree.CurrentBranch(absPath)
					fmt.Println()
					fmt.Println(style.Warnf("Branch %q has %d unpushed commit(s).", branch, unpushed))
					fmt.Println(style.Dimf("  These commits may be lost if you remove the worktree."))
					fmt.Println()
				}
				if releaseDryRun {
					fmt.Printf("Would remove worktree %s. (dry-run)\n", filepath.Base(absPath))
					return nil
				}
				if !confirm.Prompt("Remove worktree?", releaseForce, nil) {
					fmt.Println("Aborted.")
					return nil
				}
				return removeWorktreeDir(absPath, releaseForce)
			}
		}
		return errNoAllocation(absPath)
	}

	fa := format.Allocation(alloc)
	ports := format.GetPorts(fa)
	name := format.DisplayName(fa)
	db := strings.Join(registry.ExtractDatabases(alloc), ", ")

	line := fmt.Sprintf("Release: %s", name)
	if len(ports) > 0 {
		line += fmt.Sprintf("  (port %s)", format.JoinInts(ports, ", "))
	}
	if db != "" {
		line += fmt.Sprintf("  db:%s", db)
	}
	fmt.Println(line)

	unpushed := worktree.UnpushedCommitCount(absPath)
	if unpushed > 0 {
		branch := worktree.CurrentBranch(absPath)
		fmt.Println()
		fmt.Println(style.Warnf("Branch %q has %d unpushed commit(s).", branch, unpushed))
		fmt.Println(style.Dimf("  These commits may be lost if you remove the worktree."))
		fmt.Println()
	}

	// Key the releasing set by the entry's STORED worktree path: the
	// registry stores symlink-resolved paths (macOS /tmp → /private/tmp),
	// so the raw absPath may never match and the entry's own databases
	// would land in the keep-set, silently blocking their drop.
	storedPath := registry.GetString(alloc, "worktree")
	settings := releaseConfigFor(alloc, reg.Allocations())
	printTestDatabasePlan(os.Stdout, planReleasedTestDatabases(alloc, settings, keptDatabaseNames(reg.Allocations(), map[string]bool{storedPath: true})))

	if releaseDryRun {
		fmt.Println("Would release. (dry-run)")
		return nil
	}

	if !confirm.Prompt("Release?", releaseForce, nil) {
		fmt.Println("Aborted.")
		return nil
	}

	if handled, err := releaseTrackedAllocation(ctx, reg, locks, alloc, releaseDropDB, releaseRemoveWorktree, releaseForce); handled {
		if err != nil {
			return err
		}
		fmt.Printf("==> Released resources for %s\n", filepath.Base(absPath))
		return nil
	}

	hooks := config.LoadProjectConfig(absPath).Hooks()
	if err := runReleaseHook("pre_release", hooks["pre_release"], absPath); err != nil {
		if !releaseForce {
			return fmt.Errorf("%w — release aborted", err)
		}
		fmt.Fprintf(os.Stderr, "Warning: %s — continuing (--force)\n", err)
	}

	if releaseDropDB {
		keep := keptDatabaseNames(reg.Allocations(), map[string]bool{storedPath: true})
		if err := format.DropSingleDB(fa, absPath, keep); err != nil {
			return err
		}
	}

	if _, err := reg.Release(absPath); err != nil {
		return fmt.Errorf("failed to release allocation: %w", err)
	}
	// Tear down runtime state left behind by the allocation: stop the worktree's
	// supervisor (which otherwise keeps holding the port) and drop its managed
	// /etc/hosts entry. Runs after the registry removal so hosts re-sync reflects
	// the new route set. The development DB drop stays opt-in above; test
	// databases always go.
	teardownRuntimeState([]registry.Allocation{alloc})
	reportTestDatabaseDrop(os.Stdout, os.Stderr, dropReleasedTestDatabases(alloc, settings, liveDatabaseNames(reg), false))
	fmt.Printf("==> Released resources for %s\n", filepath.Base(absPath))

	if len(ports) > 1 {
		fmt.Printf("  Ports:    %s\n", format.JoinInts(ports, ", "))
	} else if len(ports) == 1 {
		fmt.Printf("  Port:     %d\n", ports[0])
	}
	if db != "" {
		fmt.Printf("  Databases: %s\n", db)
	}

	if releaseRemoveWorktree {
		if err := removeWorktreeDir(absPath, releaseForce); err != nil {
			return err
		}
	}

	if err := runReleaseHook("post_release", hooks["post_release"], absPath); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: %s\n", err)
	}

	return nil
}

func runReleaseBatch(project string, all bool) error {
	reg := registry.New("")
	current, err := reg.ReleasePreflight()
	if err != nil {
		return fmt.Errorf("cannot read release allocations: %w", err)
	}
	var allocs []registry.Allocation
	for _, allocation := range current {
		if all || registry.GetString(allocation, "project") == project {
			allocs = append(allocs, allocation)
		}
	}

	if len(allocs) == 0 {
		if all {
			fmt.Println("No allocations found.")
		} else {
			fmt.Printf("No allocations for project %q.\n", project)
		}
		return nil
	}

	projects := make(map[string]bool)
	for _, a := range allocs {
		if p, ok := a["project"].(string); ok {
			projects[p] = true
		}
	}

	if all {
		fmt.Printf("This will release ALL %d allocation(s) across %d project(s):\n", len(allocs), len(projects))
	} else {
		fmt.Printf("This will release %d allocation(s) for %s:\n", len(allocs), project)
	}

	for _, a := range allocs {
		fa := format.Allocation(a)
		ports := format.GetPorts(fa)
		name := format.DisplayName(fa)
		db := strings.Join(registry.ExtractDatabases(a), ", ")
		proj := format.GetStr(fa, "project")

		var line string
		if len(ports) == 0 {
			line = fmt.Sprintf("  (no port)  %s", name)
			if all {
				line = fmt.Sprintf("  [%s] (no port)  %s", proj, name)
			}
		} else {
			line = fmt.Sprintf("  :%d  %s", ports[0], name)
			if all {
				line = fmt.Sprintf("  [%s] :%d  %s", proj, ports[0], name)
			}
		}
		if db != "" {
			line += fmt.Sprintf("  db:%s", db)
		}
		fmt.Println(line)

		wt := format.GetStr(fa, "worktree")
		if wt != "" {
			if _, err := os.Stat(wt); err == nil {
				fmt.Printf("    (worktree dir still exists at %s)\n", wt)
			}
		}
		printTestDatabasePlan(os.Stdout, planReleasedTestDatabases(a, releaseConfigFor(a, current), keptDatabaseNames(current, releasingPaths(allocs))))
	}

	if releaseDryRun {
		fmt.Printf("\nWould release %d allocation(s). (dry-run)\n", len(allocs))
		return nil
	}

	if !confirm.Prompt("Release all?", releaseForce, nil) {
		fmt.Println("Aborted.")
		return nil
	}

	count, err := releaseAndTeardown(reg, allocs, releaseDropDB, releaseRemoveWorktree, releaseForce)
	if err != nil {
		return err
	}

	fmt.Printf("Released %d allocation(s).\n", count)
	return nil
}

// releaseAndTeardown shares batch admission across release and prune. Tracked
// allocations use the retained release executor; legacy allocations alone
// continue through the compatibility teardown below.
func releaseAndTeardown(reg *registry.Registry, allocs []registry.Allocation, dropDB, removeWT, force bool) (int, error) {
	if len(allocs) == 0 {
		return 0, nil
	}
	targets := make([]string, 0, len(allocs))
	for _, allocation := range allocs {
		targets = append(targets, registry.GetString(allocation, "worktree"))
	}
	locks, err := acquireCommandLifecycleLocks(context.Background(), targets)
	if err != nil {
		return 0, err
	}
	// Cleanup does not change the completed operation or its receipt.
	defer func() { _ = locks.Close() }()
	for i, allocation := range allocs {
		if err := checkReleaseReservation(reg, targets[i], allocation); err != nil {
			return 0, err
		}
	}
	current, err := reg.ReleasePreflight()
	if err != nil {
		return 0, err
	}
	snapshots := make(map[string][]byte)
	for _, allocation := range current {
		snapshots[registry.GetString(allocation, "worktree")], err = json.Marshal(allocation)
		if err != nil {
			return 0, err
		}
	}
	for _, allocation := range allocs {
		target := registry.GetString(allocation, "worktree")
		snapshot, err := json.Marshal(allocation)
		if err != nil || !bytes.Equal(snapshot, snapshots[target]) {
			return 0, fmt.Errorf("stale or duplicate release allocation for %q", target)
		}
		delete(snapshots, target)
	}
	if removeWT {
		for _, a := range allocs {
			p := registry.GetString(a, "worktree")
			if _, err := os.Stat(p); err == nil {
				if _, err := worktree.ValidateRemoval(p); err != nil {
					return 0, err
				}
			} else if !os.IsNotExist(err) {
				return 0, err
			}
		}
	}
	allocs, trackedCount, err := releaseTrackedAllocations(context.Background(), reg, locks, allocs, dropDB, removeWT, force)
	if err != nil {
		return trackedCount, err
	}
	if len(allocs) == 0 {
		return trackedCount, nil
	}
	allocs, postHooks := runPreReleaseHooks(allocs, force, runReleaseHook)
	if len(allocs) == 0 {
		return trackedCount, nil
	}

	if dropDB {
		formatAllocs := make([]format.Allocation, len(allocs))
		releasing := make(map[string]bool, len(allocs))
		for i, a := range allocs {
			formatAllocs[i] = format.Allocation(a)
			releasing[registry.GetString(a, "worktree")] = true
		}
		if err := format.DropDatabases(formatAllocs, keptDatabaseNames(reg.Allocations(), releasing)); err != nil {
			return trackedCount, err
		}
	}

	paths := make([]string, 0, len(allocs))
	settings := make([]*config.ProjectConfig, len(allocs))
	for i, a := range allocs {
		if wt := format.GetStr(format.Allocation(a), "worktree"); wt != "" {
			paths = append(paths, wt)
		}
		settings[i] = releaseConfigFor(a, current)
	}

	count, err := reg.ReleaseMany(paths)
	if err != nil {
		return trackedCount, err
	}

	teardownRuntimeState(allocs)
	live := liveDatabaseNames(reg)
	for i, a := range allocs {
		reportTestDatabaseDrop(os.Stdout, os.Stderr, dropReleasedTestDatabases(a, settings[i], live, false))
	}

	if removeWT {
		for _, p := range paths {
			if err := removeWorktreeDir(p, force); err != nil {
				return trackedCount + count, err
			}
		}
	}

	for _, h := range postHooks {
		if err := runReleaseHook("post_release", h.cmds, h.worktree); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: %s\n", err)
		}
	}
	return trackedCount + count, nil
}

// checkReleaseReservation admits a release of path. A tracked allocation goes
// through the checked executor, whose start supersedes an operation that did
// nothing; the compatibility path cannot, so it refuses any unfinished one.
func checkReleaseReservation(reg *registry.Registry, path string, allocation registry.Allocation) error {
	if allocation != nil {
		if binding, err := registry.AllocationRuntimeBinding(allocation); err == nil && binding.Kind != "unknown" {
			_, err := reg.CheckNewRelease(path)
			return err
		}
	}
	return reg.CheckReleaseReservations([]string{path})
}

// releaseHookEntry pairs a worktree with its post_release commands, captured
// before the release runs — the worktree dir (and the .treeline.yml declaring
// the hook) may be gone by the time post_release fires.
type releaseHookEntry struct {
	worktree string
	cmds     []string
}

// runPreReleaseHooks runs each allocation's pre_release hook before the batch
// tail does anything destructive, matching single-release semantics where the
// hook gates the release. A failing hook drops only that allocation from the
// batch (its resources stay allocated) so one bad hook can't block the other
// teardowns — unless force is set, in which case a hook failure warns and the
// release proceeds anyway (a broken hook must not hold resources hostage on
// the aggressive paths). The hook runner is injected so tests can observe
// calls without spawning shells.
func runPreReleaseHooks(allocs []registry.Allocation, force bool, runHook func(name string, cmds []string, dir string) error) ([]registry.Allocation, []releaseHookEntry) {
	kept := make([]registry.Allocation, 0, len(allocs))
	var post []releaseHookEntry
	for _, a := range allocs {
		wt := format.GetStr(format.Allocation(a), "worktree")
		if wt == "" {
			kept = append(kept, a)
			continue
		}
		hooks := config.LoadProjectConfig(wt).Hooks()
		if err := runHook("pre_release", hooks["pre_release"], wt); err != nil {
			if !force {
				fmt.Fprintf(os.Stderr, "Warning: %s — skipping release of %s\n", err, filepath.Base(wt))
				continue
			}
			fmt.Fprintf(os.Stderr, "Warning: %s — continuing (--force)\n", err)
		}
		if cmds := hooks["post_release"]; len(cmds) > 0 {
			post = append(post, releaseHookEntry{worktree: wt, cmds: cmds})
		}
		kept = append(kept, a)
	}
	return kept, post
}

// releasingPaths keys allocations by their stored worktree paths, the form
// keptDatabaseNames expects.
func releasingPaths(allocs []registry.Allocation) map[string]bool {
	paths := make(map[string]bool, len(allocs))
	for _, a := range allocs {
		paths[registry.GetString(a, "worktree")] = true
	}
	return paths
}

// keptDatabaseNames returns every database name tracked by registry entries
// other than the ones being released, keyed for the shard-pattern drop guard:
// a live worktree's database can never be dropped even if a released
// worktree's name collides or shard-overlaps it. The releasing set must be
// keyed by the entries' stored worktree paths (symlink-resolved at allocation
// time), not by caller-supplied paths.
func keptDatabaseNames(allocs []registry.Allocation, releasing map[string]bool) map[string]bool {
	keep := map[string]bool{}
	for _, a := range allocs {
		if releasing[registry.GetString(a, "worktree")] {
			continue
		}
		for _, name := range registry.ExtractDatabases(a) {
			keep[name] = true
		}
	}
	return keep
}

// runReleaseHook runs one release lifecycle hook's commands in dir. An empty
// command list is a no-op.
func runReleaseHook(name string, cmds []string, dir string) error {
	if len(cmds) == 0 {
		return nil
	}
	return setup.RunHookCommands(name, cmds, dir, func(f string, a ...any) {
		fmt.Printf("==> "+f+"\n", a...)
	})
}

// teardownRuntimeState cleans up the non-registry runtime state left behind
// after allocations are released or pruned: each worktree's supervisor process
// (which keeps holding the allocated port until told to shut down) and the
// worktree's managed /etc/hosts entry. Routes self-heal via the router's
// registry refresh, so routing is deliberately untouched here.
//
// Call this AFTER the allocations have been removed from the registry: the
// hosts re-sync recomputes the managed block from current registry state, so
// the released worktrees must already be gone for their entries to drop.
func teardownRuntimeState(released []registry.Allocation) {
	teardownRuntimeStateWith(released, stopWorktreeSupervisor, cleanManagedHosts)
}

// teardownRuntimeStateWith is the testable core of teardownRuntimeState with
// the supervisor-stop and hosts-cleanup seams injected, so tests can assert
// which worktrees are stopped without touching real sockets or /etc/hosts.
func teardownRuntimeStateWith(released []registry.Allocation, stopSupervisor func(string), cleanHosts func([]registry.Allocation)) {
	for _, a := range released {
		wt := format.GetStr(format.Allocation(a), "worktree")
		if wt == "" {
			continue
		}
		stopSupervisor(wt)
	}
	cleanHosts(released)
}

// stopWorktreeSupervisor asks a worktree's supervisor to shut down via its
// control socket. Best-effort: a missing socket ("not running") and any other
// send error are ignored, since teardown must not fail just because the
// supervisor was never started or already exited.
func stopWorktreeSupervisor(worktreePath string) {
	sock := supervisor.SocketPath(worktreePath)
	if _, err := os.Stat(sock); err != nil {
		return // no socket — supervisor not running
	}
	_, _ = supervisor.Send(sock, "shutdown")
}

// cleanManagedHosts re-syncs the managed /etc/hosts block after the given
// worktrees have been released, but only when hosts-sync is actually active
// (a managed block exists) AND at least one released worktree had an entry in
// it. This keeps `gtl release`/`gtl prune` from prompting for sudo on machines
// that never opted into hosts management. Route hostnames are recomputed from
// the current (already-released) registry, so the removed entries drop out.
func cleanManagedHosts(released []registry.Allocation) {
	managed, err := service.ManagedHosts()
	if err != nil || len(managed) == 0 {
		return // hosts-sync not active — nothing managed to clean
	}
	domain := config.LoadUserConfig("").RouterDomain()
	if !hostsCleanupNeeded(released, managed, domain) {
		return
	}

	if err := service.SyncHosts(routeHostnames(domain)); err != nil {
		fmt.Fprintln(os.Stderr, style.Warnf("could not update /etc/hosts: %v", err))
	}
}

// hostsCleanupNeeded reports whether a hosts re-sync is warranted: true only
// when at least one released allocation's route hostname appears in the
// currently managed /etc/hosts block. Pure decision logic, so the "don't
// prompt for sudo unless we actually manage one of these entries" rule can be
// tested without reading /etc/hosts.
func hostsCleanupNeeded(released []registry.Allocation, managed []string, domain string) bool {
	if len(managed) == 0 {
		return false
	}
	have := make(map[string]bool, len(managed))
	for _, h := range managed {
		have[h] = true
	}
	for _, a := range released {
		fa := format.Allocation(a)
		project := format.GetStr(fa, "project")
		if project == "" {
			continue
		}
		host := proxy.RouteKey(project, format.GetStr(fa, "branch")) + "." + domain
		if have[host] {
			return true
		}
	}
	return false
}

// isInsideDir reports whether cwd is equal to or a child of dir.
func isInsideDir(cwd, dir string) bool {
	return cwd == dir || strings.HasPrefix(cwd+string(os.PathSeparator), dir+string(os.PathSeparator))
}

func removeWorktreeDir(absPath string, force bool) error {
	if _, err := os.Stat(absPath); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	mainRepo, err := worktree.ValidateRemoval(absPath)
	if err != nil {
		return err
	}
	absPath, err = filepath.EvalSymlinks(absPath)
	if err != nil {
		return err
	}
	absPath, err = filepath.Abs(absPath)
	if err != nil {
		return err
	}

	cwd, _ := os.Getwd()
	cwdAbs, _ := filepath.Abs(cwd)
	insideWorktree := isInsideDir(cwdAbs, absPath)

	if insideWorktree {
		fmt.Println()
		fmt.Println(style.Warnf("You're inside the worktree being removed."))
		fmt.Println(style.Dimf("  After removal, this directory will no longer exist."))
		fmt.Println(style.Dimf("  Your terminal will need: cd %s", mainRepo))
		fmt.Println(style.Dimf("  If in an IDE, close this window or switch workspaces."))
		fmt.Println()
		if !force && !confirm.Prompt("Continue with removal?", false, nil) {
			return fmt.Errorf("worktree removal declined")
		}
	}

	if err := worktree.Remove(absPath, force); err != nil {
		return fmt.Errorf("failed to remove worktree: %w", err)
	}
	fmt.Printf("  Removed worktree %s\n", filepath.Base(absPath))

	if insideWorktree {
		fmt.Println()
		fmt.Printf("  Run: cd %s\n", mainRepo)
	}
	return nil
}
