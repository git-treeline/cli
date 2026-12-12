package cmd

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const nestedClone = "ignored/clone"

// upstream is a repository with a branch, and a tag on a commit no branch has.
func (f *archiveFixture) upstream() string {
	f.t.Helper()
	source := f.t.TempDir()
	f.git(source, "init", "-qb", "main")
	f.write(filepath.Join(source, "lib.txt"), "lib")
	f.write(filepath.Join(source, ".gitignore"), "ignored/\n")
	f.git(source, "add", "-A")
	f.git(source, "commit", "-qm", "lib")
	f.git(source, "checkout", "-q", "--detach")
	f.git(source, "commit", "-q", "--allow-empty", "-m", "release")
	f.git(source, "tag", "1.0.0")
	f.git(source, "checkout", "-q", "main")
	return source
}

func (f *archiveFixture) clone(args ...string) string {
	f.t.Helper()
	dir := filepath.Join(f.linked, nestedClone)
	f.git(f.linked, append(append([]string{"clone", "-q"}, args...), f.upstream(), dir)...)
	return dir
}

// checkouts lays out dependencies as SwiftPM does: a bare mirror, and a checkout
// that borrows its objects by absolute path, detached at a tag.
func (f *archiveFixture) checkouts() (mirror, checkout string) {
	f.t.Helper()
	build := filepath.Join(f.linked, "ignored", ".build")
	mirror, checkout = filepath.Join(build, "repositories", "Lib-1"), filepath.Join(build, "checkouts", "Lib")
	f.git(f.linked, "clone", "-q", "--mirror", f.upstream(), mirror)
	f.git(f.linked, "clone", "-q", "--shared", "--no-checkout", mirror, checkout)
	f.git(checkout, "checkout", "-q", "1.0.0")
	return mirror, checkout
}

