package format

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/git-treeline/cli/internal/config"
	"github.com/git-treeline/cli/internal/database"
	"github.com/git-treeline/cli/internal/registry"
)

// A test database never holds anything worth keeping, so retiring an
// allocation always drops its declared test databases and their framework
// worker copies, whatever --drop-db says (that flag keeps governing the
// development database and the other extras).

// IsTestExtraKey reports whether a database.extra key declares a test
// database: `test` itself or any key ending in `_test`.
func IsTestExtraKey(key string) bool {
	return key == "test" || strings.HasSuffix(key, "_test")
}

// IsWorkerCopyOf reports whether db is name itself or one of its parallel
// test worker copies: name_<n> (Rails 8.1), name-<n> (Rails 7.2, 8.0), or
// name<n> with n from 2 up (the parallel_tests gem appends TEST_ENV_NUMBER,
// which is empty for the first worker). It is the exact pattern
// ^name([_-]\d+|[1-9]\d*)?$ minus name1, never a prefix match.
func IsWorkerCopyOf(db, name string) bool {
	if name == "" {
		return false
	}
	if db == name {
		return true
	}
	rest, ok := strings.CutPrefix(db, name)
	if !ok {
		return false
	}
	if IsParallelTestsSuffix(rest) {
		return true
	}
	if len(rest) < 2 || (rest[0] != '_' && rest[0] != '-') {
		return false
	}
	return allDigits(rest[1:])
}

// IsParallelTestsSuffix reports whether suffix is a TEST_ENV_NUMBER the
// parallel_tests gem appends to a database name with no separator: 2, 3, …
func IsParallelTestsSuffix(suffix string) bool {
	return suffix != "" && suffix[0] != '0' && suffix != "1" && allDigits(suffix)
}

func allDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}

