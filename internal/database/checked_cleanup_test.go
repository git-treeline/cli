package database

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestCheckedCleanupRejectsImplicitAndAmbientConnections(t *testing.T) {
	explicit := []string{"-h", "localhost", "-p", "5432", "-U", "treeline"}
	for _, args := range [][]string{nil, {"-h", "localhost"}, {"-h", "localhost", "-p", "5432", "-p", "5432"}, {"-h", "a,b", "-p", "5432", "-U", "treeline"}, {"-h", "localhost", "-p", "05432", "-U", "treeline"}, {"-h", "localhost", "-p", "65536", "-U", "treeline"}} {
		if _, err := checkedCleanupAdapter("postgresql", args, nil); err == nil {
			t.Fatalf("accepted implicit or ambiguous connection: %q", args)
		}
	}
	for _, variable := range []string{"PGHOST", "PGHOSTADDR", "PGPORT", "PGUSER", "PGDATABASE", "PGSERVICE", "PGSERVICEFILE", "PGOPTIONS", "PGLOADBALANCEHOSTS", "PGUNKNOWNFUTURESETTING"} {
		_, err := checkedCleanupAdapter("postgresql", explicit, []string{variable + "=private"})
		if err == nil || strings.Contains(err.Error(), "private") {
			t.Fatalf("ambient input accepted or disclosed: %s %v", variable, err)
		}
	}
}

func TestCheckedCleanupCapturesOnlyExplicitCoordinatesAndPrivateEnvironment(t *testing.T) {
	args := []string{"-h", "localhost", "-p", "5432", "-U", "treeline"}
	env := []string{"PATH=/usr/bin", "PGPASSWORD=private", "PGPASSFILE=/private/credentials"}
	adapter, err := checkedCleanupAdapter("postgresql", args, env)
	if err != nil {
		t.Fatal(err)
	}
	pg := adapter.(*PostgreSQL)
	args[1] = "replacement"
	env[1] = "PGHOST=other"
	// Construct only; never start a database process.
	command := pg.command("dropdb", append(pg.ConnArgs, "--if-exists", "fixture")...)
	if !reflect.DeepEqual(command.Args[1:], []string{"-h", "localhost", "-p", "5432", "-U", "treeline", "--if-exists", "fixture"}) {
		t.Fatal(command.Args)
	}
	if !reflect.DeepEqual(command.Env, []string{"PATH=/usr/bin", "PGPASSWORD=private", "PGPASSFILE=/private/credentials"}) {
		t.Fatal("environment changed after preparation")
	}
	empty, err := checkedCleanupAdapter("postgresql", []string{"-h", "localhost", "-p", "5432", "-U", "treeline"}, nil)
	if err != nil || empty.(*PostgreSQL).command("dropdb").Env == nil {
		t.Fatal("empty environment inherited ambient state", err)
	}
	sqlite, err := checkedCleanupAdapter("sqlite", nil, []string{"PGHOST=elsewhere"})
	if _, ok := sqlite.(*SQLite); err != nil || !ok {
		t.Fatal("unrelated sqlite connection rejected", err)
	}
}

func TestCheckedPostgreSQLCloneAndDropStayOnExplicitConnection(t *testing.T) {
	t.Setenv("GTL_HOME", t.TempDir())
	args := []string{"-h", "127.0.0.1", "-p", "5432", "-U", "qa"}
	adapter, err := checkedCleanupAdapter("postgresql", args, []string{"PATH=/usr/bin"})
	if err != nil {
		t.Fatal(err)
	}
	pg := adapter.(*PostgreSQL)
	var calls []cmdCall
	pg.execRun = func(name string, args ...string) error {
		calls = append(calls, cmdCall{name: name, args: append([]string(nil), args...)})
		return nil
	}
	const template = "treeline_dev_host_migration_qa_template"
	const target = template + "_qa_one"
	if err := pg.Clone(template, target); err != nil {
		t.Fatal(err)
	}
	if err := pg.Drop(target); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 3 {
		t.Fatal(calls)
	}
	for _, call := range calls {
		if len(call.args) < 6 || !reflect.DeepEqual(call.args[:6], args) {
			t.Fatal("connection changed", call)
		}
	}
	if calls[0].name != "psql" || !strings.Contains(calls[0].args[len(calls[0].args)-1], "datname = '"+template+"'") {
		t.Fatal("template session scope changed", calls[0])
	}
	if calls[1].name != "createdb" || !reflect.DeepEqual(calls[1].args[6:], []string{target, "--template", template}) {
		t.Fatal("clone changed", calls[1])
	}
	if calls[2].name != "dropdb" || !reflect.DeepEqual(calls[2].args[6:], []string{"--if-exists", target}) {
		t.Fatal("cleanup changed", calls[2])
	}
}

func fixedCreationDefaults() (map[string]string, bool) {
	return map[string]string{"-h": "/tmp", "-p": "5432", "-U": "owner"}, true
}

