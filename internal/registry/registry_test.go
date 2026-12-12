package registry

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/git-treeline/cli/internal/platform"
)

func newTestRegistry(t *testing.T) *Registry {
	t.Helper()
	dir := t.TempDir()
	return New(filepath.Join(dir, "registry.json"))
}

func TestRegistry_UpdateBranches(t *testing.T) {
	reg := newTestRegistry(t)
	for _, e := range []Allocation{
		{"project": "a", "worktree": "/tmp/wt/one", "branch": "old-one"},
		{"project": "a", "worktree": "/tmp/wt/two", "branch": "old-two"},
		{"project": "b", "worktree": "/tmp/wt/three", "branch": "keep"},
	} {
		if err := reg.Allocate(e); err != nil {
			t.Fatal(err)
		}
	}

	err := reg.UpdateBranches(map[string]string{
		"/tmp/wt/one":  "new-one",
		"/tmp/wt/two":  "new-two",
		"/tmp/wt/gone": "ignored",
	})
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]string{
		"/tmp/wt/one":   "new-one",
		"/tmp/wt/two":   "new-two",
		"/tmp/wt/three": "keep",
	}
	for wt, branch := range want {
		if got := GetString(reg.Find(wt), "branch"); got != branch {
			t.Errorf("%s: branch = %q, want %q", wt, got, branch)
		}
	}

	if err := reg.UpdateBranches(nil); err != nil {
		t.Fatalf("empty changes: %v", err)
	}
}

func TestRegistry_AllocateAndFind(t *testing.T) {
	reg := newTestRegistry(t)

	entry := Allocation{
		"project":       "salt",
		"worktree":      "/tmp/wt/branch-a",
		"worktree_name": "branch-a",
		"port":          float64(3010),
		"ports":         []any{float64(3010), float64(3011)},
		"database":      "salt_development_branch_a",
	}

	if err := reg.Allocate(entry); err != nil {
		t.Fatal(err)
	}

	found := reg.Find("/tmp/wt/branch-a")
	if found == nil {
		t.Fatal("expected allocation, got nil")
	}
	if found["worktree_name"] != "branch-a" {
		t.Errorf("expected branch-a, got %v", found["worktree_name"])
	}
}

func TestRegistry_UsedPorts_MultiPort(t *testing.T) {
	reg := newTestRegistry(t)
	_ = reg.Allocate(Allocation{
		"project":  "a",
		"worktree": "/wt/a",
		"ports":    []any{float64(3010), float64(3011)},
	})
	_ = reg.Allocate(Allocation{
		"project":  "b",
		"worktree": "/wt/b",
		"port":     float64(3020),
	})

	ports := reg.UsedPorts()
	if len(ports) != 3 {
		t.Errorf("expected 3 ports, got %d: %v", len(ports), ports)
	}
}

func TestRegistry_UsedPorts_BackwardCompat(t *testing.T) {
	reg := newTestRegistry(t)
	_ = reg.Allocate(Allocation{
		"project":  "old",
		"worktree": "/wt/old",
		"port":     float64(3010),
	})

	ports := reg.UsedPorts()
	if len(ports) != 1 || ports[0] != 3010 {
		t.Errorf("expected [3010], got %v", ports)
	}
}

func TestRegistry_Release(t *testing.T) {
	reg := newTestRegistry(t)
	_ = reg.Allocate(Allocation{"worktree": "/wt/x"})
	_ = reg.Allocate(Allocation{"worktree": "/wt/y"})

	removed, _ := reg.Release("/wt/x")
	if !removed {
		t.Error("expected removal")
	}
	if found := reg.Find("/wt/x"); found != nil {
		t.Error("expected nil after release")
	}
	if found := reg.Find("/wt/y"); found == nil {
		t.Error("expected /wt/y to still exist")
	}
}

func TestRegistry_Prune(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "worktree-a")
	_ = os.MkdirAll(existing, 0o755)

	reg := newTestRegistry(t)
	_ = reg.Allocate(Allocation{"worktree": existing})
	_ = reg.Allocate(Allocation{"worktree": "/does/not/exist"})

	count, _, _ := reg.Prune()
	if count != 1 {
		t.Errorf("expected 1 pruned, got %d", count)
	}

	if len(reg.Allocations()) != 1 {
		t.Errorf("expected 1 remaining, got %d", len(reg.Allocations()))
	}
}

