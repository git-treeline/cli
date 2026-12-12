package registry

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func absentGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@example.com",
		"GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@example.com")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %s: %v", args, out, err)
	}
}

func absentRegistry(t *testing.T) (*Registry, string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return New(filepath.Join(t.TempDir(), "registry.json")), dir
}

func absentAllocate(t *testing.T, r *Registry, path, branch string) {
	t.Helper()
	if err := r.Allocate(Allocation{"worktree": path, "project": "fixture", "branch": branch, "port": 3000}); err != nil {
		t.Fatal(err)
	}
}

func rowPaths(r *Registry) []string {
	var paths []string
	for _, a := range r.Allocations() {
		paths = append(paths, GetString(a, "worktree"))
	}
	return paths
}

func TestPruneKeepsWorktreesOnDisksThatAreAway(t *testing.T) {
	r, dir := absentRegistry(t)
	mounted := map[string]bool{"/Volumes/Here": true, dir + "/disk": true}
	old := isMountPoint
	isMountPoint = func(path string) bool { return mounted[path] }
	t.Cleanup(func() { isMountPoint = old })

	recorded := filepath.Join(dir, "disk", "recorded")
	for _, path := range []string{recorded, "/Volumes/Away/wt", "/Volumes/Here/wt", "/media/someone/away/wt", filepath.Join(dir, "deleted")} {
		absentAllocate(t, r, path, "b")
	}
	if got := GetString(r.Find(recorded), "volume"); got != dir+"/disk" {
		t.Fatalf("recorded volume %q", got)
	}
	if got := r.Find(filepath.Join(dir, "deleted"))["volume"]; got != nil {
		t.Fatalf("the home volume was recorded: %v", got)
	}
	mounted[dir+"/disk"] = false
	away := []string{recorded, "/Volumes/Away/wt", "/media/someone/away/wt"}
	for _, prune := range []func() (int, []ReservedAllocation, error){r.Prune, r.PruneStale} {
		if _, _, err := prune(); err != nil {
			t.Fatal(err)
		}
		if got := rowPaths(r); !reflect.DeepEqual(got, away) {
			t.Fatalf("kept %v", got)
		}
	}
	if kept := r.MissingButKept(); len(kept) != 3 || kept[0].Reason != "its disk is not mounted" {
		t.Fatalf("reported %+v", kept)
	}
	if issues, err := r.Validate(); err != nil || strings.Contains(strings.Join(issueKinds(issues), " "), "missing_worktree") {
		t.Fatalf("issues %+v %v", issues, err)
	}
	// The disk is back and the worktree is not on it: it was deleted.
	mounted[dir+"/disk"] = true
	if count, _, err := r.Prune(); err != nil || count != 1 {
		t.Fatalf("pruned %d %v", count, err)
	}
}

func issueKinds(issues []Issue) []string {
	var kinds []string
	for _, issue := range issues {
		kinds = append(kinds, issue.Kind)
	}
	return kinds
}

func TestPruneKeepsAnUnfinishedArchive(t *testing.T) {
	r, dir := absentRegistry(t)
	aside, noted := filepath.Join(dir, "aside"), filepath.Join(dir, "noted")
	absentAllocate(t, r, aside, "a")
	absentAllocate(t, r, noted, "b")
	checking, _ := ArchiveFolders(aside)
	if err := os.Mkdir(checking, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := r.NoteArchive(noted, ArchiveNote{Path: noted, Primary: dir, Config: "project: fixture\n"}); err != nil {
		t.Fatal(err)
	}
	if count, _, err := r.Prune(); err != nil || count != 0 || len(r.MissingButKept()) != 2 {
		t.Fatalf("pruned %d %v, kept %v", count, err, r.MissingButKept())
	}
	if err := r.FinishArchive(aside, noted); err != nil || len(r.Allocations()) != 0 {
		t.Fatalf("left %v %v", r.Allocations(), err)
	}
}

func TestPruneFollowsMovedWorktrees(t *testing.T) {
	r, dir := absentRegistry(t)
	repo := filepath.Join(dir, "repo")
	if err := os.Mkdir(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	absentGit(t, repo, "init", "-qb", "main")
	absentGit(t, repo, "commit", "-q", "--allow-empty", "-m", "fixture")
	absentAllocate(t, r, repo, "main")
	at := func(name string) string { return filepath.Join(dir, name) }
	for _, name := range []string{"moved", "recreated", "deleted", "taken"} {
		absentGit(t, repo, "worktree", "add", "-qb", name, at(name))
		absentAllocate(t, r, at(name), name)
	}
	absentGit(t, repo, "worktree", "move", at("moved"), at("elsewhere"))
	// A new worktree in a folder of the same name is not the old one moved.
	absentGit(t, repo, "worktree", "remove", at("recreated"))
	absentGit(t, repo, "worktree", "add", "-qb", "other", at("sub/recreated"))
	absentGit(t, repo, "worktree", "remove", at("deleted"))
	// Registered again at its new place: the old row is left over.
	absentGit(t, repo, "worktree", "move", at("taken"), at("taken-new"))
	absentAllocate(t, r, at("taken-new"), "taken")

	generation := GetString(r.Find(at("moved")), "allocation_generation")
	count, _, err := r.Prune()
	if err != nil || count != 3 {
		t.Fatalf("pruned %d %v", count, err)
	}
	if got := rowPaths(r); !reflect.DeepEqual(got, []string{repo, at("elsewhere"), at("taken-new")}) {
		t.Fatalf("rows %v", got)
	}
	row := r.Find(at("elsewhere"))
	if GetString(row, "allocation_generation") != generation || !reflect.DeepEqual(ExtractPorts(row), []int{3000}) {
		t.Fatalf("the moved worktree lost its resources: %v", row)
	}
	if moves, err := r.FollowMoves(); err != nil || len(moves) != 0 {
		t.Fatalf("moved again: %v %v", moves, err)
	}
}
