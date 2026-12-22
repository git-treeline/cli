package database

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/git-treeline/cli/internal/platform"
)

// dbIdentifierRe validates PostgreSQL identifiers to prevent SQL injection.
// Only alphanumeric characters and underscores are allowed, starting with
// a letter or underscore. This regex is checked before any identifier is
// used in SQL queries or shell commands.
var dbIdentifierRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// PostgreSQL implements the Adapter interface for PostgreSQL databases.
// Clone uses createdb --template, Drop uses dropdb --if-exists.
type PostgreSQL struct {
	// ConnArgs are prepended to every pg tool invocation (e.g. ["-h", "localhost", "-p", "5432"]).
	// Setting -h forces TCP instead of Unix socket, which avoids Postgres.app's
	// socket authorization dialog when gtl is invoked from a native macOS app.
	ConnArgs   []string
	checkedEnv []string
	execRun    func(name string, args ...string) error
	execOutput func(name string, args ...string) ([]byte, error)
}

func (pg *PostgreSQL) command(name string, args ...string) *exec.Cmd {
	cmd := exec.Command(pgTool(name), args...)
	if pg.checkedEnv != nil {
		cmd.Env = append([]string{}, pg.checkedEnv...)
	}
	return cmd
}

func (pg *PostgreSQL) run(name string, args ...string) error {
	all := append(pg.ConnArgs, args...)
	if pg.execRun != nil {
		return pg.execRun(name, all...)
	}
	cmd := pg.command(name, all...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func (pg *PostgreSQL) runSilent(name string, args ...string) error {
	all := append(pg.ConnArgs, args...)
	if pg.execRun != nil {
		return pg.execRun(name, all...)
	}
	return pg.command(name, all...).Run()
}

func (pg *PostgreSQL) output(name string, args ...string) ([]byte, error) {
	all := append(pg.ConnArgs, args...)
	if pg.execOutput != nil {
		return pg.execOutput(name, all...)
	}
	return pg.command(name, all...).Output()
}

func (pg *PostgreSQL) Exists(name string) (bool, error) {
	if !dbIdentifierRe.MatchString(name) {
		return false, fmt.Errorf("invalid database identifier: %q", name)
	}

	out, err := pg.output("psql", "-lqt")
	if err != nil {
		return false, fmt.Errorf("failed to list databases: %w", err)
	}
	return parsePsqlListContains(string(out), name), nil
}

// ParsePsqlListContains checks psql -lqt output for a database name.
// Exported for testing.
func parsePsqlListContains(output, name string) bool {
	if name == "" {
		return false
	}
	return slices.Contains(parsePsqlListNames(output), name)
}

// ListDatabases returns the names of all databases on the server. Used to
// find framework-derived parallel-test shards of auxiliary databases.
func (pg *PostgreSQL) ListDatabases() ([]string, error) {
	out, err := pg.output("psql", "-lqt")
	if err != nil {
		return nil, fmt.Errorf("failed to list databases: %w", err)
	}
	return parsePsqlListNamesChecked(string(out))
}

// parsePsqlListNames extracts the database names from psql -lqt output.
func parsePsqlListNames(output string) []string {
	names, _ := parsePsqlListNamesChecked(output)
	return names
}

func parsePsqlListNamesChecked(output string) ([]string, error) {
	var names []string
	scanner := bufio.NewScanner(strings.NewReader(output))
	for scanner.Scan() {
		parts := strings.Split(scanner.Text(), "|")
		if len(parts) == 0 {
			continue
		}
		if name := strings.TrimSpace(parts[0]); name != "" {
			names = append(names, name)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("database listing incomplete")
	}
	return names, nil
}

func (pg *PostgreSQL) Clone(template, target string) error {
	if !dbIdentifierRe.MatchString(target) {
		return fmt.Errorf("invalid database identifier: %q", target)
	}
	if !dbIdentifierRe.MatchString(template) {
		return fmt.Errorf("invalid database identifier: %q", template)
	}

	// Serialize clones of this template across every gtl process on the host.
	// createdb --template requires the template to have no other sessions, and
	// two concurrent `gtl new` runs cloning the same template would otherwise
	// race — each terminating the other's connections mid-clone. A flock on a
	// per-template lock file (advisory, released on unlock or process exit)
	// provides cross-process mutual exclusion; an in-process sync.Mutex could
	// not, since separate gtl invocations don't share memory.
	unlock, err := LockTemplate(template)
	if err != nil {
		return fmt.Errorf("locking template %s: %w", template, err)
	}
	defer unlock()

	// Terminate sessions still connected to the template (e.g. a lingering app
	// or an interrupted earlier clone) so createdb isn't rejected. Scoped by
	// datname = template, this only touches sessions on THIS template; because
	// the flock above serializes same-template clones, it can never kill a
	// concurrent clone's own createdb connection.
	// SAFETY: template is validated by dbIdentifierRe above, which only allows
	// [a-zA-Z_][a-zA-Z0-9_]* — no quotes, semicolons, or special characters.
	// This prevents SQL injection in the pg_terminate_backend query.
	terminateSQL := fmt.Sprintf(
		"SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = '%s' AND pid <> pg_backend_pid();",
		template,
	)
	_ = pg.runSilent("psql", "-d", "postgres", "-c", terminateSQL)

	if err := pg.run("createdb", target, "--template", template); err != nil {
		return fmt.Errorf("failed to clone database %s -> %s: %w", template, target, err)
	}

	return nil
}

// Create creates an empty database with no template — the degraded fallback
// when the configured template can't be cloned. Not serialized by LockTemplate:
// createdb without --template needs no session exclusivity.
func (pg *PostgreSQL) Create(name string) error {
	if !dbIdentifierRe.MatchString(name) {
		return fmt.Errorf("invalid database identifier: %q", name)
	}
	if err := pg.run("createdb", name); err != nil {
		return fmt.Errorf("failed to create database %s: %w", name, err)
	}
	return nil
}

func (pg *PostgreSQL) Drop(target string) error {
	if !dbIdentifierRe.MatchString(target) {
		return fmt.Errorf("invalid database identifier: %q", target)
	}
	return pg.runSilent("dropdb", "--if-exists", target)
}

// ForArchive returns an adapter that can run with nobody watching: it never
// asks for a password, and gives up on a server that does not answer.
func ForArchive(ctx context.Context, connArgs []string) *PostgreSQL {
	return (&PostgreSQL{ConnArgs: connArgs}).Unattended(ctx, 10, 30*time.Second)
}

// Unattended returns a copy of pg that never prompts (-w) and gives up on a
// server that does not answer: connectSeconds bounds the connection
// (PGCONNECT_TIMEOUT) and timeout each command. A checked adapter keeps its
// captured environment.
func (pg *PostgreSQL) Unattended(ctx context.Context, connectSeconds int, timeout time.Duration) *PostgreSQL {
	env := pg.checkedEnv
	if env == nil {
		env = os.Environ()
	}
	env = append(append([]string{}, env...), "PGCONNECT_TIMEOUT="+strconv.Itoa(connectSeconds))
	out := &PostgreSQL{ConnArgs: append([]string{"-w"}, pg.ConnArgs...), checkedEnv: pg.checkedEnv}
	run := func(name string, args ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, pgTool(name), args...)
		cmd.Env = env
		cmd.WaitDelay = time.Second
		output, err := cmd.Output()
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(exit.Stderr) > 0 {
			err = errors.New(strings.TrimSpace(string(exit.Stderr)))
		}
		return output, err
	}
	out.execOutput = run
	out.execRun = func(name string, args ...string) error {
		_, err := run(name, args...)
		return err
	}
	return out
}

// DropClosingConnections drops a database that other programs may have open. It
// accepts any name a registration can hold, such as one with a hyphen, because
// the name is only ever passed as an argument or a quoted literal.
func (pg *PostgreSQL) DropClosingConnections(target string) error {
	if target == "" || strings.ContainsRune(target, 0) || target == "postgres" || target == "template0" || target == "template1" {
		return fmt.Errorf("refusing to drop database %q", target)
	}
	if pg.runSilent("dropdb", "--if-exists", "--force", "--", target) == nil {
		return nil
	}
	// PostgreSQL before 13 has no --force.
	_ = pg.runSilent("psql", "-d", "postgres", "-c", fmt.Sprintf(
		"SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = '%s' AND pid <> pg_backend_pid();",
		strings.ReplaceAll(target, "'", "''"),
	))
	return pg.runSilent("dropdb", "--if-exists", "--", target)
}

func (pg *PostgreSQL) Rename(oldName, newName string) error {
	if !dbIdentifierRe.MatchString(oldName) {
		return fmt.Errorf("invalid database identifier: %q", oldName)
	}
	if !dbIdentifierRe.MatchString(newName) {
		return fmt.Errorf("invalid database identifier: %q", newName)
	}
	// Terminate active connections before renaming — ALTER DATABASE RENAME TO
	// requires no other sessions connected to the target database.
	// SAFETY: oldName is validated by dbIdentifierRe above.
	terminateSQL := fmt.Sprintf(
		"SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = '%s' AND pid <> pg_backend_pid();",
		oldName,
	)
	_ = pg.runSilent("psql", "-d", "postgres", "-c", terminateSQL)
	// SAFETY: both identifiers are validated by dbIdentifierRe above.
	renameSQL := fmt.Sprintf("ALTER DATABASE %s RENAME TO %s", oldName, newName)
	return pg.runSilent("psql", "-d", "postgres", "-c", renameSQL)
}

func (pg *PostgreSQL) Restore(target, dumpFile string) error {
	if !dbIdentifierRe.MatchString(target) {
		return fmt.Errorf("invalid database identifier: %q", target)
	}

	if err := pg.run("createdb", target); err != nil {
		return fmt.Errorf("creating database %s: %w", target, err)
	}

	var err error
	if isCustomFormat(dumpFile) {
		err = pg.run("pg_restore", "--no-owner", "--no-acl", "-d", target, dumpFile)
	} else {
		err = pg.run("psql", "-d", target, "-f", dumpFile)
	}
	if err != nil {
		return fmt.Errorf("restoring %s into %s: %w", dumpFile, target, err)
	}
	return nil
}

func isCustomFormat(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	// pg_dump custom format starts with "PGDMP"
	header := make([]byte, 5)
	n, _ := f.Read(header)
	return n == 5 && string(header) == "PGDMP"
}

// LockTemplate acquires an exclusive, cross-process advisory lock keyed on the
// template name and returns a release function. The lock file lives under the
// gtl config dir so every gtl invocation on the host agrees on the same path.
// Exported so setup's template auto-provisioning serializes against concurrent
// clones of the same template. Callers must validate template as an identifier
// first (dbIdentifierRe), so it is safe as a filename component (no path
// separators or traversal).
func LockTemplate(template string) (func(), error) {
	if !dbIdentifierRe.MatchString(template) {
		return nil, fmt.Errorf("invalid database identifier: %q", template)
	}
	dir := filepath.Join(platform.ConfigDir(), "locks")
	if err := os.MkdirAll(dir, platform.DirMode); err != nil {
		return nil, err
	}
	lockPath := filepath.Join(dir, "template-"+template+".lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, platform.PrivateFileMode)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}