func TestRegistry_AllocateReplaces(t *testing.T) {
	reg := newTestRegistry(t)
	_ = reg.Allocate(Allocation{"worktree": "/wt/a", "port": float64(3010)})
	_ = reg.Allocate(Allocation{"worktree": "/wt/a", "port": float64(3020)})

	allocs := reg.Allocations()
	if len(allocs) != 1 {
		t.Errorf("expected 1 allocation after re-allocate, got %d", len(allocs))
	}
	if allocs[0]["port"] != float64(3020) {
		t.Errorf("expected updated port 3020, got %v", allocs[0]["port"])
	}
}

func TestRegistry_PruneStale_RemovesMissingDirs(t *testing.T) {
	reg := newTestRegistry(t)
	_ = reg.Allocate(Allocation{"worktree": "/does/not/exist/at/all"})

	count, _, err := reg.PruneStale()
	if err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Errorf("expected 1 pruned, got %d", count)
	}
}

func TestRegistry_FindMergedAllocations(t *testing.T) {
	reg := newTestRegistry(t)
	_ = reg.Allocate(Allocation{"worktree": "/wt/a", "worktree_name": "dir-a", "project": "p1"})
	_ = reg.Allocate(Allocation{"worktree": "/wt/b", "worktree_name": "dir-b", "project": "p1"})
	_ = reg.Allocate(Allocation{"worktree": "/wt/c", "worktree_name": "dir-c", "project": "p1"})

	wtBranches := map[string]string{
		"/wt/a": "feature-a",
		"/wt/b": "feature-b",
		"/wt/c": "feature-c",
	}

	merged := reg.FindMergedAllocations([]string{"feature-a", "feature-c"}, wtBranches)
	if len(merged) != 2 {
		t.Fatalf("expected 2 merged allocations, got %d", len(merged))
	}

	paths := map[string]bool{}
	for _, a := range merged {
		paths[GetString(a, "worktree")] = true
	}
	if !paths["/wt/a"] || !paths["/wt/c"] {
		t.Errorf("expected /wt/a and /wt/c, got %v", paths)
	}
}

func TestRegistry_FindMergedAllocations_NoneMatch(t *testing.T) {
	reg := newTestRegistry(t)
	_ = reg.Allocate(Allocation{"worktree": "/wt/a", "worktree_name": "dir-a"})

	wtBranches := map[string]string{"/wt/a": "feature-a"}
	merged := reg.FindMergedAllocations([]string{"other-branch"}, wtBranches)
	if len(merged) != 0 {
		t.Errorf("expected 0 matches, got %d", len(merged))
	}
}

func TestRegistry_ReleaseMany(t *testing.T) {
	reg := newTestRegistry(t)
	_ = reg.Allocate(Allocation{"worktree": "/wt/a", "worktree_name": "a"})
	_ = reg.Allocate(Allocation{"worktree": "/wt/b", "worktree_name": "b"})
	_ = reg.Allocate(Allocation{"worktree": "/wt/c", "worktree_name": "c"})

	count, err := reg.ReleaseMany([]string{"/wt/a", "/wt/c"})
	if err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Errorf("expected 2 released, got %d", count)
	}

	allocs := reg.Allocations()
	if len(allocs) != 1 {
		t.Fatalf("expected 1 remaining, got %d", len(allocs))
	}
	if GetString(allocs[0], "worktree_name") != "b" {
		t.Errorf("expected 'b' remaining, got %v", allocs[0]["worktree_name"])
	}
}

func TestRegistry_UpdateField(t *testing.T) {
	reg := newTestRegistry(t)
	_ = reg.Allocate(Allocation{"worktree": "/wt/a", "branch": "old-branch"})

	if err := reg.UpdateField("/wt/a", "branch", "new-branch"); err != nil {
		t.Fatal(err)
	}

	found := reg.Find("/wt/a")
	if found == nil {
		t.Fatal("expected allocation")
	}
	if GetString(found, "branch") != "new-branch" {
		t.Errorf("expected new-branch, got %v", found["branch"])
	}
}

func TestRegistry_UpdateField_NoMatch(t *testing.T) {
	reg := newTestRegistry(t)
	_ = reg.Allocate(Allocation{"worktree": "/wt/a", "branch": "main"})

	if err := reg.UpdateField("/wt/nonexistent", "branch", "other"); err != nil {
		t.Fatal(err)
	}

	found := reg.Find("/wt/a")
	if GetString(found, "branch") != "main" {
		t.Errorf("expected main unchanged, got %v", found["branch"])
	}
}

