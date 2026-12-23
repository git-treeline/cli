package format

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/git-treeline/cli/internal/config"
	"github.com/git-treeline/cli/internal/database"
)

func TestIsWorkerCopyOf(t *testing.T) {
	cases := []struct {
		db, name string
		want     bool
	}{
		{"app_feat_test", "app_feat_test", true},
		{"app_feat_test_0", "app_feat_test", true},
		{"app_feat_test_17", "app_feat_test", true},
		{"app_feat_test-1", "app_feat_test", true},
		{"app_feat_test_x", "app_feat_test", false},
		{"app_feat_test_10a", "app_feat_test", false},
		{"app_feat_test_", "app_feat_test", false},
		{"app_feat_test-", "app_feat_test", false},
		{"app_feat_test_0_1", "app_feat_test", false},
		{"app_feat_testing", "app_feat_test", false},
		{"app_feat_tes", "app_feat_test", false},
		{"app_feat_test", "", false},
		// parallel_tests: TEST_ENV_NUMBER appended, empty for the first worker.
		{"app_feat_test2", "app_feat_test", true},
		{"app_feat_test17", "app_feat_test", true},
		{"app_feat_test1", "app_feat_test", true}, // --first-is-1
		{"app_feat_test0", "app_feat_test", false},
		{"app_feat_test02", "app_feat_test", false},
		{"app_feat_test2x", "app_feat_test", false},
	}
	for _, c := range cases {
		if got := IsWorkerCopyOf(c.db, c.name); got != c.want {
			t.Errorf("IsWorkerCopyOf(%q, %q) = %v, want %v", c.db, c.name, got, c.want)
		}
	}
}

func TestIsTestExtraKey(t *testing.T) {
	for key, want := range map[string]bool{"test": true, "queue_test": true, "queue": false, "testing": false, "test_queue": false} {
		if got := IsTestExtraKey(key); got != want {
			t.Errorf("IsTestExtraKey(%q) = %v", key, got)
		}
	}
}

func TestTestDatabaseNames(t *testing.T) {
	a := Allocation{
		"databases":      []any{"app_feat", "app_feat_test", "app_feat_queue", "app_feat_cable_test"},
		"database_extra": map[string]any{"test": "app_feat_test", "queue": "app_feat_queue", "cable_test": "app_feat_cable_test"},
	}
	if got := TestDatabaseNames(a); !slices.Equal(got, []string{"app_feat_cable_test", "app_feat_test"}) {
		t.Fatalf("names = %v", got)
	}

	main := Allocation{"main_worktree": true, "database_extra": map[string]any{"test": "app_development_test"}}
	if got := TestDatabaseNames(main); got != nil {
		t.Fatalf("main checkout's test databases must never be release targets, got %v", got)
	}

	// Entries without the named form (list-form extras, or made before the
	// project declared a test database) are never guessed.
	legacy := Allocation{"databases": []any{"app_feat", "app_feat_test"}}
	if got := TestDatabaseNames(legacy); got != nil {
		t.Fatalf("names guessed for legacy entry: %v", got)
	}
}

type fakeTestServer struct {
	listed    []string
	listErr   error
	connected map[string]bool
	failDrop  map[string]error
	dropped   []string
}

func (f *fakeTestServer) ListDatabases() ([]string, error) { return f.listed, f.listErr }
func (f *fakeTestServer) DropIdle(name string) error {
	if f.connected[name] {
		return database.ErrDatabaseInUse
	}
	if err := f.failDrop[name]; err != nil {
		return err
	}
	f.dropped = append(f.dropped, name)
	return nil
}

func featAllocation() Allocation {
	return Allocation{
		"worktree":         "/w/feat",
		"database_adapter": "postgresql",
		"databases":        []any{"app_feat", "app_feat_queue", "app_feat_test"},
		"database_extra":   map[string]any{"queue": "app_feat_queue", "test": "app_feat_test"},
	}
}

func TestDropTestDatabases_DropsTestAndWorkerCopiesOnly(t *testing.T) {
	server := &fakeTestServer{listed: []string{
		"app_feat", "app_feat_queue", "app_feat_queue_0",
		"app_feat_test", "app_feat_test_0", "app_feat_test_3", "app_feat_test-1",
		"app_feat_test_x", "app_feat_test_10a", "app_feat_testing",
		"app_other_test", "app_other_test_0", "app_template",
	}}
	got := DropTestDatabases(featAllocation(), nil, map[string]bool{"app_other_test": true}, server, allowAll{})
	want := []string{"app_feat_test", "app_feat_test-1", "app_feat_test_0", "app_feat_test_3"}
	if !slices.Equal(server.dropped, want) || len(got.Failed) != 0 || got.ListErr != nil {
		t.Fatalf("dropped %v (result %+v), want %v", server.dropped, got, want)
	}
}

