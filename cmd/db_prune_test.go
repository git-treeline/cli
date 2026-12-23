package cmd

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/git-treeline/cli/internal/config"
	"github.com/git-treeline/cli/internal/database"
	"github.com/git-treeline/cli/internal/registry"
	"github.com/git-treeline/cli/internal/worktree"
)

type fakeOrphanServer struct {
	listed    []string
	listErr   error
	sizes     map[string]int64
	connected map[string]bool
	dropped   []string
}

func (s *fakeOrphanServer) ListDatabases() ([]string, error)         { return s.listed, s.listErr }
func (s *fakeOrphanServer) DatabaseSizes() (map[string]int64, error) { return s.sizes, nil }
func (s *fakeOrphanServer) DropIdle(name string) error {
	if s.connected[name] {
		return database.ErrDatabaseInUse
	}
	s.dropped = append(s.dropped, name)
	return nil
}

const bonnieYML = "project: bonnie\ndatabase:\n  adapter: postgresql\n  template: bonnie_development\n  name: \"{template}_{worktree}\"\n  extra:\n    test: \"{database}_test\"\n"

// orphanFixture is a main checkout "bonnie-rails" with one live worktree
// "live" (allocated) and one git worktree "unallocated" with no allocation.
func orphanFixture(t *testing.T, server *fakeOrphanServer, listErr error) (orphanDeps, []registry.Allocation) {
	t.Helper()
	parent := t.TempDir()
	main := filepath.Join(parent, "bonnie-rails")
	live := filepath.Join(parent, "live")
	for _, dir := range []string{main, live} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, config.ProjectConfigFile), []byte(bonnieYML), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	deps := orphanDeps{
		detectMainRepo: func(string) string { return main },
		listWorktrees: func(dir string) ([]worktree.Registered, error) {
			if dir != main {
				t.Fatalf("worktrees listed for %s", dir)
			}
			return []worktree.Registered{{ID: "live", Path: live}, {ID: "unallocated", Path: filepath.Join(parent, "unallocated")}}, listErr
		},
		openServer: func([]string) (orphanServer, error) { return server, nil },
	}
	allocs := []registry.Allocation{
		{"worktree": main, "project": "bonnie", "main_worktree": true, "databases": []any{"bonnie_development", "bonnie_development_test"}},
		{"worktree": live, "worktree_name": "live", "project": "bonnie", "databases": []any{"bonnie_development_live", "bonnie_development_live_test"}},
		// Allocated, folder gone: still owned until gtl prune retires it.
		{"worktree": filepath.Join(parent, "gone_alloc"), "worktree_name": "gone_alloc", "project": "bonnie"},
	}
	return deps, allocs
}

var bonnieServer = []string{
	"postgres", "bonnie_development", "bonnie_test", "bonnie_test_0", "bonnie_development_test", "bonnie_development_test_3",
	"bonnie_development_bonnie_rails_test",
	"bonnie_development_live", "bonnie_development_live_test", "bonnie_development_live_test_2",
	"bonnie_development_unallocated_test",
	"bonnie_development_gone_alloc_test_1",
	"bonnie_development_old_test", "bonnie_development_old_test_0", "bonnie_development_old_test-5",
	"bonnie_development_old", "bonnie_development_old_test_x", "handmade_test", "salt_development_old_test",
}

func mustScan(t *testing.T, deps orphanDeps, allocs []registry.Allocation, only string) orphanScan {
	t.Helper()
	scan, err := scanOrphanTestDatabases(deps, allocs, only)
	if err != nil {
		t.Fatal(err)
	}
	return scan
}

func names(dbs []orphanDatabase) []string {
	var out []string
	for _, o := range dbs {
		out = append(out, o.Name)
	}
	return out
}

func TestScanOrphanTestDatabases_PositiveIdentificationOnly(t *testing.T) {
	server := &fakeOrphanServer{listed: bonnieServer, sizes: map[string]int64{"bonnie_development_old_test": 1 << 20}}
	deps, allocs := orphanFixture(t, server, nil)
	scan := mustScan(t, deps, allocs, "")
	// Under {template}_{worktree} + {database}_test every leftover test name
	// also reads as a gone worktree's development database: ambiguous.
	want := []string{"bonnie_development_old_test", "bonnie_development_old_test-5", "bonnie_development_old_test_0"}
	if got := names(scan.Ambiguous); !slices.Equal(got, want) || len(scan.Orphans) != 0 {
		t.Fatalf("ambiguous %v orphans %v, want ambiguous %v (unchecked %v)", got, names(scan.Orphans), want, scan.Unchecked)
	}
	if scan.Ambiguous[0].Project != "bonnie" || scan.Ambiguous[0].Size != 1<<20 || scan.Checked != 1 {
		t.Fatalf("scan %+v", scan)
	}
}

