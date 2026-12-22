package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/git-treeline/cli/internal/allocator"
	"github.com/git-treeline/cli/internal/config"
	"github.com/git-treeline/cli/internal/format"
	"github.com/git-treeline/cli/internal/registry"
	"github.com/git-treeline/cli/internal/worktree"
)

// openTestDatabaseServer is format.OpenTestDatabaseServer, injectable so
// tests never reach a real server.
var openTestDatabaseServer = format.OpenTestDatabaseServer

// noteTestDatabases is the release note a checked release prints when some
// of the retired allocation's test databases were left behind.
const noteTestDatabases = "test_databases"

// releaseConfigFor returns the config an allocation's databases were made
// under: its own worktree's, else (the folder is gone) one from another
// worktree of the same project. nil when neither is readable, which leaves
// the server unknown and the test databases for `gtl db prune`.
func releaseConfigFor(a registry.Allocation, others []registry.Allocation) *config.ProjectConfig {
	readable := func(dir string) *config.ProjectConfig {
		if dir == "" {
			return nil
		}
		if _, err := os.Stat(filepath.Join(dir, config.ProjectConfigFile)); err != nil {
			return nil
		}
		return config.LoadProjectConfigReadOnlyQuiet(dir)
	}
	if pc := readable(registry.GetString(a, "worktree")); pc != nil {
		return pc
	}
	project := registry.GetString(a, "project")
	for _, other := range others {
		if project != "" && registry.GetString(other, "project") == project {
			if pc := readable(registry.GetString(other, "worktree")); pc != nil {
				return pc
			}
		}
	}
	return nil
}

// releaseListWorktrees and releaseDetectMainRepo are the git lookups the
// release guard makes, injectable for tests.
var (
	releaseListWorktrees = func(dir string) ([]worktree.Registered, error) {
		return worktree.RegisteredWorktrees(context.Background(), dir)
	}
	releaseDetectMainRepo = worktree.DetectMainRepo
)

// releaseTestGuard builds what a release of a may drop: only names the
// project's scheme gives this worktree alone (the same scheme gtl db prune
// uses), and no target that may be a living worktree's development
// database. Anything it cannot establish refuses every drop.
func releaseTestGuard(a registry.Allocation, pc *config.ProjectConfig, live []registry.Allocation, mainHint string) (format.TestDropGuard, error) {
	if pc == nil || pc.LoadError() != nil {
		return nil, errors.New("the worktree's settings are not readable")
	}
	project := registry.GetString(a, "project")
	family := []registry.Allocation{a}
	for _, other := range live {
		if registry.GetString(other, "project") == project && registry.GetString(other, "worktree") != registry.GetString(a, "worktree") {
			family = append(family, other)
		}
	}
	mainRepo := projectMainRepo(releaseDetectMainRepo, family)
	if mainRepo == "" {
		mainRepo = mainHint
	}
	if mainRepo == "" {
		return nil, errors.New("the project's main checkout cannot be found")
	}
	scheme, err := allocator.NewTestDatabaseScheme(pc, filepath.Base(mainRepo))
	if err != nil {
		return nil, err
	}
	owned, err := projectWorktreeSlugs(releaseListWorktrees, mainRepo, family)
	if err != nil {
		return nil, fmt.Errorf("the project's git worktrees could not be listed: %w", err)
	}
	name := registry.GetString(a, "worktree_name")
	if name == "" {
		name = filepath.Base(registry.GetString(a, "worktree"))
	}
	primary := ""
	if dbs := registry.ExtractDatabases(a); len(dbs) > 0 {
		primary = dbs[0]
	}
	return scheme.ReleaseGuard(allocator.WorktreeSlug(name), primary, owned), nil
}

// failAll reports every recorded test database of a as not dropped.
func failAll(a registry.Allocation, reason string) format.TestDatabaseDrop {
	var result format.TestDatabaseDrop
	for _, name := range format.TestDatabaseNames(format.Allocation(a)) {
		result.Failed = append(result.Failed, format.DropFailure{Database: name, Reason: reason})
	}
	return result
}

