package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strings"

	"github.com/git-treeline/cli/internal/allocator"
	"github.com/git-treeline/cli/internal/config"
	"github.com/git-treeline/cli/internal/confirm"
	"github.com/git-treeline/cli/internal/database"
	"github.com/git-treeline/cli/internal/registry"
	"github.com/git-treeline/cli/internal/style"
	"github.com/git-treeline/cli/internal/worktree"
	"github.com/spf13/cobra"
)

var (
	dbPruneApply   bool
	dbPruneYes     bool
	dbPruneProject string
)

func init() {
	dbPruneCmd.Flags().BoolVar(&dbPruneApply, "apply", false, "Drop the listed databases (after confirmation)")
	dbPruneCmd.Flags().BoolVar(&dbPruneYes, "yes", false, "With --apply: confirm without a prompt (required without a terminal)")
	dbPruneCmd.Flags().StringVar(&dbPruneProject, "project", "", "Only check this project")
	dbCmd.AddCommand(dbPruneCmd)
}

var dbPruneCmd = &cobra.Command{
	Use:   "prune",
	Short: "List (and with --apply, drop) test databases left behind by worktrees that are gone",
	Long: `List the test databases on each registered project's server that belong to
no current worktree. A database is listed only if its name follows the
project's gtl naming scheme for a worktree's test database (database.name and
database.extra.test), or is a worker copy of one, and no current worktree or
allocation owns that worktree name. The main checkout's databases and the
template are never listed.

Nothing is dropped without --apply, which asks for confirmation (--yes when
there is no terminal). A database with open connections is skipped, never
forced.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		scan := scanOrphanTestDatabases(defaultOrphanDeps(), registry.New("").Allocations(), dbPruneProject)
		return cliErr(cmd, runDBPrune(cmd.OutOrStdout(), cmd.ErrOrStderr(), scan, dbPruneApply, dbPruneYes, stdinIsTTY(), nil))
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

func defaultOrphanDeps() orphanDeps {
	return orphanDeps{
		detectMainRepo: worktree.DetectMainRepo,
		listWorktrees: func(dir string) ([]worktree.Registered, error) {
			return worktree.RegisteredWorktrees(context.Background(), dir)
		},
		openServer: func(connArgs []string) (orphanServer, error) {
			adapter, err := database.ForAdapter("postgresql", connArgs)
			if err != nil {
				return nil, err
			}
			server, ok := adapter.(orphanServer)
			if !ok {
				return nil, errors.New("the database adapter cannot list databases")
			}
			return server, nil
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
	// Unchecked names each project that was not checked, and why. Its
	// databases are not listed: gtl fails safe when it cannot tell which
	// worktrees a project has.
	Unchecked []string
}

func (s orphanScan) totalSize() int64 {
	var total int64
	for _, o := range s.Orphans {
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

// scanOrphanTestDatabases finds leftover test databases by positive
// identification only: see allocator.TestDatabaseScheme.Orphan. A database
// that more than one project's scheme can read is listed only when every one
// of them calls it an orphan.
func scanOrphanTestDatabases(deps orphanDeps, allocs []registry.Allocation, only string) orphanScan {
	var scan orphanScan
	keep := keptDatabaseNames(allocs, nil)
	byProject := map[string][]registry.Allocation{}
	for _, a := range allocs {
		if p := registry.GetString(a, "project"); p != "" {
			byProject[p] = append(byProject[p], a)
		}
	}
	names := make([]string, 0, len(byProject))
	for p := range byProject {
		names = append(names, p)
	}
	sort.Strings(names)

	var projects []orphanProject
	servers := map[string]orphanServer{}
	for _, name := range names {
		project, reason := inspectOrphanProject(deps, name, byProject[name], servers)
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
		server := servers[key]
		listed, err := server.ListDatabases()
		if err != nil {
			scan.Unchecked = append(scan.Unchecked, fmt.Sprintf("%s: the database server could not be listed: %s", strings.Join(projectsOn(projects, key), ", "), err))
			continue
		}
		sizes, _ := server.DatabaseSizes()
		for _, db := range listed {
			owner, orphan := "", false
			for _, p := range projects {
				if p.server != key || len(p.scheme.Slugs(db)) == 0 {
					continue
				}
				if !p.scheme.Orphan(db, p.owned, keep) {
					orphan = false
					break
				}
				if owner == "" {
					owner, orphan = p.name, true
				}
			}
			if orphan && (only == "" || only == owner) {
				scan.Orphans = append(scan.Orphans, orphanDatabase{Name: db, Project: owner, Size: sizes[db], server: server})
			}
		}
	}
	sort.Slice(scan.Orphans, func(i, j int) bool {
		if scan.Orphans[i].Project != scan.Orphans[j].Project {
			return scan.Orphans[i].Project < scan.Orphans[j].Project
		}
		return scan.Orphans[i].Name < scan.Orphans[j].Name
	})
	return scan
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

// inspectOrphanProject gathers what identifying a project's orphans needs.
// A non-empty reason means the project cannot be checked safely; a nil
// project with no reason means it has nothing to check (SQLite).
func inspectOrphanProject(deps orphanDeps, name string, allocs []registry.Allocation, servers map[string]orphanServer) (*orphanProject, string) {
	mainRepo := ""
	for _, a := range allocs {
		if dir := registry.GetString(a, "worktree"); a["main_worktree"] == true && folderExists(dir) {
			mainRepo = dir
		}
	}
	if mainRepo == "" {
		for _, a := range allocs {
			if dir := registry.GetString(a, "worktree"); dir != "" && folderExists(dir) {
				mainRepo = deps.detectMainRepo(dir)
				break
			}
		}
	}
	if mainRepo == "" {
		return nil, "none of its worktrees is on disk, so its current worktrees cannot be determined"
	}
	pc := config.LoadProjectConfigReadOnlyQuiet(mainRepo)
	if err := pc.LoadError(); err != nil {
		return nil, "its .treeline.yml cannot be read"
	}
	if pc.DatabaseAdapter() != "postgresql" {
		return nil, ""
	}
	scheme, err := allocator.NewTestDatabaseScheme(pc, filepath.Base(mainRepo))
	if errors.Is(err, allocator.ErrNoTestScheme) && pc.DatabaseTemplate() == "" {
		return nil, ""
	}
	if err != nil {
		return nil, err.Error()
	}
	registered, err := deps.listWorktrees(mainRepo)
	if err != nil {
		return nil, "its git worktrees could not be listed: " + err.Error()
	}
	owned := map[string]bool{}
	own := func(s string) {
		if slug := allocator.WorktreeSlug(s); slug != "" {
			owned[slug] = true
		}
	}
	for _, r := range registered {
		own(r.ID)
		own(filepath.Base(r.Path))
	}
	for _, a := range allocs {
		own(registry.GetString(a, "worktree_name"))
		own(filepath.Base(registry.GetString(a, "worktree")))
	}
	key := strings.Join(pc.DatabaseConnArgs(), "\x00")
	if _, ok := servers[key]; !ok {
		server, err := deps.openServer(pc.DatabaseConnArgs())
		if err != nil {
			return nil, "its database server could not be opened: " + err.Error()
		}
		servers[key] = server
	}
	return &orphanProject{name: name, scheme: scheme, owned: owned, server: key}, ""
}

// runDBPrune prints the scan and, with apply and a confirmation, drops it.
func runDBPrune(out, errOut io.Writer, scan orphanScan, apply, yes, tty bool, answer io.Reader) error {
	for _, reason := range scan.Unchecked {
		_, _ = fmt.Fprintln(errOut, style.Warnf("not checked: %s", reason))
	}
	if len(scan.Orphans) == 0 {
		_, _ = fmt.Fprintln(out, "No orphaned test databases.")
		return nil
	}
	_, _ = fmt.Fprintln(out, "Orphaned test databases (no current worktree owns them):")
	for _, o := range scan.Orphans {
		_, _ = fmt.Fprintf(out, "  %-60s %-20s %s\n", o.Name, o.Project, humanBytes(o.Size))
	}
	total := fmt.Sprintf("%d database(s) (%s)", len(scan.Orphans), humanBytes(scan.totalSize()))
	_, _ = fmt.Fprintf(out, "Total: %s\n", total)
	if !apply {
		_, _ = fmt.Fprintln(out, "Dry run: nothing was dropped. Review the list, then run: gtl db prune --apply")
		return nil
	}
	if !tty && !yes {
		return &CliError{Message: "Refusing to drop databases without a terminal to confirm.", Hint: "Review `gtl db prune`, then run `gtl db prune --apply --yes`."}
	}
	if !yes {
		if !confirm.Prompt("Drop "+total+"?", false, answer) {
			_, _ = fmt.Fprintln(out, "Aborted.")
			return nil
		}
	}
	var failed []string
	dropped := 0
	for _, o := range scan.Orphans {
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
	_, _ = fmt.Fprintf(out, "Dropped %d of %d database(s).\n", dropped, len(scan.Orphans))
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