func TestDropTestDatabases_NeverTouchesLiveWorkerCopiesOrTemplate(t *testing.T) {
	// Another live allocation keeps app_feat_test (a name collision); its
	// worker copies are protected with it, as is anything named for the template.
	a := Allocation{"database_extra": map[string]any{"test": "app_feat_test"}}
	targets := testDropTargets(TestDatabaseNames(a), []string{"app_feat_test", "app_feat_test_0", "app_feat_test-2"}, true, map[string]bool{"app_feat_test": true}, "")
	if len(targets) != 0 {
		t.Fatalf("live allocation's databases targeted: %v", targets)
	}
	tmpl := Allocation{"database_extra": map[string]any{"test": "app_template"}}
	targets = testDropTargets(TestDatabaseNames(tmpl), []string{"app_template", "app_template_1"}, true, nil, "app_template")
	if len(targets) != 0 {
		t.Fatalf("template targeted: %v", targets)
	}
}

func TestDropTestDatabases_SkipsConnectedAndReportsFailures(t *testing.T) {
	server := &fakeTestServer{
		listed:    []string{"app_feat_test", "app_feat_test_0", "app_feat_test_1"},
		connected: map[string]bool{"app_feat_test_0": true},
		failDrop:  map[string]error{"app_feat_test_1": errors.New("boom")},
	}
	got := DropTestDatabases(featAllocation(), nil, nil, server, allowAll{})
	if !slices.Equal(got.Dropped, []string{"app_feat_test"}) {
		t.Fatalf("dropped = %v", got.Dropped)
	}
	if len(got.Failed) != 2 || got.Failed[0] != (DropFailure{"app_feat_test_0", "it has open connections"}) || got.Failed[1].Database != "app_feat_test_1" {
		t.Fatalf("failed = %+v", got.Failed)
	}
}

func TestDropTestDatabases_ListingFailureDropsExactNameAndReports(t *testing.T) {
	server := &fakeTestServer{listErr: errors.New("no server")}
	got := DropTestDatabases(featAllocation(), nil, nil, server, allowAll{})
	if !slices.Equal(server.dropped, []string{"app_feat_test"}) || got.ListErr == nil || !got.Reported() {
		t.Fatalf("dropped %v, result %+v", server.dropped, got)
	}
}

func TestDropTestDatabases_NoTestExtraIsNoop(t *testing.T) {
	server := &fakeTestServer{listErr: errors.New("must not be called")}
	a := Allocation{"databases": []any{"app_feat"}}
	if got := DropTestDatabases(a, nil, nil, server, allowAll{}); got.Reported() || len(got.Dropped) > 0 {
		t.Fatalf("result %+v", got)
	}
}

type allowAll struct{}

func (allowAll) RefuseName(string) string   { return "" }
func (allowAll) RefuseTarget(string) string { return "" }

type refuseSome struct{ names, targets map[string]bool }

func (r refuseSome) RefuseName(n string) string {
	if r.names[n] {
		return "shared"
	}
	return ""
}
func (r refuseSome) RefuseTarget(db string) string {
	if r.targets[db] {
		return "another worktree's development database"
	}
	return ""
}

func TestDropTestDatabases_GuardRefusalsAreReportedNotDropped(t *testing.T) {
	server := &fakeTestServer{listed: []string{"app_feat_test", "app_feat_test_0", "app_feat_test_2"}}
	got := DropTestDatabases(featAllocation(), nil, nil, server, refuseSome{targets: map[string]bool{"app_feat_test_2": true}})
	if !slices.Equal(server.dropped, []string{"app_feat_test", "app_feat_test_0"}) || len(got.Failed) != 1 || got.Failed[0].Database != "app_feat_test_2" {
		t.Fatalf("dropped %v, failed %+v", server.dropped, got.Failed)
	}

	server = &fakeTestServer{listed: []string{"app_feat_test", "app_feat_test_0"}}
	got = DropTestDatabases(featAllocation(), nil, nil, server, refuseSome{names: map[string]bool{"app_feat_test": true}})
	if len(server.dropped) != 0 || len(got.Failed) != 1 {
		t.Fatalf("refused name still dropped: %v, %+v", server.dropped, got.Failed)
	}
}

func TestDropTestDatabases_NoGuardDropsNothing(t *testing.T) {
	server := &fakeTestServer{listed: []string{"app_feat_test"}}
	got := DropTestDatabases(featAllocation(), nil, nil, server, nil)
	if len(server.dropped) != 0 || len(got.Failed) != 1 {
		t.Fatalf("dropped %v, failed %+v", server.dropped, got.Failed)
	}
}

func TestOpenTestDatabaseServer_IsUnattended(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, config.ProjectConfigFile), []byte("project: app\ndatabase:\n  host: localhost\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	server, err := OpenTestDatabaseServer(Allocation{"database_adapter": "postgresql"}, config.LoadProjectConfigReadOnlyQuiet(dir), false)
	if err != nil {
		t.Fatal(err)
	}
	pg, ok := server.(*database.PostgreSQL)
	if !ok || len(pg.ConnArgs) == 0 || pg.ConnArgs[0] != "-w" {
		t.Fatalf("server %#v must never prompt for a password", server)
	}
}