func TestArchiveSeesRepositoriesInIgnoredFolders(t *testing.T) {
	commit := func(f *archiveFixture, dir string) {
		f.write(filepath.Join(dir, "lib.txt"), "more")
		f.git(dir, "commit", "-qam", "only here")
	}
	for name, test := range map[string]struct {
		prepare               func(*archiveFixture)
		reason                string
		changed, added, ahead int
		files                 []string
		names                 string // in the message of a refusal nothing overrides
	}{
		"pushed clone":          {prepare: func(f *archiveFixture) { f.clone() }},
		"shallow clone":         {prepare: func(f *archiveFixture) { f.clone("--depth=1", "--no-local") }},
		"clone at a tag":        {prepare: func(f *archiveFixture) { f.git(f.clone(), "checkout", "-q", "1.0.0") }},
		"clone, no checkout":    {prepare: func(f *archiveFixture) { f.clone("--no-checkout") }},
		"package checkouts":     {prepare: func(f *archiveFixture) { f.checkouts() }},
		"repository of nothing": {prepare: func(f *archiveFixture) { f.git(f.linked, "init", "-q", nestedClone) }},
		"package checkout whose cache was cleared": {prepare: func(f *archiveFixture) {
			mirror, _ := f.checkouts()
			if err := os.RemoveAll(mirror); err != nil {
				f.t.Fatal(err)
			}
		}},
		"fetched by commit": {prepare: func(f *archiveFixture) {
			source, dir := f.upstream(), filepath.Join(f.linked, nestedClone)
			id := f.output(source, "rev-parse", "1.0.0")
			f.git(source, "tag", "-d", "1.0.0")
			f.git(source, "config", "uploadpack.allowAnySHA1InWant", "true")
			f.git(f.linked, "init", "-q", dir)
			f.git(dir, "remote", "add", "origin", source)
			f.git(dir, "fetch", "-q", "origin", id)
			f.git(dir, "checkout", "-q", "FETCH_HEAD")
		}},
		"leftovers that are not repositories": {prepare: func(f *archiveFixture) {
			f.write(filepath.Join(f.linked, "ignored/a/.git/config"), "")
			f.write(filepath.Join(f.linked, "ignored/b/.git"), "gitdir: ../../.git/modules/b\n")
			if err := os.Symlink(f.repo, filepath.Join(f.linked, "ignored/link")); err != nil {
				f.t.Fatal(err)
			}
		}},
		"clone with a clean submodule": {prepare: func(f *archiveFixture) {
			source := f.upstream()
			f.git(source, "submodule", "add", "-q", f.upstream(), "deps/sub")
			f.git(source, "commit", "-qm", "submodule")
			f.git(f.linked, "clone", "-q", "--recurse-submodules", source, nestedClone)
		}},

		"changed clone": {prepare: func(f *archiveFixture) {
			dir := f.clone()
			f.write(filepath.Join(dir, "lib.txt"), "changed")
			f.write(filepath.Join(dir, "new"), "new")
		}, reason: "uncommitted_changes", changed: 1, added: 1, files: []string{"ignored/clone/lib.txt", "ignored/clone/new"}},
		"staged in a clone": {prepare: func(f *archiveFixture) {
			dir := f.clone()
			f.write(filepath.Join(dir, "lib.txt"), "changed")
			f.git(dir, "add", "-A")
			f.write(filepath.Join(dir, "lib.txt"), "lib")
		}, reason: "uncommitted_changes", changed: 1, files: []string{"ignored/clone/lib.txt"}},
		"unpushed commit": {prepare: func(f *archiveFixture) { commit(f, f.clone()) },
			reason: "unreachable_commits", ahead: 1, files: []string{"ignored/clone/"}},
		"unpushed commit on another branch": {prepare: func(f *archiveFixture) {
			dir := f.clone()
			f.git(dir, "checkout", "-qb", "side")
			commit(f, dir)
			f.git(dir, "checkout", "-q", "main")
		}, reason: "unreachable_commits", ahead: 1, files: []string{"ignored/clone/"}},
		"unpushed commit only a local tag has": {prepare: func(f *archiveFixture) {
			dir := f.clone()
			f.git(dir, "checkout", "-q", "--detach")
			commit(f, dir)
			f.git(dir, "tag", "mine")
			f.git(dir, "checkout", "-q", "main")
		}, reason: "unreachable_commits", ahead: 1, files: []string{"ignored/clone/"}},
		"stash in a clone": {prepare: func(f *archiveFixture) {
			dir := f.clone()
			f.write(filepath.Join(dir, "lib.txt"), "changed")
			f.git(dir, "stash", "-q")
		}, reason: "unreachable_commits", ahead: 2, files: []string{"ignored/clone/"}},
		"clone with no remote": {prepare: func(f *archiveFixture) {
			dir := f.clone()
			f.git(dir, "remote", "remove", "origin")
		}, reason: "unreachable_commits", ahead: 2, files: []string{"ignored/clone/"}},
		"rebase stopped in a clone": {prepare: func(f *archiveFixture) {
			dir := f.clone()
			f.git(dir, "commit", "-q", "--allow-empty", "-m", "second")
			f.git(dir, "push", "-q", "origin", "HEAD:refs/heads/second")
			f.t.Setenv("GIT_SEQUENCE_EDITOR", "sed -i.bak -e 's/^pick/edit/'")
			f.git(dir, "rebase", "-q", "-i", "HEAD~1")
		}, reason: "uncommitted_changes", files: []string{"ignored/clone/"}},
		"changed submodule of a clone": {prepare: func(f *archiveFixture) {
			source := f.upstream()
			f.git(source, "submodule", "add", "-q", f.upstream(), "deps/sub")
			f.git(source, "commit", "-qm", "submodule")
			f.git(f.linked, "clone", "-q", "--recurse-submodules", source, nestedClone)
			f.write(filepath.Join(f.linked, nestedClone, "deps/sub/new"), "x")
		}, reason: "uncommitted_changes", added: 1, files: []string{"ignored/clone/deps/sub/new"}},
		"clone inside a clone": {prepare: func(f *archiveFixture) {
			dir := f.clone()
			f.git(dir, "clone", "-q", f.upstream(), "ignored/deeper")
			f.write(filepath.Join(dir, "ignored/deeper/new"), "x")
		}, reason: "uncommitted_changes", added: 1, files: []string{"ignored/clone/ignored/deeper/new"}},
		"work in a package checkout": {prepare: func(f *archiveFixture) {
			_, dir := f.checkouts()
			commit(f, dir)
			f.write(filepath.Join(dir, "new"), "x")
		}, reason: "uncommitted_changes", added: 1, ahead: 1, files: []string{"ignored/.build/checkouts/Lib/new", "ignored/.build/checkouts/Lib/"}},

		"work in a checkout whose cache was cleared": {prepare: func(f *archiveFixture) {
			mirror, dir := f.checkouts()
			f.write(filepath.Join(dir, "lib.txt"), "changed")
			_ = os.RemoveAll(mirror)
		}, reason: "check_failed", names: "ignored/.build/checkouts/Lib"},
		"worktree of another repository": {prepare: func(f *archiveFixture) {
			f.git(f.upstream(), "worktree", "add", "-q", "-b", "other", filepath.Join(f.linked, nestedClone))
		}, reason: "check_failed", names: nestedClone},
		"worktree of a repository that is gone": {prepare: func(f *archiveFixture) {
			source := f.upstream()
			f.git(source, "worktree", "add", "-q", "-b", "other", filepath.Join(f.linked, nestedClone))
			_ = os.RemoveAll(source)
		}, reason: "check_failed", names: nestedClone},
		"clone with a worktree elsewhere": {prepare: func(f *archiveFixture) {
			f.git(f.clone(), "worktree", "add", "-q", "-b", "other", filepath.Join(f.t.TempDir(), "elsewhere"))
		}, reason: "check_failed", names: "elsewhere"},
		"damaged clone": {prepare: func(f *archiveFixture) {
			f.write(filepath.Join(f.clone(), ".git", "HEAD"), "garbage")
		}, reason: "check_failed", names: nestedClone},
	} {
		t.Run(name, func(t *testing.T) {
			f := newArchiveFixture(t)
			test.prepare(f)
			before := f.state()
			result := f.check()
			if f.state() != before {
				t.Fatal("--check changed something")
			}
			if test.reason == "" {
				f.want(result, "ready", "")
				f.want(f.archive(""), "archived", "")
				f.wantArchived()
				return
			}
			f.want(result, "refused", test.reason)
			f.want(f.archive(""), "refused", test.reason)
			if f.state() != before {
				t.Fatal("a refusal changed something")
			}
			if test.names != "" {
				if !strings.Contains(result.Message, test.names) {
					t.Fatalf("message: %s", result.Message)
				}
				return
			}
			if work := result.Work; work.ChangedFiles != test.changed || work.UntrackedFiles != test.added || work.UnreachableCommits != test.ahead || !slices.Equal(work.Files, test.files) {
				t.Fatalf("work: %+v", work)
			}
			f.want(f.archive(result.Work.Fingerprint), "archived", "")
			f.wantArchived()
		})
	}
}

func TestArchiveDiscardCoversRepositoriesInside(t *testing.T) {
	f := newArchiveFixture(t)
	dir := f.clone()
	f.write(filepath.Join(dir, "new"), "one")
	agreed := f.check().Work.Fingerprint
	f.write(filepath.Join(dir, "new"), "two")
	f.want(f.archive(agreed), "refused", "work_changed")

	// A change after the folder has been set aside.
	f = newArchiveFixture(t)
	f.clone()
	_, checkout := f.checkouts()
	f.at = func(at string) {
		if at == "moved" {
			moved := strings.Replace(checkout, f.linked, f.aside()[0], 1)
			f.write(filepath.Join(moved, "late"), "work")
		}
	}
	result := f.archive("")
	f.want(result, "failed", "work_changed")
	if f.read(filepath.Join(checkout, "late")) != "work" || !slices.Equal(result.Work.Files, []string{"ignored/.build/checkouts/Lib/late"}) {
		t.Fatalf("work: %+v", result.Work)
	}
}
