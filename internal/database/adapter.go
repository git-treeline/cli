// Package database provides adapters for database template cloning.
// Supported adapters: PostgreSQL (server-side createdb --template)
// and SQLite (file copy). The adapter interface abstracts clone, drop,
// and existence checks across database types.
package database

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

// Adapter defines the interface for database template cloning and cleanup.
// Implementations handle database-specific operations:
//   - Clone creates a new database from a template
//   - Create creates an empty database with no template
//   - Drop removes a database
//   - Exists checks if a database already exists
//   - Rename renames an existing database in place
//   - Restore loads a dump file into a database
type Adapter interface {
	Clone(template, target string) error
	Create(name string) error
	Drop(target string) error
	Exists(name string) (bool, error)
	Rename(oldName, newName string) error
	Restore(target, dumpFile string) error
}

// ForAdapter returns the adapter for the given name.
// Defaults to PostgreSQL for empty string (backward compatibility).
// connArgs are connection flags (e.g. ["-h", "localhost"]) prepended to every
// pg tool invocation; pass nil when no explicit connection is needed.
func ForAdapter(name string, connArgs []string) (Adapter, error) {
	switch name {
	case "postgresql", "":
		return &PostgreSQL{ConnArgs: connArgs}, nil
	case "sqlite":
		return &SQLite{}, nil
	default:
		return nil, fmt.Errorf("unsupported database adapter: %q", name)
	}
}

// Checked cleanup refusals. Their text is fixed and never carries a host, user
// or environment value.
var (
	ErrCleanupUnbound = errors.New("database connection is not explicitly bound")
	ErrCleanupAmbient = errors.New("PG environment variables could redirect the database connection")
)

// ForCheckedCleanup accepts only explicit connection coordinates. Ambient libpq
// routing is refused before even a listing; credentials stay in the captured
// process environment and never enter the persisted release receipt.
func ForCheckedCleanup(name string, connArgs []string) (Adapter, error) {
	return checkedCleanupAdapter(name, connArgs, os.Environ())
}

// ForCheckedRelease is ForCheckedCleanup for a release drop. When the project
// config leaves database.host, database.port or database.user unset, the unset
// ones are bound to the values the creation path resolved to (see
// creationDefaults) instead of being refused, so the drop reaches the server
// the database was created on. Ambient PG* routing still refuses.
func ForCheckedRelease(name string, connArgs []string) (Adapter, error) {
	return checkedReleaseAdapter(name, connArgs, os.Environ(), productionCreationDefaults)
}

func checkedReleaseAdapter(name string, connArgs, env []string, defaults func() (map[string]string, bool)) (Adapter, error) {
	if name == "sqlite" || name != "postgresql" && name != "" || len(connArgs) == 6 {
		return checkedCleanupAdapter(name, connArgs, env)
	}
	if ambientPGEnvironment(env) {
		return nil, ErrCleanupAmbient
	}
	set := map[string]string{}
	for i := 0; i+1 < len(connArgs); i += 2 {
		if key := connArgs[i]; key != "-h" && key != "-p" && key != "-U" {
			return nil, ErrCleanupUnbound
		}
		set[connArgs[i]] = connArgs[i+1]
	}
	if len(connArgs)%2 != 0 || len(set) != len(connArgs)/2 {
		return nil, ErrCleanupUnbound
	}
	fallback, ok := defaults()
	if !ok {
		return nil, ErrCleanupUnbound
	}
	var bound []string
	for _, key := range []string{"-h", "-p", "-U"} {
		value, ok := set[key]
		if !ok {
			value = fallback[key]
		}
		bound = append(bound, key, value)
	}
	return checkedCleanupAdapter(name, bound, env)
}

func checkedCleanupAdapter(name string, connArgs, env []string) (Adapter, error) {
	if name == "sqlite" {
		return &SQLite{}, nil
	}
	refuse := func() (Adapter, error) { return nil, ErrCleanupUnbound }
	if name != "postgresql" && name != "" || len(connArgs) != 6 {
		return refuse()
	}
	values := map[string]string{}
	for i := 0; i < len(connArgs); i += 2 {
		key, value := connArgs[i], connArgs[i+1]
		if (key != "-h" && key != "-p" && key != "-U") || values[key] != "" || value == "" || strings.ContainsAny(value, "\x00\r\n") {
			return refuse()
		}
		values[key] = value
	}
	port, err := strconv.Atoi(values["-p"])
	if err != nil || port < 1 || port > 65535 || strconv.Itoa(port) != values["-p"] || strings.Contains(values["-h"], ",") || strings.Contains(values["-U"], "=") {
		return refuse()
	}
	if ambientPGEnvironment(env) {
		return nil, ErrCleanupAmbient
	}
	return &PostgreSQL{ConnArgs: append([]string(nil), connArgs...), checkedEnv: append([]string{}, env...)}, nil
}

// ambientPGEnvironment reports any PG* variable other than the two credential
// sources. libpq reads PGHOST, PGHOSTADDR, PGPORT, PGUSER, PGSERVICE,
// PGSERVICEFILE, PGSYSCONFDIR, PGOPTIONS, PGTARGETSESSIONATTRS and more; any of
// them, or one a future libpq adds, can change which server or role a command
// reaches, so the whole prefix is refused rather than a list that can go stale.
func ambientPGEnvironment(env []string) bool {
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "PG") && key != "PGPASSWORD" && key != "PGPASSFILE" {
			return true
		}
	}
	return false
}

// The default socket directory, port and user that creation resolves to.
//
// Setup creates worktree databases through ForAdapter with only the configured
// flags (internal/setup/setup.go cloneDatabase), so an unset coordinate falls to
// libpq: PGHOST/PGPORT/PGUSER when set, otherwise the compiled-in
// DEFAULT_PGSOCKET_DIR, DEF_PGPORT and the name of the effective user
// (pg_fe_getauthname: getpwuid(geteuid())). With no PG* routing variable in the
// environment, which checkedReleaseAdapter requires, only the compiled values
// and the effective user remain. The compiled values belong to the client
// binary, so they are stated only for builds known to keep PostgreSQL's
// upstream defaults, /tmp and 5432: on macOS, Postgres.app, Homebrew (both
// prefixes, including keg-only libpq) and the EDB installer. Linux
// distributions and Nix move the socket directory (/var/run/postgresql,
// /run/postgresql), and Debian's pg_wrapper picks a cluster port, so anything
// else stays refused until the project names its coordinates.
var macOSDefaultSocketBuilds = []string{
	"/Applications/Postgres.app/",
	"/opt/homebrew/",
	"/usr/local/",
	"/Library/PostgreSQL/",
}

func productionCreationDefaults() (map[string]string, bool) {
	var tools []string
	for _, name := range []string{"psql", "dropdb"} {
		path, err := filepath.EvalSymlinks(pgTool(name))
		if err != nil {
			return nil, false
		}
		tools = append(tools, path)
	}
	account, err := user.LookupId(strconv.Itoa(os.Geteuid()))
	if err != nil {
		return nil, false
	}
	return creationDefaults(runtime.GOOS, tools, account.Username)
}

func creationDefaults(goos string, tools []string, username string) (map[string]string, bool) {
	if goos != "darwin" || len(tools) == 0 || username == "" {
		return nil, false
	}
	for _, tool := range tools {
		if !filepath.IsAbs(tool) || filepath.Clean(tool) != tool || !slices.ContainsFunc(macOSDefaultSocketBuilds, func(prefix string) bool { return strings.HasPrefix(tool, prefix) }) {
			return nil, false
		}
	}
	return map[string]string{"-h": "/tmp", "-p": "5432", "-U": username}, true
}