// Finding: a living worktree's development database (fix-flaky-test) must
// not be listed as the test database of a gone one (fix-flaky).
func TestScanOrphanTestDatabases_NeverListsALivingWorktreesDevDatabase(t *testing.T) {
	server := &fakeOrphanServer{listed: []string{"bonnie_development_fix_flaky_test", "bonnie_development_fix_flaky_test_2", "bonnie_development_fix_flaky_test_2_test"}}
	deps, allocs := orphanFixture(t, server, nil)
	parent := filepath.Dir(registry.GetString(allocs[0], "worktree"))
	inner := deps.listWorktrees
	deps.listWorktrees = func(dir string) ([]worktree.Registered, error) {
		r, err := inner(dir)
		return append(r, worktree.Registered{ID: "fix-flaky-test", Path: filepath.Join(parent, "fix-flaky-test")}), err
	}
	allocs = append(allocs, registry.Allocation{"worktree": filepath.Join(parent, "fix-flaky-test-2"), "worktree_name": "fix-flaky-test-2", "project": "bonnie"})
	scan := mustScan(t, deps, allocs, "")
	if len(scan.Orphans)+len(scan.Ambiguous) != 0 {
		t.Fatalf("listed living databases: %v %v", names(scan.Orphans), names(scan.Ambiguous))
	}
}

