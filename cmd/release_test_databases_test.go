package cmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/git-treeline/cli/internal/config"
	"github.com/git-treeline/cli/internal/database"
	"github.com/git-treeline/cli/internal/format"
	"github.com/git-treeline/cli/internal/registry"
	"github.com/git-treeline/cli/internal/worktree"
)

// TestMain keeps every cmd test off real database servers: the always-on
// test database drop would otherwise reach the machine's Postgres.
func TestMain(m *testing.M) {
	refuse := &recordingTestServer{listErr: errors.New("no server in tests"), dropErr: errors.New("no server in tests")}
	openTestDatabaseServer = func(format.Allocation, *config.ProjectConfig, bool) (format.TestDatabaseServer, error) {
		return refuse, nil
	}
	archiveTestDatabaseServer = func(context.Context, []string) format.TestDatabaseServer { return refuse }
	// No git in tests unless a test says what it has: the release guard then
	// refuses every drop.
	releaseListWorktrees = func(string) ([]worktree.Registered, error) { return nil, errors.New("no git in tests") }
	os.Exit(m.Run())
}

type recordingTestServer struct {
	listed    []string
	listErr   error
	dropErr   error
	connected map[string]bool
	dropped   []string
	checked   []bool
}

func (s *recordingTestServer) ListDatabases() ([]string, error) { return s.listed, s.listErr }
func (s *recordingTestServer) DropIdle(name string) error {
	if s.dropErr != nil {
		return s.dropErr
	}
	if s.connected[name] {
		return database.ErrDatabaseInUse
	}
	s.dropped = append(s.dropped, name)
	return nil
}

func useTestServer(t *testing.T, server *recordingTestServer) {
	t.Helper()
	previous := openTestDatabaseServer
	openTestDatabaseServer = func(_ format.Allocation, _ *config.ProjectConfig, checked bool) (format.TestDatabaseServer, error) {
		server.checked = append(server.checked, checked)
		return server, nil
	}
	t.Cleanup(func() { openTestDatabaseServer = previous })
	useGit(t, "/fixture/app-main")
}

// useGit makes the release guard see mainRepo as the main checkout with the
// given linked worktrees.
func useGit(t *testing.T, mainRepo string, linked ...worktree.Registered) {
	t.Helper()
	prevList, prevDetect := releaseListWorktrees, releaseDetectMainRepo
	releaseListWorktrees = func(string) ([]worktree.Registered, error) { return linked, nil }
	releaseDetectMainRepo = func(string) string { return mainRepo }
	t.Cleanup(func() { releaseListWorktrees, releaseDetectMainRepo = prevList, prevDetect })
}

const testDBConfig = "project: app\ndatabase:\n  adapter: postgresql\n  template: app_development\n  extra:\n    test: \"{database}_test\"\n    queue: \"{database}_queue\"\n"

