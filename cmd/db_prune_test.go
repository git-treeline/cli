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

func orphanNames(scan orphanScan) []string {
	var out []string
	for _, o := range scan.Orphans {
		out = append(out, o.Name)
	}
	return out
}

func TestScanOrphanTestDatabases_PositiveIdentificationOnly(t *testing.T) {
	server := &fakeOrphanServer{listed: bonnieServer, sizes: map[string]int64{"bonnie_development_old_test": 1 << 20}}
	deps, allocs := orphanFixture(t, server, nil)
	scan := scanOrphanTestDatabases(deps, allocs, "")
	want := []string{"bonnie_development_old_test", "bonnie_development_old_test-5", "bonnie_development_old_test_0"}
	if got := orphanNames(scan); !slices.Equal(got, want) {
		t.Fatalf("orphans %v, want %v (unchecked %v)", got, want, scan.Unchecked)
	}
	if scan.Orphans[0].Project != "bonnie" || scan.Orphans[0].Size != 1<<20 {
		t.Fatalf("orphan %+v", scan.Orphans[0])
	}
}

func TestScanOrphanTestDatabases_FailsSafeWhenWorktreesUnknown(t *testing.T) {
	server := &fakeOrphanServer{listed: bonnieServer}
	deps, allocs := orphanFixture(t, server, errors.New("git broke"))
	scan := scanOrphanTestDatabases(deps, allocs, "")
	if len(scan.Orphans) != 0 || len(scan.Unchecked) != 1 || !strings.HasPrefix(scan.Unchecked[0], "bonnie: ") {
		t.Fatalf("scan %+v", scan)
	}

	// No worktree of the project on disk: nothing is listed either.
	deps, _ = orphanFixture(t, server, nil)
	gone := []registry.Allocation{{"worktree": "/nonexistent/x", "project": "bonnie"}}
	scan = scanOrphanTestDatabases(deps, gone, "")
	if len(scan.Orphans) != 0 || len(scan.Unchecked) != 1 {
		t.Fatalf("scan %+v", scan)
	}
}

func TestScanOrphanTestDatabases_ProjectFilter(t *testing.T) {
	server := &fakeOrphanServer{listed: bonnieServer}
	deps, allocs := orphanFixture(t, server, nil)
	if scan := scanOrphanTestDatabases(deps, allocs, "salt"); len(scan.Orphans) != 0 {
		t.Fatalf("filter leaked: %v", orphanNames(scan))
	}
}

func TestRunDBPrune_DryRunDropsNothing(t *testing.T) {
	server := &fakeOrphanServer{listed: bonnieServer}
	deps, allocs := orphanFixture(t, server, nil)
	var out, errOut bytes.Buffer
	if err := runDBPrune(&out, &errOut, scanOrphanTestDatabases(deps, allocs, ""), false, false, true, nil); err != nil {
		t.Fatal(err)
	}
	if len(server.dropped) != 0 || !strings.Contains(out.String(), "Total: 3 database(s)") || !strings.Contains(out.String(), "Dry run") {
		t.Fatalf("dropped %v, output %q", server.dropped, out.String())
	}
}

func TestRunDBPrune_ApplyWithoutTerminalRefusesUnlessYes(t *testing.T) {
	server := &fakeOrphanServer{listed: bonnieServer}
	deps, allocs := orphanFixture(t, server, nil)
	scan := scanOrphanTestDatabases(deps, allocs, "")
	var out, errOut bytes.Buffer
	if err := runDBPrune(&out, &errOut, scan, true, false, false, nil); err == nil || len(server.dropped) != 0 {
		t.Fatalf("no-TTY apply without --yes: err %v, dropped %v", err, server.dropped)
	}
	if err := runDBPrune(&out, &errOut, scan, true, true, false, nil); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(server.dropped, orphanNames(scan)) {
		t.Fatalf("dropped %v, want exactly the listed set %v", server.dropped, orphanNames(scan))
	}
}

func TestRunDBPrune_ApplyAsksAndSkipsConnected(t *testing.T) {
	server := &fakeOrphanServer{listed: bonnieServer, connected: map[string]bool{"bonnie_development_old_test": true}}
	deps, allocs := orphanFixture(t, server, nil)
	scan := scanOrphanTestDatabases(deps, allocs, "")
	var out, errOut bytes.Buffer
	if err := runDBPrune(&out, &errOut, scan, true, false, true, strings.NewReader("n\n")); err != nil || len(server.dropped) != 0 {
		t.Fatalf("declined prompt: err %v, dropped %v", err, server.dropped)
	}
	err := runDBPrune(&out, &errOut, scan, true, false, true, strings.NewReader("y\n"))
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
		doctorTestDatabases(orphanScan{Orphans: []orphanDatabase{{Name: "a_x_test", Size: 2048}}})
	})
	if !strings.Contains(out, "1 (2.0 KB)") || !strings.Contains(out, "gtl db prune") {
		t.Fatalf("doctor output %q", out)
	}
}