// TestDatabaseNames returns the test databases recorded for an allocation
// when it was allocated, sorted. The main checkout's allocation has none
// under this rule: its test databases belong to the main checkout, which a
// release never retires them from. An entry made before its project declared
// a test database has none either; it is never guessed from today's config.
func TestDatabaseNames(a Allocation) []string {
	if a["main_worktree"] == true {
		return nil
	}
	var names []string
	for key, name := range registry.ExtractExtraDatabases(registry.Allocation(a)) {
		if IsTestExtraKey(key) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// TestDatabaseServer is what the release drop needs from a database server.
type TestDatabaseServer interface {
	ListDatabases() ([]string, error)
	// DropIdle drops a database only when nothing is connected to it.
	DropIdle(name string) error
}

// TestDatabaseDrop is the outcome of dropping one allocation's test databases.
type TestDatabaseDrop struct {
	Dropped []string
	Failed  []DropFailure
	// ListErr is set when the server could not be listed; only the exact
	// names were then tried, so worker copies may remain.
	ListErr error
}

// Reported reports whether anything needs saying to the user.
func (d TestDatabaseDrop) Reported() bool { return len(d.Failed) > 0 || d.ListErr != nil }

// TestDropGuard is the project-aware check every release drop passes. It
// lives with the naming scheme (allocator), which this package cannot see.
type TestDropGuard interface {
	// RefuseName says why a recorded test database name is not this
	// worktree's alone (shared, the primary, a main-checkout name), or "".
	RefuseName(name string) string
	// RefuseTarget says why a listed target may belong to another living
	// worktree (for example as its development database), or "".
	RefuseTarget(db string) string
}

// testDropTargets returns the databases to drop for the given test database
// names: each name, plus its worker copies found in the listing. A database
// of a live allocation (keep), a worker copy of one, and the template are
// never targets.
func testDropTargets(names, listed []string, haveList bool, keep map[string]bool, template string) []string {
	protected := func(db string) bool {
		if template != "" && IsWorkerCopyOf(db, template) {
			return true
		}
		if keep[db] {
			return true
		}
		for kept := range keep {
			if IsWorkerCopyOf(db, kept) {
				return true
			}
		}
		return false
	}
	seen := map[string]bool{}
	var out []string
	add := func(db string) {
		if !seen[db] && !protected(db) {
			seen[db] = true
			out = append(out, db)
		}
	}
	for _, name := range names {
		if !haveList {
			add(name)
			continue
		}
		for _, db := range listed {
			if IsWorkerCopyOf(db, name) {
				add(db)
			}
		}
	}
	sort.Strings(out)
	return out
}

// PlanTestDatabaseDrop lists the server once and returns what
// DropTestDatabases would drop, and what the guard refused. A failed listing
// falls back to the exact names and is returned alongside them. Without a
// guard nothing is dropped.
func PlanTestDatabaseDrop(a Allocation, pc *config.ProjectConfig, keep map[string]bool, server TestDatabaseServer, guard TestDropGuard) ([]string, []DropFailure, error) {
	recorded := TestDatabaseNames(a)
	if len(recorded) == 0 {
		return nil, nil, nil
	}
	var refused []DropFailure
	var names []string
	for _, name := range recorded {
		reason := "the project's naming scheme could not be checked"
		if guard != nil {
			reason = guard.RefuseName(name)
		}
		if reason != "" {
			refused = append(refused, DropFailure{name, reason})
			continue
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return nil, refused, nil
	}
	template := ""
	if pc != nil {
		template = pc.DatabaseTemplate()
	}
	listed, err := server.ListDatabases()
	var targets []string
	for _, target := range testDropTargets(names, listed, err == nil, keep, template) {
		if reason := guard.RefuseTarget(target); reason != "" {
			refused = append(refused, DropFailure{target, reason})
			continue
		}
		targets = append(targets, target)
	}
	return targets, refused, err
}

// DropTestDatabases drops an allocation's test databases and their worker
// copies without forcing any of them. What the guard refuses is reported as
// not dropped. It prints nothing: callers report in their own channel
// (stdout, archive JSON, or a release note on stderr).
func DropTestDatabases(a Allocation, pc *config.ProjectConfig, keep map[string]bool, server TestDatabaseServer, guard TestDropGuard) TestDatabaseDrop {
	var result TestDatabaseDrop
	targets, refused, listErr := PlanTestDatabaseDrop(a, pc, keep, server, guard)
	result.Failed = refused
	if listErr != nil && !IsUnlistable(listErr) {
		result.ListErr = listErr
	}
	for _, target := range targets {
		if err := server.DropIdle(target); err != nil {
			reason := err.Error()
			if errors.Is(err, database.ErrDatabaseInUse) {
				reason = "it has open connections"
			}
			result.Failed = append(result.Failed, DropFailure{target, reason})
			continue
		}
		result.Dropped = append(result.Dropped, target)
	}
	return result
}

// OpenTestDatabaseServer returns the server an allocation's test databases
// live on. checked binds the connection the way a checked release does
// (explicit coordinates, ambient PG* refused); otherwise it uses the
// project's connection flags as every other CLI drop does. pc nil, or a
// config that does not parse, leaves the server unknown.
func OpenTestDatabaseServer(a Allocation, pc *config.ProjectConfig, checked bool) (TestDatabaseServer, error) {
	switch adapter := GetStr(a, "database_adapter"); adapter {
	case "sqlite":
		return sqliteTestServer{dir: GetStr(a, "worktree")}, nil
	case "", "postgresql":
	default:
		return nil, fmt.Errorf("unsupported database adapter %q", adapter)
	}
	if pc == nil || pc.LoadError() != nil {
		return nil, errors.New("the worktree's settings are not readable, so its database server is not known")
	}
	open := database.ForAdapter
	if checked {
		open = database.ForCheckedRelease
	}
	adapter, err := open("postgresql", pc.DatabaseConnArgs())
	if err != nil {
		return nil, err
	}
	pg, ok := adapter.(*database.PostgreSQL)
	if !ok {
		return nil, errors.New("database adapter cannot drop test databases")
	}
	// A release runs unattended as often as not (agents, the engine): never
	// prompt for a password, and give up on a server that does not answer.
	return pg.Unattended(context.Background(), 10, 30*time.Second), nil
}

// sqliteTestServer drops SQLite test databases by exact name inside the
// worktree; SQLite has no server to list.
type sqliteTestServer struct{ dir string }

var errSQLiteUnlisted = errors.New("SQLite databases cannot be listed")

func (s sqliteTestServer) ListDatabases() ([]string, error) { return nil, errSQLiteUnlisted }

func (s sqliteTestServer) DropIdle(name string) error {
	if s.dir == "" || !filepath.IsLocal(name) {
		return errors.New("it is outside the worktree")
	}
	return (&database.SQLite{}).Drop(filepath.Join(s.dir, name))
}

// IsUnlistable reports whether a listing failure is just SQLite's nature
// (nothing to report) rather than a server that could not be reached.
func IsUnlistable(err error) bool { return errors.Is(err, errSQLiteUnlisted) }