func TestCheckedReleaseBindsUnsetCoordinatesToCreationDefaults(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want []string
	}{
		{"none set", nil, []string{"-h", "/tmp", "-p", "5432", "-U", "owner"}},
		// A host-only config keeps its host; creation used libpq's default port
		// and user against it, so those come from the creation defaults.
		{"host only", []string{"-h", "localhost"}, []string{"-h", "localhost", "-p", "5432", "-U", "owner"}},
		{"port only", []string{"-p", "5433"}, []string{"-h", "/tmp", "-p", "5433", "-U", "owner"}},
		{"user only", []string{"-U", "app"}, []string{"-h", "/tmp", "-p", "5432", "-U", "app"}},
		{"all set", []string{"-h", "db.local", "-p", "6543", "-U", "app"}, []string{"-h", "db.local", "-p", "6543", "-U", "app"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			adapter, err := checkedReleaseAdapter("postgresql", tc.args, []string{"PATH=/usr/bin", "PGPASSWORD=private"}, fixedCreationDefaults)
			if err != nil {
				t.Fatal(err)
			}
			pg := adapter.(*PostgreSQL)
			// Construct only; never start a database process.
			command := pg.command("dropdb", append(pg.ConnArgs, "--if-exists", "fixture")...)
			if !reflect.DeepEqual(command.Args[1:], append(append([]string(nil), tc.want...), "--if-exists", "fixture")) {
				t.Fatal(command.Args)
			}
		})
	}
}

func TestCheckedReleaseExplicitConfigIgnoresCreationDefaults(t *testing.T) {
	explicit := []string{"-h", "localhost", "-p", "5432", "-U", "treeline"}
	adapter, err := checkedReleaseAdapter("postgresql", explicit, nil, func() (map[string]string, bool) {
		t.Fatal("explicit config consulted creation defaults")
		return nil, false
	})
	if err != nil || !reflect.DeepEqual(adapter.(*PostgreSQL).ConnArgs, explicit) {
		t.Fatal(adapter, err)
	}
	if _, err := checkedReleaseAdapter("postgresql", explicit, []string{"PGHOST=elsewhere"}, fixedCreationDefaults); !errors.Is(err, ErrCleanupAmbient) {
		t.Fatal("explicit config accepted ambient routing", err)
	}
}

func TestCheckedReleaseRefusesRedirectableOrUnstatedDefaults(t *testing.T) {
	for _, variable := range []string{"PGHOST", "PGHOSTADDR", "PGPORT", "PGUSER", "PGDATABASE", "PGSERVICE", "PGSERVICEFILE", "PGSYSCONFDIR", "PGOPTIONS", "PGTARGETSESSIONATTRS", "PGUNKNOWNFUTURESETTING"} {
		for _, args := range [][]string{nil, {"-h", "localhost"}} {
			_, err := checkedReleaseAdapter("postgresql", args, []string{variable + "=private"}, fixedCreationDefaults)
			if !errors.Is(err, ErrCleanupAmbient) || strings.Contains(err.Error(), "private") {
				t.Fatalf("%s with %q: %v", variable, args, err)
			}
		}
	}
	unavailable := func() (map[string]string, bool) { return nil, false }
	if _, err := checkedReleaseAdapter("postgresql", nil, nil, unavailable); !errors.Is(err, ErrCleanupUnbound) {
		t.Fatal("unstated defaults accepted", err)
	}
	for _, args := range [][]string{{"-h"}, {"-h", "a", "-h", "b"}, {"-d", "other"}, {"-h", "a,b"}, {"-p", "05432"}} {
		if _, err := checkedReleaseAdapter("postgresql", args, nil, fixedCreationDefaults); !errors.Is(err, ErrCleanupUnbound) {
			t.Fatalf("accepted ambiguous connection %q: %v", args, err)
		}
	}
	if _, err := checkedReleaseAdapter("mysql", nil, nil, fixedCreationDefaults); !errors.Is(err, ErrCleanupUnbound) {
		t.Fatal("unsupported adapter accepted", err)
	}
	if adapter, err := checkedReleaseAdapter("sqlite", nil, []string{"PGHOST=elsewhere"}, unavailable); err != nil {
		t.Fatal("sqlite refused", err)
	} else if _, ok := adapter.(*SQLite); !ok {
		t.Fatal(adapter)
	}
}

func TestCreationDefaultsOnlyForBuildsWithUpstreamSocketDefaults(t *testing.T) {
	want := map[string]string{"-h": "/tmp", "-p": "5432", "-U": "owner"}
	for _, tools := range [][]string{
		{"/Applications/Postgres.app/Contents/Versions/17/bin/psql", "/Applications/Postgres.app/Contents/Versions/17/bin/dropdb"},
		{"/opt/homebrew/Cellar/libpq/17.2/bin/psql", "/opt/homebrew/Cellar/libpq/17.2/bin/dropdb"},
		{"/usr/local/Cellar/postgresql@16/16.6/bin/psql", "/usr/local/Cellar/postgresql@16/16.6/bin/dropdb"},
		{"/Library/PostgreSQL/16/bin/psql", "/Library/PostgreSQL/16/bin/dropdb"},
	} {
		got, ok := creationDefaults("darwin", tools, "owner")
		if !ok || !reflect.DeepEqual(got, want) {
			t.Fatalf("%q: %v %v", tools, got, ok)
		}
	}
	for _, tc := range []struct {
		goos  string
		tools []string
		user  string
	}{
		{"linux", []string{"/usr/bin/psql", "/usr/bin/dropdb"}, "owner"},
		{"darwin", []string{"/nix/store/abc-postgresql/bin/psql", "/nix/store/abc-postgresql/bin/dropdb"}, "owner"},
		{"darwin", []string{"/opt/homebrew/bin/psql", "/nix/store/abc-postgresql/bin/dropdb"}, "owner"},
		{"darwin", []string{"psql", "dropdb"}, "owner"},
		{"darwin", []string{"/opt/homebrew/../../tmp/psql"}, "owner"},
		{"darwin", nil, "owner"},
		{"darwin", []string{"/opt/homebrew/bin/psql"}, ""},
	} {
		if got, ok := creationDefaults(tc.goos, tc.tools, tc.user); ok {
			t.Fatalf("%+v stated defaults %v", tc, got)
		}
	}
}