func TestRegistry_FindByProject_Match(t *testing.T) {
	reg := newTestRegistry(t)
	_ = reg.Allocate(Allocation{"worktree": "/wt/a", "project": "myapp"})
	_ = reg.Allocate(Allocation{"worktree": "/wt/b", "project": "other"})
	_ = reg.Allocate(Allocation{"worktree": "/wt/c", "project": "myapp"})

	found := reg.FindByProject("myapp")
	if len(found) != 2 {
		t.Fatalf("expected 2 matches, got %d", len(found))
	}
}

func TestRegistry_FindByProject_NoMatch(t *testing.T) {
	reg := newTestRegistry(t)
	_ = reg.Allocate(Allocation{"worktree": "/wt/a", "project": "other"})

	found := reg.FindByProject("myapp")
	if len(found) != 0 {
		t.Errorf("expected 0 matches, got %d", len(found))
	}
}

func TestRegistry_FindByProject_Empty(t *testing.T) {
	reg := newTestRegistry(t)
	found := reg.FindByProject("anything")
	if len(found) != 0 {
		t.Errorf("expected 0 matches for empty registry, got %d", len(found))
	}
}

func TestFindProjectBranch(t *testing.T) {
	dir := t.TempDir()
	regPath := filepath.Join(dir, "registry.json")
	reg := New(regPath)

	_ = reg.Allocate(Allocation{
		"project": "api", "worktree": "/tmp/api-main", "branch": "main", "port": float64(3000), "ports": []any{float64(3000)},
	})
	_ = reg.Allocate(Allocation{
		"project": "api", "worktree": "/tmp/api-feat", "branch": "feature-x", "port": float64(3010), "ports": []any{float64(3010)},
	})

	found := reg.FindProjectBranch("api", "feature-x")
	if found == nil {
		t.Fatal("expected to find api/feature-x")
	}
	// Allocate stores the canonical (symlink-resolved) form, e.g. macOS
	// resolves /tmp to /private/tmp even though "api-feat" itself never
	// exists on disk — resolvePath walks up to the existing /tmp ancestor.
	if want := resolvePath("/tmp/api-feat"); GetString(found, "worktree") != want {
		t.Errorf("wrong worktree: got %s, want %s", GetString(found, "worktree"), want)
	}

	notFound := reg.FindProjectBranch("api", "no-such-branch")
	if notFound != nil {
		t.Error("expected nil for non-existent branch")
	}
}

func TestLinks(t *testing.T) {
	dir := t.TempDir()
	regPath := filepath.Join(dir, "registry.json")
	reg := New(regPath)

	wt := filepath.Join(dir, "my-wt")
	_ = os.MkdirAll(wt, 0o755)
	_ = reg.Allocate(Allocation{
		"project": "frontend", "worktree": wt, "branch": "main", "port": float64(3000), "ports": []any{float64(3000)},
	})

	if err := reg.SetLink(wt, "api", "feature-payments"); err != nil {
		t.Fatalf("SetLink: %v", err)
	}

	links := reg.GetLinks(wt)
	if links["api"] != "feature-payments" {
		t.Errorf("expected api -> feature-payments, got %v", links)
	}

	if err := reg.SetLink(wt, "api", "develop"); err != nil {
		t.Fatalf("SetLink override: %v", err)
	}
	links = reg.GetLinks(wt)
	if links["api"] != "develop" {
		t.Errorf("expected api -> develop, got %v", links)
	}

	if err := reg.RemoveLink(wt, "api"); err != nil {
		t.Fatalf("RemoveLink: %v", err)
	}
	links = reg.GetLinks(wt)
	if len(links) != 0 {
		t.Errorf("expected empty links, got %v", links)
	}
}

func TestRegistry_UsedRedisDbs(t *testing.T) {
	reg := newTestRegistry(t)
	_ = reg.Allocate(Allocation{"worktree": "/wt/a", "redis_db": float64(1)})
	_ = reg.Allocate(Allocation{"worktree": "/wt/b", "redis_db": float64(3)})
	_ = reg.Allocate(Allocation{"worktree": "/wt/c"})

	dbs := reg.UsedRedisDbs()
	if len(dbs) != 2 {
		t.Fatalf("expected 2 redis dbs, got %d: %v", len(dbs), dbs)
	}
	found := map[int]bool{}
	for _, d := range dbs {
		found[d] = true
	}
	if !found[1] || !found[3] {
		t.Errorf("expected dbs 1 and 3, got %v", dbs)
	}
}

