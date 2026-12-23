package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/git-treeline/cli/internal/allocator"
	"github.com/git-treeline/cli/internal/config"
	"github.com/git-treeline/cli/internal/confirm"
	"github.com/git-treeline/cli/internal/database"
	"github.com/git-treeline/cli/internal/format"
	"github.com/git-treeline/cli/internal/registry"
	"github.com/git-treeline/cli/internal/style"
	"github.com/git-treeline/cli/internal/worktree"
	"github.com/spf13/cobra"
)

var (
	dbPruneApply     bool
	dbPruneYes       bool
	dbPruneAmbiguous bool
	dbPruneProject   string
)

func init() {
	dbPruneCmd.Flags().BoolVar(&dbPruneApply, "apply", false, "Drop the listed databases (after confirmation)")
	dbPruneCmd.Flags().BoolVar(&dbPruneYes, "yes", false, "With --apply: confirm without a prompt (required without a terminal)")
	dbPruneCmd.Flags().BoolVar(&dbPruneAmbiguous, "include-ambiguous", false, "With --apply: also drop names that could be a gone worktree's development database")
	dbPruneCmd.Flags().StringVar(&dbPruneProject, "project", "", "Only check this project")
	dbCmd.AddCommand(dbPruneCmd)
}

var dbPruneCmd = &cobra.Command{
	Use:   "prune",
	Short: "List (and with --apply, drop) test databases left behind by worktrees that are gone",
	Long: `List the test databases on each registered project's server that belong to
no current worktree. A database is listed only if its name follows the
project's gtl naming scheme for a worktree's test database (database.name and
database.extra.test), or is a worker copy of one (name_N, name-N, or the
parallel_tests gem's nameN), and no reading of it belongs to a current
worktree or allocation. The main checkout's databases and the
template are never listed. A name that could also be the development
database of a worktree that is gone is listed apart as ambiguous and dropped
only with --include-ambiguous.

Nothing is dropped without --apply, which asks for confirmation (--yes when
there is no terminal). A database with open connections is skipped, never
forced.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		scan, err := scanOrphanTestDatabases(defaultOrphanDeps(), registry.New("").Allocations(), dbPruneProject)
		if err != nil {
			return cliErr(cmd, err)
		}
		return cliErr(cmd, runDBPrune(cmd.OutOrStdout(), cmd.ErrOrStderr(), scan, dbPruneOptions{apply: dbPruneApply, yes: dbPruneYes, ambiguous: dbPruneAmbiguous, tty: stdinIsTTY()}))
	},
}

// orphanServer is what finding and dropping orphans needs from a server.
type orphanServer interface {
	ListDatabases() ([]string, error)
	DatabaseSizes() (map[string]int64, error)
	DropIdle(name string) error
}

type orphanDeps struct {
	detectMainRepo func(string) string
	listWorktrees  func(string) ([]worktree.Registered, error)
	openServer     func(connArgs []string) (orphanServer, error)
}

func defaultOrphanDeps() orphanDeps { return boundedOrphanDeps(10, 30*time.Second) }

// boundedOrphanDeps never prompts for a password and gives up on a server
// that does not answer within connectSeconds (each command within timeout).
func boundedOrphanDeps(connectSeconds int, timeout time.Duration) orphanDeps {
	return orphanDeps{
		detectMainRepo: worktree.DetectMainRepo,
		listWorktrees: func(dir string) ([]worktree.Registered, error) {
			return worktree.RegisteredWorktrees(context.Background(), dir)
		},
		openServer: func(connArgs []string) (orphanServer, error) {
			return (&database.PostgreSQL{ConnArgs: connArgs}).Unattended(context.Background(), connectSeconds, timeout), nil
		},
	}
}

type orphanDatabase struct {
	Name, Project string
	Size          int64
	server        orphanServer
}

type orphanScan struct {
	Orphans []orphanDatabase
	// Ambiguous also read as the development database of a worktree that
	// no longer exists. They are listed apart and dropped only with
	// --include-ambiguous.
	Ambiguous []orphanDatabase
	// Unchecked names each project that was not checked, and why. Its
	// databases are not listed: gtl fails safe when it cannot tell which
	// worktrees a project has.
	Unchecked []string
	// Checked counts the projects whose server was listed.
	Checked int
}

func totalSize(dbs []orphanDatabase) int64 {
	var total int64
	for _, o := range dbs {
		total += o.Size
	}
	return total
}

type orphanProject struct {
	name   string
	scheme *allocator.TestDatabaseScheme
	owned  map[string]bool
	server string
}

// orphanVeto keeps every database whose name starts with prefix off the
// list, on one server (or on all when server is "*"): the databases of a
// project that could not be checked, and their worker copies.
type orphanVeto struct{ server, prefix string }

func (v orphanVeto) covers(server, db string) bool {
	return (v.server == "*" || v.server == server) && v.prefix != "" && (format.IsWorkerCopyOf(db, v.prefix) || strings.HasPrefix(db, v.prefix+"_") || strings.HasPrefix(db, v.prefix+"-"))
}

var errUnknownProject = errors.New("unknown project")

// scanOrphanTestDatabases finds leftover test databases by positive
// identification only: see allocator.TestDatabaseScheme.Classify. A
// database another project on the same server claims, or one that falls
// under a project that could not be checked, is never listed.
func scanOrphanTestDatabases(deps orphanDeps, allocs []registry.Allocation, only string) (orphanScan, error) {
	var scan orphanScan
	keep := keptDatabaseNames(allocs, nil)
	byProject := map[string][]registry.Allocation{}
	for _, a := range allocs {
		if p := registry.GetString(a, "project"); p != "" {
			byProject[p] = append(byProject[p], a)
		}
	}
	if only != "" && byProject[only] == nil {
		return scan, fmt.Errorf("%w %q: no worktree of it is registered (see gtl status)", errUnknownProject, only)
	}
	names := make([]string, 0, len(byProject))
	for p := range byProject {
		names = append(names, p)
	}
	sort.Strings(names)

	var projects []orphanProject
	var vetoes []orphanVeto
	servers := map[string]orphanServer{}
	for _, name := range names {
		project, reason, veto := inspectOrphanProject(deps, name, byProject[name], servers)
		if veto != nil {
			vetoes = append(vetoes, *veto)
		}
		if reason != "" {
			if only == "" || only == name {
				scan.Unchecked = append(scan.Unchecked, name+": "+reason)
			}
			continue
		}
		if project != nil {
			projects = append(projects, *project)
		}
	}

	keys := make([]string, 0, len(servers))
	for key := range servers {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		on := projectsOn(projects, key)
		if len(on) == 0 {
			continue
		}
		server := servers[key]
		listed, err := server.ListDatabases()
		if err != nil {
			scan.Unchecked = append(scan.Unchecked, fmt.Sprintf("%s: the database server could not be listed: %s", strings.Join(on, ", "), err))
			continue
		}
		scan.Checked += len(on)
		sizes, _ := server.DatabaseSizes()
	databases:
		for _, db := range listed {
			for _, v := range vetoes {
				if v.covers(key, db) {
					continue databases
				}
			}
			owner, verdict := "", allocator.NotCandidate
			for _, p := range projects {
				if p.server != key {
					continue
				}
				if len(p.scheme.Slugs(db)) == 0 {
					if p.scheme.Claims(db, p.owned, keep) {
						continue databases
					}
					continue
				}
				v := p.scheme.Classify(db, p.owned, keep)
				if v == allocator.NotCandidate {
					continue databases
				}
				if owner == "" {
					owner = p.name
				}
				if v > verdict {
					verdict = v
				}
			}
			if owner == "" || (only != "" && only != owner) {
				continue
			}
			found := orphanDatabase{Name: db, Project: owner, Size: sizes[db], server: server}
			if verdict == allocator.Ambiguous {
				scan.Ambiguous = append(scan.Ambiguous, found)
			} else {
				scan.Orphans = append(scan.Orphans, found)
			}
		}
	}
	for _, list := range [][]orphanDatabase{scan.Orphans, scan.Ambiguous} {
		sort.Slice(list, func(i, j int) bool {
			if list[i].Project != list[j].Project {
				return list[i].Project < list[j].Project
			}
			return list[i].Name < list[j].Name
		})
	}
	return scan, nil
}

func projectsOn(projects []orphanProject, key string) []string {
	var out []string
	for _, p := range projects {
		if p.server == key {
			out = append(out, p.name)
		}
	}
	return out
}

// projectMainRepo finds a project's main checkout from its allocations: the
// main entry's folder, else the main repository of any worktree on disk.
func projectMainRepo(detect func(string) string, allocs []registry.Allocation) string {
	for _, a := range allocs {
		if dir := registry.GetString(a, "worktree"); a["main_worktree"] == true && folderExists(dir) {
			return dir
		}
	}
	for _, a := range allocs {
		if dir := registry.GetString(a, "worktree"); dir != "" && folderExists(dir) {
			return detect(dir)
		}
	}
	return ""
}

// projectWorktreeSlugs is every worktree slug a project currently has: its
// git worktrees (record name and folder) and its registered allocations.
func projectWorktreeSlugs(list func(string) ([]worktree.Registered, error), mainRepo string, allocs []registry.Allocation) (map[string]bool, error) {
	registered, err := list(mainRepo)
	if err != nil {
		return nil, err
	}
	owned := map[string]bool{}
	own := func(s string) {
		if slug := allocator.WorktreeSlug(s); slug != "" {
			owned[slug] = true
		}
	}
	own(filepath.Base(mainRepo))
	for _, r := range registered {
		own(r.ID)
		own(filepath.Base(r.Path))
	}
	for _, a := range allocs {
		own(registry.GetString(a, "worktree_name"))
		own(filepath.Base(registry.GetString(a, "worktree")))
	}
	return owned, nil
}

// inspectOrphanProject gathers what identifying a project's orphans needs.
// A non-empty reason means the project cannot be checked safely; a nil
// project with no reason means it has nothing to check (SQLite). A veto
// keeps the databases of a project that is not checked off every list.
func inspectOrphanProject(deps orphanDeps, name string, allocs []registry.Allocation, servers map[string]orphanServer) (*orphanProject, string, *orphanVeto) {
	// Until the config says otherwise the project's server and template are
	// unknown: keep anything named for the project, on every server.
	veto := &orphanVeto{server: "*", prefix: allocator.WorktreeSlug(name)}
	mainRepo := projectMainRepo(deps.detectMainRepo, allocs)
	if mainRepo == "" {
		return nil, "none of its worktrees is on disk, so its current worktrees cannot be determined", veto
	}
	pc := config.LoadProjectConfigReadOnlyQuiet(mainRepo)
	if err := pc.LoadError(); err != nil {
		return nil, "its .treeline.yml cannot be read", veto
	}
	if pc.DatabaseAdapter() != "postgresql" || pc.DatabaseTemplate() == "" {
		return nil, "", nil
	}
	key := strings.Join(pc.DatabaseConnArgs(), "\x00")
	veto = &orphanVeto{server: key, prefix: pc.DatabaseTemplate()}
	scheme, err := allocator.NewTestDatabaseScheme(pc, filepath.Base(mainRepo))
	if errors.Is(err, allocator.ErrNoTestScheme) {
		// Nothing of its own to list, but its databases share the server.
		return nil, "", veto
	}
	if err != nil {
		return nil, err.Error(), veto
	}
	owned, err := projectWorktreeSlugs(deps.listWorktrees, mainRepo, allocs)
	if err != nil {
		return nil, "its git worktrees could not be listed: " + err.Error(), veto
	}
	if _, ok := servers[key]; !ok {
		server, err := deps.openServer(pc.DatabaseConnArgs())
		if err != nil {
			return nil, "its database server could not be opened: " + err.Error(), veto
		}
		servers[key] = server
	}
	return &orphanProject{name: name, scheme: scheme, owned: owned, server: key}, "", nil
}

type dbPruneOptions struct {
	apply, yes, ambiguous, tty bool
	answer                     io.Reader
}

func printOrphans(out io.Writer, dbs []orphanDatabase) {
	for _, o := range dbs {
		_, _ = fmt.Fprintf(out, "  %-60s %-20s %s\n", o.Name, o.Project, humanBytes(o.Size))
	}
}

// runDBPrune prints the scan and, with apply and a confirmation, drops it.
// Ambiguous names are dropped only when asked for explicitly.
func runDBPrune(out, errOut io.Writer, scan orphanScan, opts dbPruneOptions) error {
	for _, reason := range scan.Unchecked {
		_, _ = fmt.Fprintln(errOut, style.Warnf("not checked: %s", reason))
	}
	if len(scan.Orphans) == 0 && len(scan.Ambiguous) == 0 {
		_, _ = fmt.Fprintln(out, "No orphaned test databases.")
		return nil
	}
	if len(scan.Orphans) > 0 {
		_, _ = fmt.Fprintln(out, "Orphaned test databases (no current worktree owns them):")
		printOrphans(out, scan.Orphans)
	}
	if len(scan.Ambiguous) > 0 {
		_, _ = fmt.Fprintln(out, "Ambiguous (also reads as a development database of a worktree that is gone; dropped only with --include-ambiguous):")
		printOrphans(out, scan.Ambiguous)
	}
	targets := scan.Orphans
	if opts.ambiguous {
		targets = append(append([]orphanDatabase{}, scan.Orphans...), scan.Ambiguous...)
	}
	total := fmt.Sprintf("%d database(s) (%s)", len(targets), humanBytes(totalSize(targets)))
	_, _ = fmt.Fprintf(out, "To drop: %s\n", total)
	if !opts.apply {
		_, _ = fmt.Fprintln(out, "Dry run: nothing was dropped. Review the list, then run: gtl db prune --apply")
		return nil
	}
	if len(targets) == 0 {
		_, _ = fmt.Fprintln(out, "Nothing to drop without --include-ambiguous.")
		return nil
	}
	if !opts.tty && !opts.yes {
		return &CliError{Message: "Refusing to drop databases without a terminal to confirm.", Hint: "Review `gtl db prune`, then run `gtl db prune --apply --yes`."}
	}
	if !opts.yes && !confirm.Prompt("Drop "+total+"?", false, opts.answer) {
		_, _ = fmt.Fprintln(out, "Aborted.")
		return nil
	}
	var failed []string
	dropped := 0
	for _, o := range targets {
		err := o.server.DropIdle(o.Name)
		switch {
		case errors.Is(err, database.ErrDatabaseInUse):
			_, _ = fmt.Fprintf(errOut, "Skipped %s: it has open connections\n", o.Name)
			failed = append(failed, o.Name)
		case err != nil:
			_, _ = fmt.Fprintf(errOut, "Failed to drop %s: %s\n", o.Name, err)
			failed = append(failed, o.Name)
		default:
			dropped++
			_, _ = fmt.Fprintf(out, "==> Dropped %s\n", o.Name)
		}
	}
	_, _ = fmt.Fprintf(out, "Dropped %d of %d database(s).\n", dropped, len(targets))
	if len(failed) > 0 {
		return fmt.Errorf("%d database(s) not dropped: %s", len(failed), strings.Join(failed, ", "))
	}
	return nil
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}
