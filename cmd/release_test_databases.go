package cmd

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/git-treeline/cli/internal/config"
	"github.com/git-treeline/cli/internal/format"
	"github.com/git-treeline/cli/internal/registry"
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

// dropReleasedTestDatabases drops the test databases of an allocation that
// has just been retired. keep holds every live allocation's databases. It
// never fails the release: what it could not do is returned for reporting.
func dropReleasedTestDatabases(a registry.Allocation, pc *config.ProjectConfig, keep map[string]bool, checked bool) format.TestDatabaseDrop {
	fa := format.Allocation(a)
	names := format.TestDatabaseNames(fa)
	if len(names) == 0 {
		return format.TestDatabaseDrop{}
	}
	server, err := openTestDatabaseServer(fa, pc, checked)
	if err != nil {
		var result format.TestDatabaseDrop
		for _, name := range names {
			result.Failed = append(result.Failed, format.DropFailure{Database: name, Reason: err.Error()})
		}
		return result
	}
	return format.DropTestDatabases(fa, pc, keep, server)
}

// planReleasedTestDatabases is the read-only preview of
// dropReleasedTestDatabases for --dry-run and the confirmation prompt.
func planReleasedTestDatabases(a registry.Allocation, pc *config.ProjectConfig, keep map[string]bool) []string {
	fa := format.Allocation(a)
	names := format.TestDatabaseNames(fa)
	if len(names) == 0 {
		return nil
	}
	server, err := openTestDatabaseServer(fa, pc, false)
	if err != nil {
		return names
	}
	targets, _ := format.PlanTestDatabaseDrop(fa, pc, keep, server)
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

// liveDatabaseNames is every database a live allocation tracks.
func liveDatabaseNames(reg *registry.Registry) map[string]bool {
	return keptDatabaseNames(reg.Allocations(), nil)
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