func TestRegistry_UsedRedisDbs_Empty(t *testing.T) {
	reg := newTestRegistry(t)
	_ = reg.Allocate(Allocation{"worktree": "/wt/a"})

	dbs := reg.UsedRedisDbs()
	if len(dbs) != 0 {
		t.Errorf("expected 0 redis dbs, got %v", dbs)
	}
}

func TestRegistry_UsedRedisDbs_SkipsNonFloat(t *testing.T) {
	reg := newTestRegistry(t)
	_ = reg.Allocate(Allocation{"worktree": "/wt/a", "redis_db": "not-a-number"})
	_ = reg.Allocate(Allocation{"worktree": "/wt/b", "redis_db": float64(2)})

	dbs := reg.UsedRedisDbs()
	if len(dbs) != 1 || dbs[0] != 2 {
		t.Errorf("expected [2], got %v", dbs)
	}
}

func TestRegistry_Prune_AllStale(t *testing.T) {
	reg := newTestRegistry(t)
	_ = reg.Allocate(Allocation{"worktree": "/no/such/dir/a", "project": "p"})
	_ = reg.Allocate(Allocation{"worktree": "/no/such/dir/b", "project": "p"})
	_ = reg.Allocate(Allocation{"worktree": "/no/such/dir/c", "project": "p"})

	count, _, err := reg.Prune()
	if err != nil {
		t.Fatal(err)
	}
	if count != 3 {
		t.Errorf("expected 3 pruned, got %d", count)
	}
	if len(reg.Allocations()) != 0 {
		t.Errorf("expected 0 remaining, got %d", len(reg.Allocations()))
	}
}

func TestRegistry_Prune_NoneStale(t *testing.T) {
	dir := t.TempDir()
	wt1 := filepath.Join(dir, "a")
	wt2 := filepath.Join(dir, "b")
	_ = os.MkdirAll(wt1, 0o755)
	_ = os.MkdirAll(wt2, 0o755)

	reg := newTestRegistry(t)
	_ = reg.Allocate(Allocation{"worktree": wt1})
	_ = reg.Allocate(Allocation{"worktree": wt2})

	count, _, err := reg.Prune()
	if err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Errorf("expected 0 pruned, got %d", count)
	}
	if len(reg.Allocations()) != 2 {
		t.Errorf("expected 2 remaining, got %d", len(reg.Allocations()))
	}
}

// A worktree that exists but cannot be read (a permission error) is not gone,
// so neither prune may drop its allocation.
func TestRegistry_Prune_KeepsWorktreeWhenStatFailsForOtherReasons(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	for name, prune := range map[string]func(*Registry) (int, []ReservedAllocation, error){
		"Prune":      (*Registry).Prune,
		"PruneStale": (*Registry).PruneStale,
	} {
		t.Run(name, func(t *testing.T) {
			parent := filepath.Join(t.TempDir(), "unreadable")
			wt := filepath.Join(parent, "live-wt")
			if err := os.MkdirAll(filepath.Join(wt, ".git"), 0o755); err != nil {
				t.Fatal(err)
			}
			reg := newTestRegistry(t)
			if err := reg.Allocate(Allocation{"worktree": wt, "project": "myapp", "database": "myapp_live"}); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(parent, 0o000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(parent, 0o755) })

			count, _, err := prune(reg)
			if err != nil {
				t.Fatal(err)
			}
			if count != 0 || len(reg.Allocations()) != 1 {
				t.Fatalf("pruned=%d remaining=%d, want 0 and 1", count, len(reg.Allocations()))
			}
		})
	}
}

func TestRegistry_Prune_MixedWithMetadata(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "live-wt")
	_ = os.MkdirAll(existing, 0o755)

	reg := newTestRegistry(t)
	_ = reg.Allocate(Allocation{"worktree": existing, "project": "myapp", "port": float64(3000), "database": "myapp_dev"})
	_ = reg.Allocate(Allocation{"worktree": "/gone/stale", "project": "myapp", "port": float64(3010), "database": "myapp_dev_stale"})

	count, _, _ := reg.Prune()
	if count != 1 {
		t.Errorf("expected 1 pruned, got %d", count)
	}

	remaining := reg.Allocations()
	if len(remaining) != 1 {
		t.Fatalf("expected 1 remaining, got %d", len(remaining))
	}
	if GetString(remaining[0], "database") != "myapp_dev" {
		t.Errorf("wrong allocation survived: %v", remaining[0])
	}
}

