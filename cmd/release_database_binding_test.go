package cmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/git-treeline/cli/internal/database"
	"github.com/git-treeline/cli/internal/format"
	"github.com/git-treeline/cli/internal/registry"
	"github.com/git-treeline/cli/internal/service"
)

// A project config naming only adapter and template, as most projects do.
const releaseDefaultDatabaseConfig = "project: lifecycle_fixture\nhooks: {}\ndatabase:\n  adapter: postgresql\n  template: app_template\n"

// releaseDefaultDatabaseFixture is a tracked allocation holding a PostgreSQL
// database whose config sets none of database.host, port or user.
func releaseDefaultDatabaseFixture(t *testing.T) (*releaseExecutor, registry.ReleaseRequest, *releaseDriver) {
	t.Helper()
	e, intent := releaseExecutorFixture(t)
	if err := os.WriteFile(filepath.Join(intent.Target.Path, ".treeline.yml"), []byte(releaseDefaultDatabaseConfig), 0600); err != nil {
		t.Fatal(err)
	}
	plan, err := loadReleaseHookPlan(intent.Target.Path)
	if err != nil {
		t.Fatal(err)
	}
	intent.HooksDigest = plan.digest()
	intent.DatabaseConfigRevision = commandDatabaseRevision(t, intent.Target.Path)
	if err := e.Registry.Allocate(registry.Allocation{"worktree": intent.Target.Path, "project": "lifecycle_fixture", "database": "app", "databases": []string{"app"}, "database_adapter": "postgresql"}); err != nil {
		t.Fatal(err)
	}
	hosts := filepath.Join(t.TempDir(), "hosts")
	if err := os.WriteFile(hosts, []byte("127.0.0.1 localhost\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d := &releaseDriver{registry: e.Registry,
		runtime:   releaseRuntimeAdapter{Registry: e.Registry},
		databases: releaseDatabasesAdapter{Registry: e.Registry},
		hooks: releaseHooksAdapter{Registry: e.Registry, RunHook: func(context.Context, string, string) checkedHookOutcome {
			t.Fatal("empty plan ran a hook")
			return hookUncertain
		}},
		hosts: releaseHostsAdapter{Registry: e.Registry, Domain: "example.test", Read: func() (service.ManagedHostsSnapshot, error) { return service.ReadManagedHostsStrict(hosts) }},
	}
	e.Preflight, e.RunPhase = d.preflight, d.run
	return e, intent, d
}

func TestReleaseBlockedByExplicitBindingRuleResumesAfterFix(t *testing.T) {
	e, intent, d := releaseDefaultDatabaseFixture(t)
	// The rule shipped in v0.59.2–v0.61.0: only explicit coordinates bind.
	d.databases.NewAdapter = database.ForCheckedCleanup
	op, err := e.Start(context.Background(), intent)
	requireReleaseExecutionCode(t, err, "preflight_blocked")
	var refusal *releaseExecutionError
	if !errors.As(err, &refusal) || refusal.Reason != reasonDatabaseUnbound {
		t.Fatalf("reason = %v", err)
	}
	// Recorded as before: the gate refusal lands on the next phase.
	if op == nil || op.Outcome() != "blocked" || op.Phases[0].Name != registry.PhasePreHook || op.Phases[0].State != "blocked" || op.Phases[0].Code != "failed" {
		t.Fatalf("receipt changed: %+v", op)
	}
	recorded := op.ReleaseRequest

	fake := &releaseDatabaseFake{}
	d.databases.NewAdapter = func(name string, args []string) (database.Adapter, error) {
		if name != "postgresql" || len(args) != 0 {
			t.Fatalf("config coordinates changed: %s %q", name, args)
		}
		return fake, nil
	}
	e.Registry = registry.New(e.Registry.Path)
	completed, err := e.Resume(context.Background(), recorded)
	if err != nil || completed == nil || completed.Outcome() != "completed" {
		t.Fatalf("resume after fix: %+v %v", completed, err)
	}
	if !reflect.DeepEqual(fake.drops, []string{"app"}) {
		t.Fatal(fake.drops)
	}
	if completed.DatabaseConfigRevision != recorded.DatabaseConfigRevision || completed.DatabaseConfigRevision != commandDatabaseRevision(t, intent.Target.Path) {
		t.Fatal("retained database revision no longer matches the unchanged config")
	}
}

func TestReleasePreflightNamesPGEnvironmentRefusal(t *testing.T) {
	for _, variable := range []string{"PGHOST", "PGHOSTADDR", "PGPORT", "PGUSER", "PGDATABASE", "PGSERVICE", "PGSERVICEFILE", "PGSYSCONFDIR", "PGOPTIONS"} {
		t.Run(variable, func(t *testing.T) {
			e, intent, _ := releaseDefaultDatabaseFixture(t)
			t.Setenv(variable, "never-print-this-value")
			e.RunPhase = func(context.Context, registry.ReleaseOperation, registry.ReleasePhase) registry.PhaseResult {
				t.Fatal("refused preflight dispatched effect")
				return registry.PhaseResult{}
			}
			_, err := e.Start(context.Background(), intent)
			var refusal *releaseExecutionError
			if !errors.As(err, &refusal) || refusal.Code != "preflight_blocked" || refusal.Reason != reasonPGEnvironment {
				t.Fatalf("got %+v", err)
			}
			var stderr bytes.Buffer
			printReleaseReason(&stderr, err)
			if stderr.String() != "gtl: release refused: pg_environment: "+releaseReasonText[reasonPGEnvironment]+"\n" || strings.Contains(stderr.String(), "never-print") {
				t.Fatalf("stderr %q", stderr.String())
			}
		})
	}
}

func TestReleasePublicStartPrintsReasonWithUnchangedJSON(t *testing.T) {
	e, intent, d := releaseDefaultDatabaseFixture(t)
	d.databases.NewAdapter = database.ForCheckedCleanup
	factory := func(reg *registry.Registry) (*releaseExecutor, error) { e.Registry = reg; return e, nil }
	status, stderr, err := executePublicReleaseStderr(t, newReleaseStartCommand(e.Registry.Path, factory), publicRequestJSON(t, intent))
	if err == nil || status.Outcome != "preflight_blocked" || status.Operation == nil {
		t.Fatalf("status %+v err %v", status, err)
	}
	if stderr != "gtl: release refused: database_unbound: "+releaseReasonText[reasonDatabaseUnbound]+"\n" {
		t.Fatalf("stderr %q", stderr)
	}
	d.databases.NewAdapter = func(string, []string) (database.Adapter, error) { return &releaseDatabaseFake{}, nil }
	status, stderr, err = executePublicReleaseStderr(t, newReleaseResumeCommand(e.Registry.Path, factory), "", intent.OperationID)
	if err != nil || status.Outcome != "completed" || stderr != "" {
		t.Fatalf("resume %+v %q %v", status, stderr, err)
	}
}

func TestReleaseReasonLines(t *testing.T) {
	for reason, text := range releaseReasonText {
		var out bytes.Buffer
		printReleaseReason(&out, &releaseExecutionError{Code: "preflight_blocked", Reason: reason})
		line := out.String()
		if line != "gtl: release refused: "+reason+": "+text+"\n" || strings.Count(line, "\n") != 1 {
			t.Fatalf("%s: %q", reason, line)
		}
	}
	for _, err := range []error{nil, errors.New("other"), releaseRefusal("blocked"), &releaseExecutionError{Code: "preflight_blocked", Reason: "not_a_reason"}} {
		var out bytes.Buffer
		printReleaseReason(&out, err)
		if out.Len() != 0 {
			t.Fatalf("%v printed %q", err, out.String())
		}
	}
	for want, err := range map[string]error{
		reasonDatabaseUnbound: errors.Join(format.ErrDatabaseCleanupPlan, database.ErrCleanupUnbound),
		reasonPGEnvironment:   errors.Join(format.ErrDatabaseCleanupPlan, database.ErrCleanupAmbient),
		reasonConfigChanged:   format.ErrDatabaseCleanupConfig,
		reasonDatabasePlan:    format.ErrDatabaseCleanupPlan,
	} {
		if got := databaseCleanupReason(err); got != want {
			t.Fatalf("%v: %s", err, got)
		}
	}
}

func clearPGEnvironment(t *testing.T) {
	t.Helper()
	for _, entry := range os.Environ() {
		key, value, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "PG") {
			t.Setenv(key, value)
			if err := os.Unsetenv(key); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestReleaseInspectRefusesUnbindableDatabaseBeforeReserving(t *testing.T) {
	e, intent, _ := releaseDefaultDatabaseFixture(t)
	clearPGEnvironment(t)
	t.Setenv("PGSERVICE", "never-print-this-value")
	before, err := os.ReadFile(e.Registry.Path)
	if err != nil {
		t.Fatal(err)
	}
	_, stdout, stderr, err := executeReleaseInspectStderr(t, e.Registry.Path, intent.Target.Path, "--operation-id", intent.OperationID, "--drop-db")
	requireReleaseExecutionCode(t, err, "config_unavailable")
	if len(stdout) != 0 || stderr != "gtl: release refused: pg_environment: "+releaseReasonText[reasonPGEnvironment]+"\n" {
		t.Fatalf("stdout %q stderr %q", stdout, stderr)
	}
	after, err := os.ReadFile(e.Registry.Path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("inspect wrote the registry", err)
	}
	if err := e.Registry.CheckReleaseReservations([]string{intent.Target.Path}); err != nil {
		t.Fatal("inspect reserved the target", err)
	}
	// Without --drop-db no database is bound, so nothing is refused.
	if _, _, err := executeReleaseInspect(t, e.Registry.Path, intent.Target.Path, "--operation-id", intent.OperationID); err != nil {
		t.Fatal(err)
	}
}

func TestReleaseInspectExplicitDatabaseConfigUnchanged(t *testing.T) {
	e, intent, _ := releaseDefaultDatabaseFixture(t)
	clearPGEnvironment(t)
	config := releaseDefaultDatabaseConfig + "  host: localhost\n  port: 5432\n  user: treeline\n"
	if err := os.WriteFile(filepath.Join(intent.Target.Path, ".treeline.yml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	captured, _, err := executeReleaseInspect(t, e.Registry.Path, intent.Target.Path, "--operation-id", intent.OperationID, "--drop-db")
	if err != nil || captured.DatabaseConfigRevision != commandDatabaseRevision(t, intent.Target.Path) {
		t.Fatal(captured, err)
	}
}