// dropReleasedTestDatabases drops the test databases of an allocation that
// has just been retired. live are the allocations that remain; mainHint is
// the main checkout when the caller knows it. It never fails the release:
// what it could not do is returned for reporting.
func dropReleasedTestDatabases(a registry.Allocation, pc *config.ProjectConfig, live []registry.Allocation, mainHint string, checked bool) format.TestDatabaseDrop {
	fa := format.Allocation(a)
	if len(format.TestDatabaseNames(fa)) == 0 {
		return format.TestDatabaseDrop{}
	}
	guard, err := releaseTestGuard(a, pc, live, mainHint)
	if err != nil {
		return failAll(a, err.Error())
	}
	server, err := openTestDatabaseServer(fa, pc, checked)
	if err != nil {
		return failAll(a, err.Error())
	}
	keep := keptDatabaseNames(live, releasingPaths([]registry.Allocation{a}))
	return format.DropTestDatabases(fa, pc, keep, server, guard)
}

// planReleasedTestDatabases is the read-only preview of
// dropReleasedTestDatabases for --dry-run and the confirmation prompt.
func planReleasedTestDatabases(a registry.Allocation, pc *config.ProjectConfig, live []registry.Allocation) []string {
	fa := format.Allocation(a)
	if len(format.TestDatabaseNames(fa)) == 0 {
		return nil
	}
	guard, err := releaseTestGuard(a, pc, live, "")
	if err != nil {
		return nil
	}
	server, err := openTestDatabaseServer(fa, pc, false)
	if err != nil {
		return nil
	}
	targets, _, _ := format.PlanTestDatabaseDrop(fa, pc, keptDatabaseNames(live, releasingPaths([]registry.Allocation{a})), server, guard)
	return targets
}

// printTestDatabasePlan names what a release will drop without --drop-db.
func printTestDatabasePlan(w io.Writer, targets []string) {
	if len(targets) > 0 {
		_, _ = fmt.Fprintf(w, "  Test databases to drop: %s\n", strings.Join(targets, ", "))
	}
}

// reportTestDatabaseDrop prints a CLI release's test-database outcome:
// drops on out, leftovers as warnings on errOut.
func reportTestDatabaseDrop(out, errOut io.Writer, d format.TestDatabaseDrop) {
	for _, name := range d.Dropped {
		_, _ = fmt.Fprintf(out, "==> Dropped test database %s\n", name)
	}
	if d.ListErr != nil {
		_, _ = fmt.Fprintf(errOut, "Warning: could not list databases to find test worker copies (%s); dropped exact names only — see gtl db prune\n", d.ListErr)
	}
	for _, f := range d.Failed {
		_, _ = fmt.Fprintf(errOut, "Warning: test database %s was not dropped: %s — see gtl db prune\n", f.Database, f.Reason)
	}
}

// writeTestDatabaseNote is the checked release's report of test databases it
// left behind, in the release note convention. It carries a count, never a
// name, host or other value.
func writeTestDatabaseNote(w io.Writer, d format.TestDatabaseDrop) {
	if len(d.Failed) > 0 {
		_, _ = fmt.Fprintf(w, "gtl: release note: %s: %d not dropped\n", noteTestDatabases, len(d.Failed))
	}
	if d.ListErr != nil {
		_, _ = fmt.Fprintf(w, "gtl: release note: %s: the server could not be listed, so worker copies were not dropped\n", noteTestDatabases)
	}
}

// withoutAllocations is all minus the allocations being released together,
// matched by stored worktree path.
func withoutAllocations(all, releasing []registry.Allocation) []registry.Allocation {
	gone := releasingPaths(releasing)
	var out []registry.Allocation
	for _, a := range all {
		if !gone[registry.GetString(a, "worktree")] {
			out = append(out, a)
		}
	}
	return out
}