func TestRegistry_CorruptJSON_ReturnsError(t *testing.T) {
	dir := t.TempDir()
	regPath := filepath.Join(dir, "registry.json")
	if err := os.WriteFile(regPath, []byte(`{corrupt`), 0o644); err != nil {
		t.Fatal(err)
	}
	reg := New(regPath)

	err := reg.Allocate(Allocation{"worktree": "/wt/a"})
	if err == nil {
		t.Fatal("expected error for corrupt registry, got nil")
	}

	raw, _ := os.ReadFile(regPath)
	if string(raw) != `{corrupt` {
		t.Errorf("corrupt file was overwritten: %s", raw)
	}
}

func TestRegistry_ReleaseMany_Empty(t *testing.T) {
	reg := newTestRegistry(t)
	_ = reg.Allocate(Allocation{"worktree": "/wt/a"})

	count, err := reg.ReleaseMany([]string{})
	if err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Errorf("expected 0 released, got %d", count)
	}
	if len(reg.Allocations()) != 1 {
		t.Error("expected allocation to remain")
	}
}

func TestRegistry_FilePermissions(t *testing.T) {
	dir := t.TempDir()
	regPath := filepath.Join(dir, "sub", "registry.json")
	reg := New(regPath)

	entry := Allocation{
		"project":  "test",
		"worktree": "/tmp/wt/perms",
		"port":     float64(3000),
	}
	if err := reg.Allocate(entry); err != nil {
		t.Fatalf("Allocate: %v", err)
	}

	dirInfo, err := os.Stat(filepath.Join(dir, "sub"))
	if err != nil {
		t.Fatalf("stat dir: %v", err)
	}
	if got := dirInfo.Mode().Perm(); got != platform.DirMode {
		t.Errorf("data dir mode = %o, want %o", got, platform.DirMode)
	}

	fileInfo, err := os.Stat(regPath)
	if err != nil {
		t.Fatalf("stat registry: %v", err)
	}
	if got := fileInfo.Mode().Perm(); got != platform.PrivateFileMode {
		t.Errorf("registry file mode = %o, want %o", got, platform.PrivateFileMode)
	}

	lockInfo, err := os.Stat(regPath + ".lock")
	if err != nil {
		t.Fatalf("stat lock: %v", err)
	}
	if got := lockInfo.Mode().Perm(); got != platform.PrivateFileMode {
		t.Errorf("lock file mode = %o, want %o", got, platform.PrivateFileMode)
	}
}