func testDBWorktree(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, config.ProjectConfigFile), []byte(testDBConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

func testDBAllocation(root, slug string) registry.Allocation {
	primary := "app_development_" + slug
	return registry.Allocation{
		"worktree": root, "worktree_name": slug, "project": "app", "database_adapter": "postgresql",
		"database":       primary,
		"databases":      []any{primary, primary + "_queue", primary + "_test"},
		"database_extra": map[string]any{"queue": primary + "_queue", "test": primary + "_test"},
	}
}

var serverFixture = []string{
	"app_development", "app_development_test", "app_development_test_0",
	"app_development_feat", "app_development_feat_queue", "app_development_feat_queue_0",
	"app_development_feat_test", "app_development_feat_test_0", "app_development_feat_test_3", "app_development_feat_test-1",
	"app_development_feat_test_x", "app_development_feat_test_10a",
	"app_development_live_test", "app_development_live_test_0",
}

func TestReleaseSingle_DropsTestDatabasesWithoutDropDB(t *testing.T) {
	releaseSafetyEnvironment(t)
	releaseRemoveWorktree = false
	server := &recordingTestServer{listed: serverFixture}
	useTestServer(t, server)

	feat, live := testDBWorktree(t), testDBWorktree(t)
	reg := registry.New("")
	for root, slug := range map[string]string{feat: "feat", live: "live"} {
		if err := reg.Allocate(testDBAllocation(root, slug)); err != nil {
			t.Fatal(err)
		}
	}
	if err := runReleaseSingle([]string{feat}); err != nil {
		t.Fatalf("release: %v", err)
	}
	want := []string{"app_development_feat_test", "app_development_feat_test-1", "app_development_feat_test_0", "app_development_feat_test_3"}
	if !slices.Equal(server.dropped, want) {
		t.Fatalf("dropped %v, want %v", server.dropped, want)
	}
	if slices.Contains(server.checked, true) {
		t.Fatal("CLI release must use the CLI connection, not the checked one")
	}
	if reg.Find(feat) != nil || reg.Find(live) == nil {
		t.Fatal("wrong allocation released")
	}
}

func TestReleaseSingle_TestDatabaseDropFailureDoesNotFailRelease(t *testing.T) {
	releaseSafetyEnvironment(t)
	releaseRemoveWorktree = false
	server := &recordingTestServer{listed: serverFixture, connected: map[string]bool{"app_development_feat_test": true}}
	useTestServer(t, server)

	feat := testDBWorktree(t)
	reg := registry.New("")
	if err := reg.Allocate(testDBAllocation(feat, "feat")); err != nil {
		t.Fatal(err)
	}
	if err := runReleaseSingle([]string{feat}); err != nil {
		t.Fatalf("a connected test database must not fail the release: %v", err)
	}
	if reg.Find(feat) != nil {
		t.Fatal("allocation not released")
	}
	if slices.Contains(server.dropped, "app_development_feat_test") {
		t.Fatal("connected database was dropped")
	}
}

func TestReleaseSingle_DryRunDropsNothing(t *testing.T) {
	releaseSafetyEnvironment(t)
	releaseRemoveWorktree, releaseDryRun = false, true
	server := &recordingTestServer{listed: serverFixture}
	useTestServer(t, server)

	feat := testDBWorktree(t)
	reg := registry.New("")
	if err := reg.Allocate(testDBAllocation(feat, "feat")); err != nil {
		t.Fatal(err)
	}
	if err := runReleaseSingle([]string{feat}); err != nil {
		t.Fatal(err)
	}
	if len(server.dropped) != 0 || reg.Find(feat) == nil {
		t.Fatalf("dry run changed something: dropped %v", server.dropped)
	}
}

func TestReleaseBatch_MainCheckoutKeepsItsTestDatabases(t *testing.T) {
	releaseSafetyEnvironment(t)
	releaseRemoveWorktree = false
	server := &recordingTestServer{listed: serverFixture}
	useTestServer(t, server)

	main := testDBWorktree(t)
	reg := registry.New("")
	entry := registry.Allocation{
		"worktree": main, "project": "app", "database_adapter": "postgresql", "main_worktree": true,
		"databases":      []any{"app_development", "app_development_test"},
		"database_extra": map[string]any{"test": "app_development_test"},
	}
	if err := reg.Allocate(entry); err != nil {
		t.Fatal(err)
	}
	allocs, err := reg.ReleasePreflight()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := releaseAndTeardown(reg, allocs, false, false, true); err != nil {
		t.Fatal(err)
	}
	if len(server.dropped) != 0 {
		t.Fatalf("main checkout's test databases dropped: %v", server.dropped)
	}
}

func TestPruneStaleAllocation_DropsTestDatabasesWithoutDropDB(t *testing.T) {
	releaseSafetyEnvironment(t)
	server := &recordingTestServer{listed: serverFixture}
	useTestServer(t, server)

	gone, live := testDBWorktree(t), testDBWorktree(t)
	reg := registry.New("")
	for root, slug := range map[string]string{gone: "feat", live: "live"} {
		if err := reg.Allocate(testDBAllocation(root, slug)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}
	oldForce, oldStale, oldMerged := pruneForce, pruneStale, pruneMerged
	pruneForce, pruneStale, pruneMerged = true, false, false
	t.Cleanup(func() { pruneForce, pruneStale, pruneMerged = oldForce, oldStale, oldMerged })
	if err := pruneCmd.RunE(pruneCmd, nil); err != nil {
		t.Fatal(err)
	}
	if reg.Find(gone) != nil {
		t.Fatal("stale allocation not pruned")
	}
	// The folder is gone; the live sibling's config names the server.
	want := []string{"app_development_feat_test", "app_development_feat_test-1", "app_development_feat_test_0", "app_development_feat_test_3"}
	if !slices.Equal(server.dropped, want) {
		t.Fatalf("dropped %v, want %v", server.dropped, want)
	}
}

func TestDropReleasedTestDatabases_UnknownServerReportsNames(t *testing.T) {
	previous := openTestDatabaseServer
	openTestDatabaseServer = format.OpenTestDatabaseServer
	t.Cleanup(func() { openTestDatabaseServer = previous })
	got := dropReleasedTestDatabases(testDBAllocation("/gone", "feat"), nil, nil, "", false)
	if len(got.Failed) != 1 || got.Failed[0].Database != "app_development_feat_test" {
		t.Fatalf("result %+v", got)
	}
}

func TestWriteTestDatabaseNote(t *testing.T) {
	var buf bytes.Buffer
	writeTestDatabaseNote(&buf, format.TestDatabaseDrop{Failed: []format.DropFailure{{Database: "a"}, {Database: "b"}}})
	if got := buf.String(); got != "gtl: release note: test_databases: 2 not dropped\n" {
		t.Fatalf("note %q", got)
	}
	buf.Reset()
	writeTestDatabaseNote(&buf, format.TestDatabaseDrop{Dropped: []string{"a"}})
	if buf.Len() != 0 {
		t.Fatalf("clean drop printed %q", buf.String())
	}
	if strings.Contains(buf.String(), "app_") {
		t.Fatal("note must not carry names")
	}
}

// The engine's checked release keeps its request, phases and JSON exactly;
// the test databases go after it completes, over the checked connection,
// and leftovers become one stderr note.
func TestPublicReleaseStart_DropsTestDatabasesAndNotesLeftovers(t *testing.T) {
	commandLifecycleEnvironment(t)
	root := commandLifecycleRoot(t)
	if err := os.WriteFile(filepath.Join(root, config.ProjectConfigFile), []byte(testDBConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	reg := registry.New("")
	entry := testDBAllocation(root, "feat")
	entry["project"] = "lifecycle_fixture"
	commandFreshEnrollment(t, reg, registry.TargetIdentity{Path: root, Directory: commandDirectoryIdentity(t, root)}, entry)
	alloc, err := reg.FindForRelease(root)
	if err != nil || alloc == nil {
		t.Fatalf("allocation: %v", err)
	}
	intent := registry.ReleaseRequest{
		OperationID:    "6b0f3e64-3c39-4c39-9a51-0d6c3c0f6d10",
		Target:         registry.TargetIdentity{Path: root, Directory: commandDirectoryIdentity(t, root)},
		Allocation:     registry.AllocationRef{Kind: "allocated", Generation: registry.GetString(alloc, "allocation_generation")},
		RuntimeBinding: &registry.RuntimeBinding{Kind: "never_started"}, HooksDigest: strings.Repeat("0", 64),
	}
	executor := &releaseExecutor{
		Registry: reg,
		Acquire: func(context.Context, []string) (*registry.LifecycleLocks, error) {
			return &registry.LifecycleLocks{}, nil
		},
		Preflight: func(context.Context, registry.ReleaseOperation) (registry.PhaseResult, string) {
			return registry.PhaseResult{State: "completed", Code: "ok"}, ""
		},
		RunPhase: func(context.Context, registry.ReleaseOperation, registry.ReleasePhase) registry.PhaseResult {
			return registry.PhaseResult{State: "completed", Code: "ok"}
		},
	}
	server := &recordingTestServer{listed: serverFixture, connected: map[string]bool{"app_development_feat_test_3": true}}
	useTestServer(t, server)
	factory := func(r *registry.Registry) (*releaseExecutor, error) { executor.Registry = r; return executor, nil }

	status, stderr, err := executePublicReleaseStderr(t, newReleaseStartCommand(reg.Path, factory), publicRequestJSON(t, intent))
	if err != nil || status.Outcome != "completed" {
		t.Fatalf("status %+v err %v", status, err)
	}
	if !slices.Equal(server.dropped, []string{"app_development_feat_test", "app_development_feat_test-1", "app_development_feat_test_0"}) {
		t.Fatalf("dropped %v", server.dropped)
	}
	if !slices.Equal(server.checked, []bool{true}) {
		t.Fatalf("checked release must open the checked connection: %v", server.checked)
	}
	if stderr != "gtl: release note: test_databases: 1 not dropped\n" {
		t.Fatalf("stderr %q", stderr)
	}
}

// Finding: releasing fix-flaky must not drop app_development_fix_flaky_test
// when that is the development database of living worktree fix-flaky-test
// (nor its copy-shaped siblings, such as fix-flaky-test-2's database).
func TestReleaseSingle_SkipsAnotherWorktreesDevDatabase(t *testing.T) {
	releaseSafetyEnvironment(t)
	releaseRemoveWorktree = false
	server := &recordingTestServer{listed: []string{"app_development_fix_flaky_test", "app_development_fix_flaky_test_2", "app_development_fix_flaky_test-1"}}
	useTestServer(t, server)
	useGit(t, "/fixture/app-main", worktree.Registered{ID: "fix-flaky-test", Path: "/fixture/fix-flaky-test"}, worktree.Registered{ID: "fix-flaky-test-2", Path: "/fixture/fix-flaky-test-2"})

	flaky := testDBWorktree(t)
	reg := registry.New("")
	if err := reg.Allocate(testDBAllocation(flaky, "fix_flaky")); err != nil {
		t.Fatal(err)
	}
	out := captureStderr(t, func() {
		if err := runReleaseSingle([]string{flaky}); err != nil {
			t.Fatal(err)
		}
	})
	if len(server.dropped) != 0 {
		t.Fatalf("dropped a living worktree's development database: %v", server.dropped)
	}
	if !strings.Contains(out, "app_development_fix_flaky_test was not dropped") {
		t.Fatalf("skip not reported: %q", out)
	}
}

// Finding: a test name that is not unique to the worktree (shared, the
// primary itself, or the main checkout's) is never dropped by release.
func TestReleaseSingle_RefusesSharedTestNames(t *testing.T) {
	for _, extra := range []string{`"{template}_test"`, `app_test`, `"{database}"`} {
		t.Run(extra, func(t *testing.T) {
			releaseSafetyEnvironment(t)
			releaseRemoveWorktree = false
			server := &recordingTestServer{listed: []string{"app_development", "app_development_test", "app_development_test_0", "app_test", "app_development_feat"}}
			useTestServer(t, server)
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			cfg := "project: app\ndatabase:\n  adapter: postgresql\n  template: app_development\n  extra:\n    test: " + extra + "\n"
			if err := os.WriteFile(filepath.Join(root, config.ProjectConfigFile), []byte(cfg), 0o600); err != nil {
				t.Fatal(err)
			}
			rendered := map[string]string{`"{template}_test"`: "app_development_test", `app_test`: "app_test", `"{database}"`: "app_development_feat"}[extra]
			entry := registry.Allocation{
				"worktree": root, "worktree_name": "feat", "project": "app", "database_adapter": "postgresql",
				"databases": []any{"app_development_feat", rendered}, "database_extra": map[string]any{"test": rendered},
			}
			reg := registry.New("")
			if err := reg.Allocate(entry); err != nil {
				t.Fatal(err)
			}
			if err := runReleaseSingle([]string{root}); err != nil {
				t.Fatal(err)
			}
			if len(server.dropped) != 0 {
				t.Fatalf("dropped a shared name: %v", server.dropped)
			}
		})
	}
}

func TestReleaseSingle_NoGitDropsNothing(t *testing.T) {
	releaseSafetyEnvironment(t)
	releaseRemoveWorktree = false
	server := &recordingTestServer{listed: serverFixture}
	useTestServer(t, server)
	releaseListWorktrees = func(string) ([]worktree.Registered, error) { return nil, errors.New("git broke") }
	feat := testDBWorktree(t)
	reg := registry.New("")
	if err := reg.Allocate(testDBAllocation(feat, "feat")); err != nil {
		t.Fatal(err)
	}
	if err := runReleaseSingle([]string{feat}); err != nil {
		t.Fatal(err)
	}
	if len(server.dropped) != 0 {
		t.Fatalf("dropped without knowing the project's worktrees: %v", server.dropped)
	}
}

// Finding (live, 0.63.0): release drops parallel_tests copies (<test><n>) of
// the worktree's own test database, but never one that is also a living
// worktree's own name: swift-ridge2's database is not swift-ridge's copy.
func TestReleaseSingle_ParallelTestsCopies(t *testing.T) {
	const cfg = "project: wildlife_platform\ndatabase:\n  adapter: postgresql\n  template: wildlife_platform_development\n  name: \"{template}_{worktree}\"\n  extra:\n    test: \"{project}_test_{worktree}\"\n"
	listed := []string{
		"wildlife_platform_test", "wildlife_platform_test2", "wildlife_platform_development_swift_ridge",
		"wildlife_platform_test_swift_ridge", "wildlife_platform_test_swift_ridge3", "wildlife_platform_test_swift_ridge4",
		"wildlife_platform_test_swift_ridge2", "wildlife_platform_test_swift_ridge1", "wildlife_platform_test_swift_ridge0",
	}
	for name, c := range map[string]struct {
		linked []worktree.Registered
		want   []string
	}{
		"swift-ridge2 lives": {
			linked: []worktree.Registered{{ID: "swift-ridge2", Path: "/fixture/swift-ridge2"}},
			want:   []string{"wildlife_platform_test_swift_ridge", "wildlife_platform_test_swift_ridge1", "wildlife_platform_test_swift_ridge3", "wildlife_platform_test_swift_ridge4"},
		},
		"alone": {
			want: []string{"wildlife_platform_test_swift_ridge", "wildlife_platform_test_swift_ridge1", "wildlife_platform_test_swift_ridge2", "wildlife_platform_test_swift_ridge3", "wildlife_platform_test_swift_ridge4"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			releaseSafetyEnvironment(t)
			releaseRemoveWorktree = false
			server := &recordingTestServer{listed: listed}
			useTestServer(t, server)
			useGit(t, "/fixture/wildlife_platform", c.linked...)
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, config.ProjectConfigFile), []byte(cfg), 0o600); err != nil {
				t.Fatal(err)
			}
			entry := registry.Allocation{
				"worktree": root, "worktree_name": "swift-ridge", "project": "wildlife_platform", "database_adapter": "postgresql",
				"database":       "wildlife_platform_development_swift_ridge",
				"databases":      []any{"wildlife_platform_development_swift_ridge", "wildlife_platform_test_swift_ridge"},
				"database_extra": map[string]any{"test": "wildlife_platform_test_swift_ridge"},
			}
			reg := registry.New("")
			if err := reg.Allocate(entry); err != nil {
				t.Fatal(err)
			}
			_ = captureStderr(t, func() {
				if err := runReleaseSingle([]string{root}); err != nil {
					t.Fatal(err)
				}
			})
			if !slices.Equal(server.dropped, c.want) {
				t.Fatalf("dropped %v, want %v", server.dropped, c.want)
			}
		})
	}
}