func TestScanOrphanTestDatabases_UnambiguousSchemeListsOrphans(t *testing.T) {
	server := &fakeOrphanServer{listed: []string{"test_gone", "test_gone_1", "test_live", "bonnie_development_gone"}}
	deps, allocs := orphanFixture(t, server, nil)
	cfg := "project: bonnie\ndatabase:\n  adapter: postgresql\n  template: bonnie_development\n  name: \"{template}_{worktree}\"\n  extra:\n    test: \"test_{worktree}\"\n"
	for _, a := range allocs[:2] {
		if err := os.WriteFile(filepath.Join(registry.GetString(a, "worktree"), config.ProjectConfigFile), []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	scan := mustScan(t, deps, allocs, "")
	if got := names(scan.Orphans); !slices.Equal(got, []string{"test_gone", "test_gone_1"}) || len(scan.Ambiguous) != 0 {
		t.Fatalf("orphans %v ambiguous %v", got, names(scan.Ambiguous))
	}
}

func TestScanOrphanTestDatabases_FailsSafeWhenWorktreesUnknown(t *testing.T) {
	server := &fakeOrphanServer{listed: bonnieServer}
	deps, allocs := orphanFixture(t, server, errors.New("git broke"))
	scan := mustScan(t, deps, allocs, "")
	if len(scan.Orphans)+len(scan.Ambiguous) != 0 || len(scan.Unchecked) != 1 || !strings.HasPrefix(scan.Unchecked[0], "bonnie: ") {
		t.Fatalf("scan %+v", scan)
	}

	// No worktree of the project on disk: nothing is listed either.
	deps, _ = orphanFixture(t, server, nil)
	gone := []registry.Allocation{{"worktree": "/nonexistent/x", "project": "bonnie"}}
	scan = mustScan(t, deps, gone, "")
	if len(scan.Orphans)+len(scan.Ambiguous) != 0 || len(scan.Unchecked) != 1 {
		t.Fatalf("scan %+v", scan)
	}
}

// Finding: a project that could not be checked vetoes its databases on the
// shared server, even when another project's scheme reads them.
func TestScanOrphanTestDatabases_UncheckedProjectVetoes(t *testing.T) {
	server := &fakeOrphanServer{listed: []string{"bonnie_development_old_test", "bonnie_development_other_x_test"}}
	deps, allocs := orphanFixture(t, server, nil)
	otherMain := filepath.Join(t.TempDir(), "other")
	if err := os.MkdirAll(otherMain, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(otherMain, config.ProjectConfigFile), []byte("project: other\ndatabase:\n  adapter: postgresql\n  template: bonnie_development_other\n  extra:\n    test: \"{database}_test\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bonnieMain := registry.GetString(allocs[0], "worktree")
	inner := deps.listWorktrees
	deps.detectMainRepo = func(dir string) string {
		if dir == otherMain {
			return otherMain
		}
		return bonnieMain
	}
	deps.listWorktrees = func(dir string) ([]worktree.Registered, error) {
		if dir == otherMain {
			return nil, errors.New("git broke")
		}
		return inner(dir)
	}
	allocs = append(allocs, registry.Allocation{"worktree": otherMain, "project": "other", "main_worktree": true})
	scan := mustScan(t, deps, allocs, "")
	if got := names(scan.Ambiguous); !slices.Equal(got, []string{"bonnie_development_old_test"}) {
		t.Fatalf("listed %v: the unchecked project's database was not vetoed", got)
	}
}

func TestScanOrphanTestDatabases_ProjectFilter(t *testing.T) {
	server := &fakeOrphanServer{listed: bonnieServer}
	deps, allocs := orphanFixture(t, server, nil)
	if _, err := scanOrphanTestDatabases(deps, allocs, "salt"); !errors.Is(err, errUnknownProject) {
		t.Fatalf("unknown project: err %v", err)
	}
	if scan := mustScan(t, deps, allocs, "bonnie"); len(scan.Ambiguous) != 3 {
		t.Fatalf("filter: %v", names(scan.Ambiguous))
	}
}

func TestRunDBPrune_DryRunDropsNothing(t *testing.T) {
	server := &fakeOrphanServer{listed: bonnieServer}
	deps, allocs := orphanFixture(t, server, nil)
	var out, errOut bytes.Buffer
	if err := runDBPrune(&out, &errOut, mustScan(t, deps, allocs, ""), dbPruneOptions{tty: true}); err != nil {
		t.Fatal(err)
	}
	if len(server.dropped) != 0 || !strings.Contains(out.String(), "Ambiguous (also reads as a development database") || !strings.Contains(out.String(), "Dry run") {
		t.Fatalf("dropped %v, output %q", server.dropped, out.String())
	}
}

func TestRunDBPrune_AmbiguousNeedsExplicitFlag(t *testing.T) {
	server := &fakeOrphanServer{listed: bonnieServer}
	deps, allocs := orphanFixture(t, server, nil)
	scan := mustScan(t, deps, allocs, "")
	var out, errOut bytes.Buffer
	if err := runDBPrune(&out, &errOut, scan, dbPruneOptions{apply: true, yes: true}); err != nil || len(server.dropped) != 0 {
		t.Fatalf("ambiguous dropped without the flag: err %v, dropped %v", err, server.dropped)
	}
	if err := runDBPrune(&out, &errOut, scan, dbPruneOptions{apply: true, yes: true, ambiguous: true}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(server.dropped, names(scan.Ambiguous)) {
		t.Fatalf("dropped %v, want %v", server.dropped, names(scan.Ambiguous))
	}
}

func TestRunDBPrune_ApplyWithoutTerminalRefusesUnlessYes(t *testing.T) {
	server := &fakeOrphanServer{listed: bonnieServer}
	deps, allocs := orphanFixture(t, server, nil)
	scan := mustScan(t, deps, allocs, "")
	var out, errOut bytes.Buffer
	if err := runDBPrune(&out, &errOut, scan, dbPruneOptions{apply: true, ambiguous: true}); err == nil || len(server.dropped) != 0 {
		t.Fatalf("no-TTY apply without --yes: err %v, dropped %v", err, server.dropped)
	}
}

func TestRunDBPrune_ApplyAsksAndSkipsConnected(t *testing.T) {
	server := &fakeOrphanServer{listed: bonnieServer, connected: map[string]bool{"bonnie_development_old_test": true}}
	deps, allocs := orphanFixture(t, server, nil)
	scan := mustScan(t, deps, allocs, "")
	var out, errOut bytes.Buffer
	if err := runDBPrune(&out, &errOut, scan, dbPruneOptions{apply: true, ambiguous: true, tty: true, answer: strings.NewReader("n\n")}); err != nil || len(server.dropped) != 0 {
		t.Fatalf("declined prompt: err %v, dropped %v", err, server.dropped)
	}
	err := runDBPrune(&out, &errOut, scan, dbPruneOptions{apply: true, ambiguous: true, tty: true, answer: strings.NewReader("y\n")})
	if err == nil || !strings.Contains(errOut.String(), "Skipped bonnie_development_old_test: it has open connections") {
		t.Fatalf("err %v, stderr %q", err, errOut.String())
	}
	if !slices.Equal(server.dropped, []string{"bonnie_development_old_test-5", "bonnie_development_old_test_0"}) {
		t.Fatalf("dropped %v", server.dropped)
	}
}

func TestHumanBytes(t *testing.T) {
	for n, want := range map[int64]string{0: "0 B", 1023: "1023 B", 1536: "1.5 KB", 7 << 30: "7.0 GB"} {
		if got := humanBytes(n); got != want {
			t.Errorf("humanBytes(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestDoctorTestDatabases_PointsAtPrune(t *testing.T) {
	out := captureStdout(t, func() {
		doctorTestDatabases(orphanScan{Checked: 1, Orphans: []orphanDatabase{{Name: "a_x_test", Size: 2048}}})
	})
	if !strings.Contains(out, "1 (2.0 KB)") || !strings.Contains(out, "gtl db prune") {
		t.Fatalf("doctor output %q", out)
	}
}

func TestDoctorTestDatabases_QuietWhenNothingAnswered(t *testing.T) {
	out := captureStdout(t, func() { doctorTestDatabases(orphanScan{Unchecked: []string{"x: server down"}}) })
	if out != "" {
		t.Fatalf("doctor printed %q", out)
	}
}

const wildlifeYML = "project: wildlife_platform\ndatabase:\n  adapter: postgresql\n  template: wildlife_platform_development\n  name: \"{template}_{worktree}\"\n  extra:\n    test: \"{project}_test_{worktree}\"\n"

// Finding (live, 0.63.0): the parallel_tests gem names worker copies
// <test><n> with no separator. Prune listed twelve copies of living
// worktrees' test databases as orphans of unowned slugs like trunk_develop2.
func TestScanOrphanTestDatabases_ParallelTestsCopiesOfLiveWorktrees(t *testing.T) {
	parent := t.TempDir()
	main := filepath.Join(parent, "wildlife_platform")
	if err := os.MkdirAll(main, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(main, config.ProjectConfigFile), []byte(wildlifeYML), 0o600); err != nil {
		t.Fatal(err)
	}
	var registered []worktree.Registered
	for _, name := range []string{"trunk-develop", "lush-orchard-8f94", "swift-ridge", "swift-ridge2"} {
		registered = append(registered, worktree.Registered{ID: name, Path: filepath.Join(parent, name)})
	}
	var listed []string
	for _, slug := range []string{"trunk_develop", "lush_orchard_8f94", "swift_ridge", "swift_ridge2", "old_thing"} {
		listed = append(listed, "wildlife_platform_test_"+slug)
		if slug != "old_thing" {
			for _, n := range []string{"2", "3", "4"} {
				listed = append(listed, "wildlife_platform_test_"+slug+n)
			}
		}
	}
	listed = append(listed, "wildlife_platform_test_old_thing2", "wildlife_platform_test", "wildlife_platform_test2", "wildlife_platform_test3", "wildlife_platform_test4", "wildlife_platform_development")
	server := &fakeOrphanServer{listed: listed}
	deps := orphanDeps{
		detectMainRepo: func(string) string { return main },
		listWorktrees:  func(string) ([]worktree.Registered, error) { return registered, nil },
		openServer:     func([]string) (orphanServer, error) { return server, nil },
	}
	allocs := []registry.Allocation{{"worktree": main, "project": "wildlife_platform", "main_worktree": true}}
	scan := mustScan(t, deps, allocs, "")
	want := []string{"wildlife_platform_test_old_thing", "wildlife_platform_test_old_thing2"}
	if got := names(scan.Orphans); !slices.Equal(got, want) || len(scan.Ambiguous) != 0 {
		t.Fatalf("orphans %v ambiguous %v, want orphans %v (unchecked %v)", got, names(scan.Ambiguous), want, scan.Unchecked)
	}
}