func TestAllocateTx_WritesOnSuccess(t *testing.T) {
	reg := newTestRegistry(t)

	got, err := reg.AllocateTx("/tmp/wt/branch-a", func(used UsedResources) (Allocation, error) {
		if len(used.Ports) != 0 || len(used.RedisDbs) != 0 {
			t.Errorf("expected empty used resources on fresh registry, got %+v", used)
		}
		return Allocation{
			"project": "salt",
			"port":    3010,
			"ports":   []any{3010},
		}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got["allocated_at"] == nil {
		t.Error("expected allocated_at to be stamped")
	}
	found := reg.Find("/tmp/wt/branch-a")
	if found == nil {
		t.Fatal("expected allocation to be persisted")
	}
	if GetString(found, "project") != "salt" {
		t.Errorf("expected persisted project salt, got %q", GetString(found, "project"))
	}
}

func TestAllocateTx_NoWriteOnError(t *testing.T) {
	reg := newTestRegistry(t)

	sentinel := "compute failed"
	_, err := reg.AllocateTx("/tmp/wt/branch-a", func(used UsedResources) (Allocation, error) {
		return nil, errString(sentinel)
	})
	if err == nil || err.Error() != sentinel {
		t.Fatalf("expected sentinel error, got %v", err)
	}
	if reg.Find("/tmp/wt/branch-a") != nil {
		t.Error("expected nothing to be persisted when compute errors")
	}
	if len(reg.Allocations()) != 0 {
		t.Errorf("expected empty registry, got %d allocations", len(reg.Allocations()))
	}
}

func TestAllocateTx_SeesFreshUsedResources(t *testing.T) {
	reg := newTestRegistry(t)

	if err := reg.Allocate(Allocation{
		"worktree": "/tmp/wt/a",
		"ports":    []any{float64(3010)},
		"redis_db": float64(1),
	}); err != nil {
		t.Fatal(err)
	}

	_, err := reg.AllocateTx("/tmp/wt/b", func(used UsedResources) (Allocation, error) {
		if len(used.Ports) != 1 || used.Ports[0] != 3010 {
			t.Errorf("expected to see port 3010 in use, got %v", used.Ports)
		}
		if len(used.RedisDbs) != 1 || used.RedisDbs[0] != 1 {
			t.Errorf("expected to see redis_db 1 in use, got %v", used.RedisDbs)
		}
		return Allocation{"ports": []any{3020}, "redis_db": 2}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestAllocateTx_ExcludesReplacedWorktreeFromUsed(t *testing.T) {
	reg := newTestRegistry(t)

	if err := reg.Allocate(Allocation{
		"worktree": "/tmp/wt/a",
		"ports":    []any{float64(3010)},
		"redis_db": float64(3),
		"links":    map[string]any{"salt": "main"},
	}); err != nil {
		t.Fatal(err)
	}

	_, err := reg.AllocateTx("/tmp/wt/a", func(used UsedResources) (Allocation, error) {
		if len(used.Ports) != 0 {
			t.Errorf("worktree's own prior ports should be excluded, got %v", used.Ports)
		}
		if len(used.RedisDbs) != 0 {
			t.Errorf("worktree's own prior redis_db should be excluded, got %v", used.RedisDbs)
		}
		return Allocation{"ports": []any{3010}, "redis_db": 3}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// Links from the replaced entry must be preserved.
	found := reg.Find("/tmp/wt/a")
	if links, ok := found["links"].(map[string]any); !ok || links["salt"] != "main" {
		t.Errorf("expected preserved links, got %v", found["links"])
	}
	if len(reg.Allocations()) != 1 {
		t.Errorf("expected the worktree to be replaced, not duplicated; got %d", len(reg.Allocations()))
	}
}

func TestAssignRedisDBTx_ChangesOnlyTheRedisFields(t *testing.T) {
	reg := newTestRegistry(t)
	for _, e := range []Allocation{
		{"worktree": "/tmp/wt/other", "project": "salt", "port": 3010, "ports": []any{3010}, "redis_db": 1},
		{"worktree": "/tmp/wt/a", "project": "salt", "port": 3020, "ports": []any{3020}, "database": "salt_a", "redis_prefix": "salt:a", "links": map[string]any{"api": "main"}},
	} {
		if err := reg.Allocate(e); err != nil {
			t.Fatal(err)
		}
	}
	before := reg.Find("/tmp/wt/a")

	db, err := reg.AssignRedisDBTx("/tmp/wt/a", func(used []int) (int, error) {
		if len(used) != 1 || used[0] != 1 {
			t.Errorf("pick should see the databases other allocations hold, got %v", used)
		}
		return 2, nil
	})
	if err != nil || db != 2 {
		t.Fatalf("expected db 2, got %d (%v)", db, err)
	}

	after := reg.Find("/tmp/wt/a")
	if got, _ := after["redis_db"].(float64); got != 2 {
		t.Errorf("expected redis_db 2, got %v", after["redis_db"])
	}
	if after["redis_prefix"] != nil {
		t.Errorf("expected the prefix cleared, got %v", after["redis_prefix"])
	}
	for _, key := range []string{"project", "database", "allocated_at"} {
		if GetString(after, key) != GetString(before, key) {
			t.Errorf("%s changed: %q → %q", key, GetString(before, key), GetString(after, key))
		}
	}
	if ports := ExtractPorts(after); len(ports) != 1 || ports[0] != 3020 {
		t.Errorf("ports changed: %v", ports)
	}
	if links := LinksFromAllocation(after); links["api"] != "main" {
		t.Errorf("links changed: %v", links)
	}
	if len(reg.Allocations()) != 2 {
		t.Errorf("expected 2 allocations, got %d", len(reg.Allocations()))
	}
}

func TestAssignRedisDBTx_KeepsADatabaseAlreadyHeld(t *testing.T) {
	reg := newTestRegistry(t)
	if err := reg.Allocate(Allocation{"worktree": "/tmp/wt/a", "port": 3020, "redis_db": 7}); err != nil {
		t.Fatal(err)
	}
	db, err := reg.AssignRedisDBTx("/tmp/wt/a", func([]int) (int, error) {
		t.Error("pick ran for an allocation that already holds a database")
		return 9, nil
	})
	if err != nil || db != 7 {
		t.Fatalf("expected the held db 7, got %d (%v)", db, err)
	}
}

func TestAssignRedisDBTx_WritesNothingOnFailure(t *testing.T) {
	reg := newTestRegistry(t)
	if err := reg.Allocate(Allocation{"worktree": "/tmp/wt/a", "port": 3020, "redis_prefix": "salt:a"}); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(reg.Path)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := reg.AssignRedisDBTx("/tmp/wt/a", func([]int) (int, error) { return 0, errString("pool is full") }); err == nil || err.Error() != "pool is full" {
		t.Errorf("expected the pick error, got %v", err)
	}
	if _, err := reg.AssignRedisDBTx("/tmp/wt/a", func([]int) (int, error) { return 0, nil }); err == nil {
		t.Error("db0 belongs to the main worktree; expected a refusal")
	}
	if _, err := reg.AssignRedisDBTx("/tmp/wt/absent", func([]int) (int, error) { return 3, nil }); err == nil {
		t.Error("expected an error for a worktree with no allocation")
	}

	after, err := os.ReadFile(reg.Path)
	if err != nil || string(before) != string(after) {
		t.Fatal("a failed assignment changed the registry", err)
	}
}

type errString string

func (e errString) Error() string { return string(e) }

func TestResolvePath_DeletedLeafUnderSymlinkedParent(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	canonicalReal, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}

	// "child" never exists under the symlink — simulating a worktree that was
	// rm -rf'd — so EvalSymlinks on the full path fails outright.
	deleted := filepath.Join(link, "child")
	want := filepath.Join(canonicalReal, "child")

	if got := resolvePath(deleted); got != want {
		t.Errorf("resolvePath(%q) = %q, want %q", deleted, got, want)
	}
}

func TestRegistry_Release_MatchesDeletedDirUnderSymlink(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(real, "child")
	if err := os.Mkdir(child, 0o755); err != nil {
		t.Fatal(err)
	}

	reg := New(filepath.Join(base, "registry.json"))
	if err := reg.Allocate(Allocation{"worktree": filepath.Join(link, "child"), "port": float64(4000)}); err != nil {
		t.Fatal(err)
	}

	// Directory removed entirely, as if the worktree was nuked, then release
	// is called with the symlinked (pre-deletion) variant of the path.
	if err := os.RemoveAll(child); err != nil {
		t.Fatal(err)
	}

	removed, err := reg.Release(filepath.Join(link, "child"))
	if err != nil {
		t.Fatal(err)
	}
	if !removed {
		t.Error("expected Release to match the entry despite the deleted directory")
	}
	if len(reg.Allocations()) != 0 {
		t.Errorf("expected registry empty after release, got %d", len(reg.Allocations()))
	}
}

func TestRegistry_AllocateReplaces_SymmetricPathComparison(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}

	reg := New(filepath.Join(base, "registry.json"))
	// First allocation stores the canonical (symlink-resolved) path, as
	// Allocate always normalizes on write.
	if err := reg.Allocate(Allocation{"worktree": real, "port": float64(3010)}); err != nil {
		t.Fatal(err)
	}
	// Re-allocating via the symlinked variant must replace the existing
	// entry rather than filtering it in as a stale collision.
	if err := reg.Allocate(Allocation{"worktree": link, "port": float64(3020)}); err != nil {
		t.Fatal(err)
	}

	allocs := reg.Allocations()
	if len(allocs) != 1 {
		t.Fatalf("expected 1 allocation after re-allocate via symlink, got %d: %v", len(allocs), allocs)
	}
	if allocs[0]["port"] != float64(3020) {
		t.Errorf("expected updated port 3020, got %v", allocs[0]["port"])
	}
}

func TestRegistry_NewerSchemaVersion_RefusesToSave(t *testing.T) {
	dir := t.TempDir()
	regPath := filepath.Join(dir, "registry.json")
	original := `{
  "version": 99,
  "allocations": [
    {
      "worktree": "/wt/future",
      "project": "future"
    }
  ]
}
`
	if err := os.WriteFile(regPath, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	reg := New(regPath)

	if err := reg.Allocate(Allocation{"worktree": "/wt/new"}); err == nil {
		t.Fatal("expected Allocate to refuse writing over a newer-schema registry")
	}

	raw, err := os.ReadFile(regPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != original {
		t.Errorf("registry file was modified despite refusal:\n got:  %s\n want: %s", raw, original)
	}

	// Reads must keep working even though writes are refused.
	allocs := reg.Allocations()
	if len(allocs) != 1 || GetString(allocs[0], "project") != "future" {
		t.Errorf("expected reads to still return the newer-schema data, got %v", allocs)
	}
}

func TestOrphanedBranchAllocations(t *testing.T) {
	reg := newTestRegistry(t)
	dir := t.TempDir()
	live := filepath.Join(dir, "live")
	dead := filepath.Join(dir, "dead")
	if err := os.MkdirAll(live, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dead, 0o755); err != nil {
		t.Fatal(err)
	}

	_ = reg.Allocate(Allocation{"project": "p", "worktree": live, "branch": "keeps"})
	_ = reg.Allocate(Allocation{"project": "p", "worktree": dead, "branch": "gone"})
	// Directory removed entirely — ordinary staleness, must NOT be flagged here.
	_ = reg.Allocate(Allocation{"project": "p", "worktree": filepath.Join(dir, "missing"), "branch": "x"})

	branchExists := func(wt, branch string) bool { return branch != "gone" }
	orphans := reg.orphanedBranchAllocations(branchExists)
	if len(orphans) != 1 {
		t.Fatalf("expected 1 orphan, got %d", len(orphans))
	}
	if GetString(orphans[0], "branch") != "gone" {
		t.Errorf("expected the deleted-branch alloc, got %v", orphans[0])
	}
}

// resolvePath must not canonicalize the empty string: the ancestor walk would
// turn "" into the resolved cwd, making pathless entries match real lookups.
func TestResolvePath_EmptyStaysEmpty(t *testing.T) {
	if got := resolvePath(""); got != "" {
		t.Errorf("resolvePath(%q) = %q, want empty", "", got)
	}
}

func TestExtractDatabases(t *testing.T) {
	cases := []struct {
		name  string
		alloc Allocation
		want  []string
	}{
		{"string_slice", Allocation{"databases": []string{"db", "db_test"}}, []string{"db", "db_test"}},
		{"any_slice", Allocation{"databases": []any{"db", "db_test"}}, []string{"db", "db_test"}},
		{"legacy_single", Allocation{"database": "db"}, []string{"db"}},
		{"list_wins_over_legacy", Allocation{"database": "db", "databases": []any{"db", "db_test"}}, []string{"db", "db_test"}},
		{"absent", Allocation{}, nil},
		{"empty_legacy", Allocation{"database": ""}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ExtractDatabases(c.alloc)
			if len(got) != len(c.want) {
				t.Fatalf("expected %v, got %v", c.want, got)
			}
			for i := range c.want {
				if got[i] != c.want[i] {
					t.Errorf("database %d = %q, want %q", i, got[i], c.want[i])
				}
			}
		})
	}
}

func TestFindStrict(t *testing.T) {
	for _, kind := range []string{"missing", "valid", "malformed", "directory"} {
		t.Run(kind, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "registry.json")
			switch kind {
			case "valid":
				if err := os.WriteFile(path, []byte(`{"allocations":[{"worktree":"/tmp/strict/../fixture","project":"app","links":{"api":"feature","invalid":3}}]}`), 0640); err != nil {
					t.Fatal(err)
				}
			case "malformed":
				if err := os.WriteFile(path, []byte(`{"allocations":`), 0640); err != nil {
					t.Fatal(err)
				}
			case "directory":
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			}
			alloc, err := New(path).FindStrict("/tmp/fixture")
			if (err != nil) != (kind == "malformed" || kind == "directory") {
				t.Fatalf("error=%v", err)
			}
			if (alloc != nil) != (kind == "valid") {
				t.Fatalf("allocation=%v", alloc)
			}
			if kind == "valid" {
				links := LinksFromAllocation(alloc)
				if len(links) != 1 || links["api"] != "feature" {
					t.Fatalf("links=%v", links)
				}
			}
		})
	}
}
