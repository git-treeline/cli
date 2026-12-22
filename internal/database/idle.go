package database

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// ErrDatabaseInUse is returned by DropIdle for a database that has open
// connections. Such a database is skipped, never forced.
var ErrDatabaseInUse = errors.New("database has open connections")

// idleNameRe admits the names DropIdle may drop: an identifier, plus the
// hyphen Rails 7.2/8.0 use for parallel-test worker copies (`<name>-<n>`).
// The name only ever travels as an argument or a quoted literal.
var idleNameRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_-]*$`)

// DropIdle drops a database only when nothing is connected to it. It never
// forces: no --force, no pg_terminate_backend. A database with open
// connections returns ErrDatabaseInUse, and dropdb itself refuses one that
// gains a connection after the check.
func (pg *PostgreSQL) DropIdle(target string) error {
	if !idleNameRe.MatchString(target) || target == "postgres" || strings.HasPrefix(target, "template") {
		return fmt.Errorf("invalid database identifier: %q", target)
	}
	out, err := pg.output("psql", "-d", "postgres", "-AtX", "-c", fmt.Sprintf(
		"SELECT count(*) FROM pg_stat_activity WHERE datname = '%s' AND pid <> pg_backend_pid();", target))
	if err != nil {
		return fmt.Errorf("checking connections to %s: %w", target, err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return fmt.Errorf("checking connections to %s: unexpected output", target)
	}
	if n > 0 {
		return ErrDatabaseInUse
	}
	return pg.runSilent("dropdb", "--if-exists", "--", target)
}

// DatabaseSizes returns the on-disk size in bytes of every database the
// server lets clients connect to.
func (pg *PostgreSQL) DatabaseSizes() (map[string]int64, error) {
	out, err := pg.output("psql", "-d", "postgres", "-AtX", "-F", "|", "-c",
		"SELECT datname, pg_database_size(datname) FROM pg_database WHERE datallowconn;")
	if err != nil {
		return nil, fmt.Errorf("failed to read database sizes: %w", err)
	}
	return parseDatabaseSizes(string(out)), nil
}

func parseDatabaseSizes(output string) map[string]int64 {
	sizes := map[string]int64{}
	for line := range strings.SplitSeq(output, "\n") {
		name, size, ok := strings.Cut(strings.TrimSpace(line), "|")
		if !ok || name == "" {
			continue
		}
		if n, err := strconv.ParseInt(size, 10, 64); err == nil {
			sizes[name] = n
		}
	}
	return sizes
}
