package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/git-treeline/cli/internal/registry"
	"github.com/git-treeline/cli/internal/supervisor"
)

const archiveConfig = "project: lifecycle_fixture\ndatabase:\n  adapter: postgresql\n  host: db.example.test\n  port: 5999\nhooks:\n  pre_release:\n    - echo pre >> \"$ARCHIVE_LOG\"\n  post_release:\n    - echo post $(basename \"$PWD\") >> \"$ARCHIVE_LOG\"\n"

// archiveFixture is a repository with one registered linked worktree, recording
// database and hook effects in a log instead of having them.
type archiveFixture struct {
	t                        *testing.T
	repo, linked, hosts, log string
	reg                      *registry.Registry
	stopped                  []string
	at                       func(string)
	stopServer               func(string) (bool, error)
	archiveBranchRef         string
}

func newArchiveFixture(t *testing.T) *archiveFixture {
	t.Helper()
	repo, linked := releaseSafetyFixture(t)
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	f := &archiveFixture{t: t, repo: repo, linked: linked, reg: registry.New("")}
	f.hosts = filepath.Join(t.TempDir(), "hosts")
	f.log = filepath.Join(t.TempDir(), "log")
	t.Setenv("ARCHIVE_LOG", f.log)
	f.write(f.hosts, "127.0.0.1 localhost\n")
	tools := t.TempDir()
	// The stubs fail while a file named after them exists.
	stub := "#!/bin/sh\necho \"$(basename \"$0\") $*\" >> \"$ARCHIVE_LOG\"\nif [ -f \"$ARCHIVE_LOG.$(basename \"$0\")\" ]; then echo 'could not connect to server' >&2; exit 2; fi\n"
	for _, tool := range []string{"psql", "dropdb"} {
		f.write(filepath.Join(tools, tool), stub)
		if err := os.Chmod(filepath.Join(tools, tool), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	f.write(filepath.Join(repo, ".gitignore"), "ignored/\n*.log\n")
	f.write(filepath.Join(repo, ".treeline.yml"), archiveConfig)
	f.git(repo, "add", "-A")
	f.git(repo, "commit", "-qm", "config")
	f.git(linked, "merge", "-q", "--ff-only", "main")
	commandLifecycleAllocate(t, f.reg, linked)
	f.row(linked, map[string]string{"branch": "linked", "database": "fixture_linked", "database_adapter": "postgresql"})
	return f
}

func (f *archiveFixture) write(path, text string) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *archiveFixture) read(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		f.t.Fatal(err)
	}
	return string(raw)
}

func (f *archiveFixture) git(root string, args ...string) {
	f.t.Helper()
	releaseSafetyGit(f.t, root, args...)
}

func (f *archiveFixture) output(root string, args ...string) string {
	f.t.Helper()
	out, err := exec.Command("git", append([]string{"-C", root}, args...)...).Output()
	if err != nil {
		f.t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

func (f *archiveFixture) row(path string, values map[string]string) {
	f.t.Helper()
	for key, value := range values {
		if err := f.reg.UpdateField(path, key, value); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *archiveFixture) run(path string, check bool, discard string) archiveResult {
	f.t.Helper()
	a := newArchive(check, discard)
	a.effects = archiveEffects{hostsFile: f.hosts, at: f.at, stopServer: func(path string) (bool, error) {
		f.stopped = append(f.stopped, path)
		if f.stopServer != nil {
			return f.stopServer(path)
		}
		return false, nil
	}}
	result := a.run(context.Background(), path)
	if result.Schema != 1 || result.Message == "" || result.Warnings == nil {
		f.t.Fatalf("malformed result %+v", result)
	}
	return result
}

func (f *archiveFixture) archive(discard string) archiveResult {
	return f.run(f.linked, false, discard)
}
func (f *archiveFixture) check() archiveResult { return f.run(f.linked, true, "") }

func (f *archiveFixture) want(result archiveResult, status, reason string, warnings ...string) {
	f.t.Helper()
	got := ""
	if result.Reason != nil {
		got = *result.Reason
	}
	var codes []string
	for _, warning := range result.Warnings {
		codes = append(codes, warning.Code)
	}
	if result.Status != status || got != reason || !slices.Equal(codes, warnings) {
		raw, _ := json.Marshal(result)
		f.t.Fatalf("want %s/%s %v, got %s", status, reason, warnings, raw)
	}
}

// wantArchived checks that nothing of the worktree is left.
func (f *archiveFixture) wantArchived() {
	f.t.Helper()
	for _, path := range append([]string{f.linked}, f.aside()...) {
		if folderExists(path) {
			f.t.Fatalf("%s remains", path)
		}
	}
	if list := f.output(f.repo, "worktree", "list", "--porcelain"); strings.Contains(list, f.linked+"\n") {
		f.t.Fatalf("Git still lists the worktree:\n%s", list)
	}
	data, err := f.reg.SnapshotStrict()
	if err != nil || len(data.Allocations) != 0 {
		f.t.Fatalf("registration remains: %v %v", data.Allocations, err)
	}
	for _, op := range data.ReleaseOperations {
		if op.Outcome() != "completed" {
			f.t.Fatalf("release operation remains: %s", op.OperationID)
		}
	}
}

func (f *archiveFixture) aside() []string {
	checking, deleting := registry.ArchiveFolders(f.linked)
	return []string{checking, deleting}
}

// state captures everything a refusal must leave alone.
func (f *archiveFixture) state() string {
	f.t.Helper()
	var out strings.Builder
	for _, root := range []string{f.repo, filepath.Dir(f.linked), filepath.Dir(f.reg.Path)} {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrPermission) {
				return fs.SkipDir
			}
			if err != nil {
				return err
			}
			if strings.HasSuffix(path, ".lock") {
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			content := ""
			if info.Mode().IsRegular() {
				raw, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				content = fmt.Sprint(info.ModTime(), string(raw))
			}
			fmt.Fprintln(&out, path, info.Mode(), content)
			return nil
		})
		if err != nil {
			f.t.Fatal(err)
		}
	}
	return out.String() + f.read(f.log) + f.read(f.hosts)
}

func (f *archiveFixture) submodule() {
	f.t.Helper()
	source := f.t.TempDir()
	f.git(source, "init", "-qb", "main")
	f.write(filepath.Join(source, "lib.txt"), "lib")
	f.git(source, "add", "-A")
	f.git(source, "commit", "-qm", "lib")
	f.git(f.linked, "submodule", "add", "-q", source, "vendor/lib")
	f.git(f.linked, "commit", "-qm", "submodule")
}

func TestArchiveContractOutcomes(t *testing.T) {
	file := func(name string) func(*archiveFixture) string {
		return func(f *archiveFixture) string { return filepath.Join(f.linked, name) }
	}
	edit := func(name, text string) func(*archiveFixture) {
		return func(f *archiveFixture) { f.write(file(name)(f), text) }
	}
	commit := func(f *archiveFixture) {
		f.write(filepath.Join(f.linked, "tracked"), "committed")
		f.git(f.linked, "commit", "-qam", "more")
	}
	for name, test := range map[string]struct {
		prepare               func(*archiveFixture)
		reason                string // empty archives
		changed, added, ahead int
		files                 []string
		noDiscard             bool
	}{
		"clean":         {prepare: func(*archiveFixture) {}},
		"ignored files": {prepare: edit("ignored/cache", "x")},
		"unpushed commits on a branch": {prepare: func(f *archiveFixture) {
			commit(f)
			f.archiveBranchRef = f.output(f.linked, "rev-parse", "HEAD")
		}},
		"detached at a branch": {prepare: func(f *archiveFixture) { f.git(f.linked, "checkout", "-q", "--detach") }},
		"clean submodule":      {prepare: (*archiveFixture).submodule},
		"read-only folder": {prepare: func(f *archiveFixture) {
			f.write(filepath.Join(f.linked, "ignored", "pkg", "file"), "x")
			if err := os.Chmod(filepath.Join(f.linked, "ignored", "pkg"), 0o500); err != nil {
				f.t.Fatal(err)
			}
		}},
		"sparse checkout": {prepare: func(f *archiveFixture) {
			edit("left/out", "x")(f)
			f.git(f.linked, "add", "-A")
			f.git(f.linked, "commit", "-qm", "left out")
			f.git(f.linked, "sparse-checkout", "set", "--no-cone", "/*", "!/left/")
			if folderExists(file("left")(f)) {
				f.t.Fatal("the checkout is not sparse")
			}
		}},
		"no config": {prepare: func(f *archiveFixture) {
			f.git(f.linked, "rm", "-q", ".treeline.yml")
			f.git(f.linked, "commit", "-qm", "no config")
		}},

		"unstaged change": {prepare: edit("tracked", "changed"), reason: "uncommitted_changes", changed: 1, files: []string{"tracked"}},
		"staged change": {prepare: func(f *archiveFixture) {
			edit("tracked", "changed")(f)
			f.git(f.linked, "add", "-A")
		}, reason: "uncommitted_changes", changed: 1, files: []string{"tracked"}},
		"staged then reverted on disk": {prepare: func(f *archiveFixture) {
			edit("tracked", "changed")(f)
			f.git(f.linked, "add", "-A")
			edit("tracked", "original")(f)
		}, reason: "uncommitted_changes", changed: 1, files: []string{"tracked"}},
		"deleted file": {prepare: func(f *archiveFixture) { _ = os.Remove(filepath.Join(f.linked, "tracked")) }, reason: "uncommitted_changes", changed: 1, files: []string{"tracked"}},
		"new files": {prepare: func(f *archiveFixture) {
			edit("notes/a b.txt", "a")(f)
			edit("notes/ü.txt", "b")(f)
			f.git(f.linked, "config", "status.showUntrackedFiles", "no")
		}, reason: "uncommitted_changes", added: 2, files: []string{"notes/a b.txt", "notes/ü.txt"}},
		"repository inside": {prepare: func(f *archiveFixture) {
			edit("inner/file", "x")(f)
			f.git(filepath.Join(f.linked, "inner"), "init", "-q")
		}, reason: "uncommitted_changes", added: 1, files: []string{"inner/"}},
		"hidden by assume-unchanged": {prepare: func(f *archiveFixture) {
			f.git(f.linked, "update-index", "--assume-unchanged", "tracked")
			edit("tracked", "changed")(f)
		}, reason: "uncommitted_changes", changed: 1, files: []string{"tracked"}},
		"hidden by skip-worktree": {prepare: func(f *archiveFixture) {
			f.git(f.linked, "update-index", "--skip-worktree", "tracked")
			edit("tracked", "changed")(f)
		}, reason: "uncommitted_changes", changed: 1, files: []string{"tracked"}},
		"changed submodule": {prepare: func(f *archiveFixture) {
			f.submodule()
			edit("vendor/lib/lib.txt", "changed")(f)
			edit("vendor/lib/new", "new")(f)
		}, reason: "uncommitted_changes", changed: 1, added: 1, files: []string{"vendor/lib/lib.txt", "vendor/lib/new"}},
		"submodule replaced by files": {prepare: func(f *archiveFixture) {
			f.submodule()
			f.git(f.linked, "submodule", "deinit", "-q", "--all")
			edit("vendor/lib/mine", "x")(f)
		}, reason: "uncommitted_changes", added: 1, files: []string{"vendor/lib/mine"}},
		"submodule commit": {prepare: func(f *archiveFixture) {
			f.submodule()
			edit("vendor/lib/lib.txt", "changed")(f)
			f.git(filepath.Join(f.linked, "vendor/lib"), "commit", "-qam", "only here")
			f.git(f.linked, "commit", "-qam", "use it")
		}, reason: "unreachable_commits", ahead: 1},
		"submodule stash": {prepare: func(f *archiveFixture) {
			f.submodule()
			edit("vendor/lib/lib.txt", "changed")(f)
			f.git(filepath.Join(f.linked, "vendor/lib"), "stash", "-q")
		}, reason: "unreachable_commits", ahead: 2},
		"detached commit": {prepare: func(f *archiveFixture) {
			f.git(f.linked, "checkout", "-q", "--detach")
			commit(f)
		}, reason: "unreachable_commits", ahead: 1},
		"interrupted rebase with a clean tree": {prepare: func(f *archiveFixture) {
			commit(f)
			f.t.Setenv("GIT_SEQUENCE_EDITOR", "sed -i.bak -e 's/^pick/edit/'")
			f.git(f.linked, "rebase", "-q", "-i", "HEAD~1")
		}, reason: "uncommitted_changes"},
		"unborn branch": {prepare: func(f *archiveFixture) { f.git(f.linked, "checkout", "-q", "--orphan", "fresh") }, reason: "uncommitted_changes", changed: 3, files: []string{".gitignore", ".treeline.yml", "tracked"}},

		"locked": {prepare: func(f *archiveFixture) { f.git(f.repo, "worktree", "lock", "--reason", "in use", f.linked) }, reason: "locked", noDiscard: true},
		"unreadable folder": {prepare: func(f *archiveFixture) {
			edit("secret/file", "x")(f)
			dir := filepath.Join(f.linked, "secret")
			if err := os.Chmod(dir, 0); err != nil {
				f.t.Fatal(err)
			}
			f.t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		}, reason: "check_failed", noDiscard: true},
		"corrupt index": {prepare: func(f *archiveFixture) {
			f.write(filepath.Join(f.repo, ".git", "worktrees", "linked", "index"), "garbage")
		}, reason: "check_failed", noDiscard: true},
		"unreadable HEAD": {prepare: func(f *archiveFixture) {
			f.write(filepath.Join(f.repo, ".git", "worktrees", "linked", "HEAD"), strings.Repeat("1", 40)+"\n")
		}, reason: "check_failed", noDiscard: true},
		"unknown to Git": {prepare: func(f *archiveFixture) {
			_ = os.RemoveAll(filepath.Join(f.repo, ".git", "worktrees", "linked"))
		}, reason: "check_failed", noDiscard: true},
		"another worktree inside": {prepare: func(f *archiveFixture) {
			f.git(f.repo, "worktree", "add", "-qb", "inner", filepath.Join(f.linked, "ignored", "inner"))
		}, reason: "check_failed", noDiscard: true},
	} {
		t.Run(name, func(t *testing.T) {
			if os.Geteuid() == 0 && name == "unreadable folder" {
				t.Skip("root ignores permissions")
			}
			f := newArchiveFixture(t)
			test.prepare(f)
			before := f.state()
			check := f.check()
			if f.state() != before || len(f.stopped) != 0 {
				t.Fatal("--check changed something")
			}
			if test.reason == "" {
				f.want(check, "ready", "")
				f.want(f.archive(""), "archived", "")
				f.wantArchived()
				if log := f.read(f.log); log != "pre\ndropdb -w -h db.example.test -p 5999 --if-exists --force -- fixture_linked\npost "+filepath.Base(f.repo)+"\n" && name != "no config" {
					t.Fatalf("effects: %s", log)
				}
				if f.archiveBranchRef != "" && f.output(f.repo, "rev-parse", "linked") != f.archiveBranchRef {
					t.Fatal("the branch lost its commits")
				}
				return
			}
			f.want(check, "refused", test.reason)
			refused := f.archive("")
			f.want(refused, "refused", test.reason)
			if f.state() != before || len(f.stopped) != 0 {
				t.Fatal("a refusal changed something")
			}
			if test.noDiscard {
				f.want(f.archive(strings.Repeat("0", 64)), "refused", test.reason)
				return
			}
			work := refused.Work
			if work == nil || work.ChangedFiles != test.changed || work.UntrackedFiles != test.added || work.UnreachableCommits != test.ahead || !slices.Equal(work.Files, append([]string{}, test.files...)) {
				t.Fatalf("work: %+v", work)
			}
			f.want(f.archive(strings.Repeat("0", 64)), "refused", "work_changed")
			if f.state() != before {
				t.Fatal("a wrong fingerprint changed something")
			}
			f.want(f.archive(work.Fingerprint), "archived", "")
			f.wantArchived()
		})
	}
}

func TestArchiveRefusesOtherFolders(t *testing.T) {
	f := newArchiveFixture(t)
	f.want(f.run(f.repo, false, ""), "refused", "primary_clone")
	f.write(filepath.Join(f.linked, "sub", "file"), "x")
	f.git(f.linked, "add", "-A")
	f.git(f.linked, "commit", "-qm", "sub")
	f.want(f.run(filepath.Join(f.linked, "sub"), false, ""), "refused", "check_failed")
	f.want(f.run(t.TempDir(), false, ""), "refused", "check_failed")

	// A copy shares Git's record with the original.
	duplicate := filepath.Join(filepath.Dir(f.linked), "copy")
	if err := os.CopyFS(duplicate, os.DirFS(f.linked)); err != nil {
		t.Fatal(err)
	}
	f.want(f.run(duplicate, false, ""), "refused", "check_failed")

	acquireCommandLifecycleLocks = func(context.Context, []string) (*registry.LifecycleLocks, error) {
		return nil, fmt.Errorf("waiting: %w", context.DeadlineExceeded)
	}
	f.want(f.archive(""), "refused", "busy")
	f.want(f.check(), "ready", "")
}

// Every byte that can change must change the fingerprint: an agreement to
// delete one version never covers another.
func TestArchiveDiscardCoversContent(t *testing.T) {
	for name, change := range map[string]func(*archiveFixture){
		"same name, other content": func(f *archiveFixture) { f.write(filepath.Join(f.linked, "new"), "two") },
		"changed file's content":   func(f *archiveFixture) { f.write(filepath.Join(f.linked, "tracked"), "edit 2") },
		"staged":                   func(f *archiveFixture) { f.git(f.linked, "add", "tracked") },
		"mode":                     func(f *archiveFixture) { _ = os.Chmod(filepath.Join(f.linked, "new"), 0o700) },
		"replaced by a link": func(f *archiveFixture) {
			_ = os.Remove(filepath.Join(f.linked, "new"))
			_ = os.Symlink("tracked", filepath.Join(f.linked, "new"))
		},
		"inside a nested repository": func(f *archiveFixture) { f.write(filepath.Join(f.linked, "inner", "file"), "two") },
		"inside a submodule":         func(f *archiveFixture) { f.write(filepath.Join(f.linked, "vendor/lib/lib.txt"), "two") },
		"a commit": func(f *archiveFixture) {
			f.git(f.linked, "commit", "-q", "--allow-empty", "-m", "another")
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newArchiveFixture(t)
			f.submodule()
			f.write(filepath.Join(f.linked, "vendor/lib/lib.txt"), "one")
			f.write(filepath.Join(f.linked, "tracked"), "edit 1")
			f.write(filepath.Join(f.linked, "new"), "one")
			f.write(filepath.Join(f.linked, "inner", "file"), "one")
			f.git(filepath.Join(f.linked, "inner"), "init", "-q")
			agreed := f.check().Work.Fingerprint
			if again := f.check().Work.Fingerprint; again != agreed {
				t.Fatal("the fingerprint is not stable")
			}
			change(f)
			result := f.archive(agreed)
			f.want(result, "refused", "work_changed")
			if result.Work.Fingerprint == agreed {
				t.Fatal("the change is not in the fingerprint")
			}
			f.want(f.archive(result.Work.Fingerprint), "archived", "")
			f.wantArchived()
		})
	}
}

func TestArchiveKeepsWorkWrittenMeanwhile(t *testing.T) {
	for _, step := range []string{"checked", "stopped", "hooked", "moved"} {
		t.Run(step, func(t *testing.T) {
			f := newArchiveFixture(t)
			// Held open, as a shell in the folder would: it follows the move.
			held, err := os.OpenRoot(f.linked)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = held.Close() }()
			f.at = func(at string) {
				if at == step {
					if err := held.WriteFile("late", []byte("work"), 0o600); err != nil {
						t.Error(err)
					}
				}
			}
			result := f.archive("")
			f.want(result, "failed", "work_changed")
			if f.read(filepath.Join(f.linked, "late")) != "work" || len(f.reg.Allocations()) != 1 || strings.Contains(f.read(f.log), "dropdb") {
				t.Fatal("the late file, the registration or the database was lost")
			}
			f.at = nil
			f.want(f.archive(""), "refused", "uncommitted_changes")
			// The fingerprint says the hook has run, so it is not run again.
			f.want(f.archive(result.Work.Fingerprint), "archived", "")
			f.wantArchived()
			if strings.Count(f.read(f.log), "pre\n") != 1 {
				t.Fatalf("hook runs: %s", f.read(f.log))
			}
		})
	}
}

// Something that writes by path, as an editor does, must either fail to write,
// or find its file afterwards.
func TestArchiveConcurrentWriter(t *testing.T) {
	for round := range 8 {
		t.Run(fmt.Sprint(round), func(t *testing.T) {
			f := newArchiveFixture(t)
			for i := range 300 {
				f.write(filepath.Join(f.linked, "ignored", fmt.Sprint(i), "file"), "x")
			}
			start, stop, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var written []string
			go func() {
				defer close(done)
				<-start
				time.Sleep(time.Duration(round) * 4 * time.Millisecond)
				for i := 0; ; i++ {
					select {
					case <-stop:
						return
					default:
					}
					name := filepath.Join("ignored", "..", fmt.Sprintf("late-%d", i))
					if os.WriteFile(filepath.Join(f.linked, name), []byte("work"), 0o600) == nil {
						written = append(written, name)
					}
				}
			}()
			f.at = func(at string) {
				if at == "hooked" {
					close(start)
				}
			}
			result := f.archive("")
			close(stop)
			<-done
			for _, name := range written {
				if f.read(filepath.Join(f.linked, name)) != "work" {
					t.Fatalf("%s was written and is gone (%s)", name, result.Status)
				}
			}
			if result.Status == "archived" && len(written) == 0 {
				f.wantArchived()
			}
		})
	}
}

// What appears at the path after the folder has moved is never deleted, and
// the folder is never put back over it.
func TestArchiveLeavesANewFolderAlone(t *testing.T) {
	f := newArchiveFixture(t)
	f.at = func(at string) {
		if at == "moved" {
			f.write(filepath.Join(f.linked, "out", "late"), "work")
		}
	}
	f.want(f.archive(""), "archived", "", "git_record_kept", "folder_recreated")
	if f.read(filepath.Join(f.linked, "out", "late")) != "work" {
		t.Fatal("the new file is gone")
	}

	f = newArchiveFixture(t)
	checking := f.aside()[0]
	f.at = func(at string) {
		if at == "moved" {
			f.write(filepath.Join(f.linked, "late"), "new")
			f.write(filepath.Join(checking, "late"), "old")
		}
	}
	result := f.archive("")
	f.want(result, "failed", "work_changed")
	if !strings.Contains(result.Message, checking) || f.read(filepath.Join(f.linked, "late")) != "new" || f.read(filepath.Join(checking, "late")) != "old" {
		t.Fatalf("files lost or not named: %s", result.Message)
	}
	f.at = nil
	f.want(f.archive(""), "refused", "check_failed")
	if err := os.RemoveAll(f.linked); err != nil {
		t.Fatal(err)
	}
	f.want(f.archive(""), "refused", "uncommitted_changes")
	if f.read(filepath.Join(f.linked, "late")) != "old" {
		t.Fatal("the folder was not put back")
	}
}

func TestArchiveHooks(t *testing.T) {
	hook := func(f *archiveFixture, name, command string) {
		f.write(filepath.Join(f.linked, ".treeline.yml"), "project: lifecycle_fixture\nhooks:\n  "+name+":\n    - "+command+"\n    - echo second >> \"$ARCHIVE_LOG\"\n")
		f.git(f.linked, "commit", "-qam", "hook")
	}
	for _, name := range []string{"pre_release", "post_release"} {
		f := newArchiveFixture(t)
		hook(f, name, "exit 3")
		result := f.archive("")
		f.want(result, "archived", "", "hook_failed")
		f.wantArchived()
		if result.Warnings[0].Detail != name || strings.Contains(f.read(f.log), "second") {
			t.Fatalf("%+v %s", result.Warnings, f.read(f.log))
		}
	}

	// A hook that writes something different every time would never match an
	// agreement if it ran again.
	f := newArchiveFixture(t)
	hook(f, "pre_release", "date +%s%N$$ >> report; echo pre >> \"$ARCHIVE_LOG\"")
	result := f.archive("")
	f.want(result, "failed", "work_changed")
	if !slices.Equal(result.Work.Files, []string{"report"}) {
		t.Fatalf("work: %+v", result.Work)
	}
	f.want(f.run(f.linked, true, result.Work.Fingerprint), "ready", "")
	f.want(f.archive(result.Work.Fingerprint), "archived", "")
	f.wantArchived()
	if strings.Count(f.read(f.log), "pre\n") != 1 {
		t.Fatal("the hook ran again")
	}
}

func TestArchiveHousekeepingOnlyWarns(t *testing.T) {
	t.Run("databases", func(t *testing.T) {
		f := newArchiveFixture(t)
		f.write(f.log+".dropdb", "")
		result := f.archive("")
		f.want(result, "archived", "", "database_not_dropped")
		f.wantArchived()
		if w := result.Warnings[0]; w.Detail != "fixture_linked" || !strings.Contains(w.Message, "could not connect") {
			t.Fatalf("warning: %+v", w)
		}
		// Without dropdb --force the connections are closed first.
		if log := f.read(f.log); !strings.Contains(log, "pg_terminate_backend") || strings.Count(log, "dropdb") != 2 {
			t.Fatalf("calls: %s", log)
		}
	})
	t.Run("hyphenated and shared databases", func(t *testing.T) {
		f := newArchiveFixture(t)
		other := filepath.Join(filepath.Dir(f.linked), "other")
		f.git(f.repo, "worktree", "add", "-qb", "other", other)
		commandLifecycleAllocate(t, f.reg, other)
		f.row(f.linked, map[string]string{"database": "my-db"})
		f.row(other, map[string]string{"branch": "other", "database": "shared"})
		f.want(f.archive(""), "archived", "")
		if !strings.Contains(f.read(f.log), "-- my-db\n") {
			t.Fatal(f.read(f.log))
		}
		// A name another worktree uses is never dropped.
		third := filepath.Join(filepath.Dir(f.linked), "third")
		f.git(f.repo, "worktree", "add", "-qb", "third", third)
		commandLifecycleAllocate(t, f.reg, third)
		f.row(third, map[string]string{"branch": "third", "database": "shared"})
		f.want(f.run(third, false, ""), "archived", "")
		if strings.Contains(f.read(f.log), "shared") {
			t.Fatal("another worktree's database was dropped")
		}
	})
	t.Run("unreadable config", func(t *testing.T) {
		f := newArchiveFixture(t)
		f.write(filepath.Join(f.linked, ".treeline.yml"), "hooks: [\n")
		f.git(f.linked, "commit", "-qam", "broken")
		f.want(f.archive(""), "archived", "", "database_not_dropped")
		f.wantArchived()
	})
	t.Run("hosts", func(t *testing.T) {
		f := newArchiveFixture(t)
		f.row(f.linked, map[string]string{"branch": "linked"})
		host := "lifecycle-fixture-linked.prt.dev"
		f.write(f.hosts, releaseHostsContent(host, "someone-else.prt.dev"))
		f.want(f.archive(""), "archived", "")
		if f.read(f.hosts) != releaseHostsContent("someone-else.prt.dev") {
			t.Fatalf("hosts: %s", f.read(f.hosts))
		}
		if os.Geteuid() == 0 {
			return
		}
		f = newArchiveFixture(t)
		f.write(f.hosts, releaseHostsContent(host))
		if err := os.Chmod(f.hosts, 0o400); err != nil {
			t.Fatal(err)
		}
		result := f.archive("")
		f.want(result, "archived", "", "hosts_not_updated")
		f.wantArchived()
		if result.Warnings[0].Detail != host {
			t.Fatalf("warning: %+v", result.Warnings)
		}
	})
	t.Run("server", func(t *testing.T) {
		f := newArchiveFixture(t)
		f.stopServer = func(string) (bool, error) { return true, errors.New("no answer") }
		f.want(f.archive(""), "archived", "", "server_not_stopped")
		f.wantArchived()
	})
	t.Run("port still in use", func(t *testing.T) {
		f := newArchiveFixture(t)
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = listener.Close() }()
		row := f.reg.Find(f.linked)
		row["port"] = float64(listener.Addr().(*net.TCPAddr).Port)
		if err := f.reg.Allocate(row); err != nil {
			t.Fatal(err)
		}
		f.want(f.archive(""), "archived", "", "server_not_stopped")
	})
}

func TestArchiveStopsItsServer(t *testing.T) {
	f := newArchiveFixture(t)
	socket := supervisor.SocketPath(f.linked)
	sv := supervisor.New("exec sleep 600", f.linked, socket)
	exited := make(chan error, 1)
	go func() { exited <- sv.Run() }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if status, err := supervisor.Send(socket, "status"); err == nil && status == "running" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the server did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if stopped, err := stopArchivedServer(filepath.Join(filepath.Dir(f.linked), "unrelated")); stopped || err != nil {
		t.Fatalf("unrelated: %v %v", stopped, err)
	}
	f.stopServer = stopArchivedServer
	f.want(f.archive(""), "archived", "")
	f.wantArchived()
	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		t.Fatal("the server is still running")
	}

	// A socket left by a killed server is not a running one.
	if err := os.MkdirAll(f.linked, 0o700); err != nil {
		t.Fatal(err)
	}
	fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Bind(fd, &syscall.SockaddrUnix{Name: socket}); err != nil {
		t.Fatal(err)
	}
	_ = syscall.Close(fd)
	t.Cleanup(func() { _ = os.Remove(socket) })
	if err := os.Chmod(socket, 0o600); err != nil {
		t.Fatal(err)
	}
	if stopped, err := stopArchivedServer(f.linked); stopped || err != nil {
		t.Fatalf("stale socket: %v %v", stopped, err)
	}
}

func TestArchiveMissingFolder(t *testing.T) {
	gone := func(f *archiveFixture) {
		if err := os.RemoveAll(f.linked); err != nil {
			f.t.Fatal(err)
		}
	}
	t.Run("registered", func(t *testing.T) {
		f := newArchiveFixture(t)
		commandLifecycleAllocate(t, f.reg, f.repo)
		gone(f)
		f.want(f.check(), "ready", "")
		f.want(f.archive(""), "archived", "")
		if log := f.read(f.log); !strings.Contains(log, "dropdb -w -h db.example.test") || strings.Contains(log, "pre\n") || !strings.Contains(log, "post ") {
			t.Fatalf("effects: %s", log)
		}
		if f.reg.Find(f.linked) != nil || strings.Contains(f.output(f.repo, "worktree", "list"), f.linked) {
			t.Fatal("the worktree is still on record")
		}
	})
	t.Run("commits only its record holds", func(t *testing.T) {
		f := newArchiveFixture(t)
		commandLifecycleAllocate(t, f.reg, f.repo)
		f.git(f.linked, "checkout", "-q", "--detach")
		f.git(f.linked, "commit", "-q", "--allow-empty", "-m", "only here")
		gone(f)
		f.want(f.archive(""), "archived", "", "git_record_kept")
		if !strings.Contains(f.output(f.repo, "worktree", "list"), f.linked) {
			t.Fatal("the last reference to the commits was removed")
		}
	})
	t.Run("settings unknown", func(t *testing.T) {
		f := newArchiveFixture(t)
		gone(f)
		f.want(f.archive(""), "archived", "", "database_not_dropped")
		if strings.Contains(f.read(f.log), "dropdb") {
			t.Fatal("dropped a database without knowing the server")
		}
	})
	t.Run("not registered", func(t *testing.T) {
		f := newArchiveFixture(t)
		nothing := filepath.Join(t.TempDir(), "nothing")
		f.want(f.run(nothing, true, ""), "ready", "")
		f.want(f.run(nothing, false, ""), "archived", "")
	})
	t.Run("disk away", func(t *testing.T) {
		f := newArchiveFixture(t)
		// A recorded volume that is an ordinary folder is not mounted.
		f.row(f.linked, map[string]string{"volume": filepath.Dir(f.linked)})
		gone(f)
		before := f.state()
		f.want(f.check(), "refused", "check_failed")
		f.want(f.archive(""), "refused", "check_failed")
		f.want(f.run("/Volumes/gtl-no-such-disk/wt", false, ""), "refused", "check_failed")
		if f.state() != before {
			t.Fatal("a refusal changed something")
		}
	})
}

func TestArchiveUnregisteredLinkedAndMoved(t *testing.T) {
	f := newArchiveFixture(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(f.linked, link); err != nil {
		t.Fatal(err)
	}
	f.want(f.run(link, false, ""), "archived", "")
	f.wantArchived()

	f = newArchiveFixture(t)
	if _, err := f.reg.Forget(f.linked); err != nil {
		t.Fatal(err)
	}
	f.want(f.archive(""), "archived", "")
	f.wantArchived()
	if f.read(f.log) != "" {
		t.Fatalf("effects for an unregistered worktree: %s", f.read(f.log))
	}

	f = newArchiveFixture(t)
	old, moved := f.linked, filepath.Join(filepath.Dir(f.linked), "moved")
	f.git(f.repo, "worktree", "move", old, moved)
	f.linked = moved
	f.want(f.archive(""), "archived", "")
	f.wantArchived()
	if !slices.Equal(f.stopped, []string{moved, old}) || !strings.Contains(f.read(f.log), "fixture_linked") {
		t.Fatalf("stopped %v, effects %s", f.stopped, f.read(f.log))
	}

	// Moved without telling Git.
	f = newArchiveFixture(t)
	moved = filepath.Join(filepath.Dir(f.linked), "moved")
	if err := os.Rename(f.linked, moved); err != nil {
		t.Fatal(err)
	}
	f.want(f.run(moved, false, ""), "archived", "")
	f.wantArchived()
}

// Whatever an earlier checked release left behind is neither a reason to refuse
// nor still there afterwards. Finished receipts stay.
func TestArchiveClearsOldReleaseOperations(t *testing.T) {
	for _, state := range []string{"pending", "blocked", "started", "uncertain", "completed"} {
		t.Run(state, func(t *testing.T) {
			f := newArchiveFixture(t)
			id := prepareLinkedRelease(t, f.reg, f.linked)
			if state != "pending" {
				token := commandLifecycleBegin(t, f.reg, id)
				result := map[string]registry.PhaseResult{
					"blocked": {State: "blocked", Code: "failed"}, "uncertain": {State: "uncertain", Code: "unknown"}, "completed": {State: "completed", Code: "ok"},
				}
				if state != "started" {
					if _, err := f.reg.RecordReleasePhase(token, result[state]); err != nil {
						t.Fatal(err)
					}
				}
			}
			f.want(f.archive(""), "archived", "")
			f.wantArchived()
			if op, err := f.reg.GetRelease(id); err != nil || op != nil {
				t.Fatalf("operation: %v %v", op, err)
			}
		})
	}
	t.Run("older registration", func(t *testing.T) {
		f := newArchiveFixture(t)
		raw := fmt.Sprintf(`{"version":2,"allocations":[{"worktree":%q,"project":"lifecycle_fixture","branch":"linked","database":"fixture_linked"}]}`, f.linked)
		f.write(f.reg.Path, raw)
		f.want(f.archive(""), "archived", "")
		f.wantArchived()
	})
	t.Run("unreadable registry", func(t *testing.T) {
		f := newArchiveFixture(t)
		f.write(f.reg.Path, `{"version":99,"allocations":[]}`)
		before := f.state()
		f.want(f.archive(""), "refused", "check_failed")
		if f.state() != before {
			t.Fatal("a refusal changed something")
		}
	})
}

var archiveSteps = []string{"checked", "stopped", "hooked", "moved", "noted", "aside", "unregistered", "deleted", "databases", "hosts", "unregistered row"}

// TestArchiveKilled is the process TestArchiveFinishesAfterAKill kills.
func TestArchiveKilled(t *testing.T) {
	step := os.Getenv("ARCHIVE_KILL_AT")
	if step == "" {
		t.Skip("run by TestArchiveFinishesAfterAKill")
	}
	a := newArchive(false, os.Getenv("ARCHIVE_DISCARD"))
	a.effects = archiveEffects{hostsFile: os.Getenv("ARCHIVE_HOSTS"), stopServer: func(string) (bool, error) { return false, nil }, at: func(at string) {
		if at == step {
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
			select {}
		}
	}}
	a.run(context.Background(), os.Getenv("ARCHIVE_PATH"))
	t.Fatal("never reached " + step)
}

func (f *archiveFixture) killAt(step, discard string) {
	f.t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestArchiveKilled$")
	cmd.Env = append(os.Environ(), "ARCHIVE_KILL_AT="+step, "ARCHIVE_PATH="+f.linked, "ARCHIVE_HOSTS="+f.hosts, "ARCHIVE_DISCARD="+discard)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		f.t.Fatalf("not killed at %s: %v\n%s", step, err, out)
	}
}

func TestArchiveFinishesAfterAKill(t *testing.T) {
	host := "lifecycle-fixture-linked.prt.dev"
	for _, kind := range []string{"clean", "submodule", "discard", "unregistered"} {
		for _, step := range archiveSteps {
			// The other kinds differ only in how the folder goes.
			if kind != "clean" && !slices.Contains([]string{"moved", "aside", "unregistered"}, step) {
				continue
			}
			t.Run(kind+" "+step, func(t *testing.T) {
				f := newArchiveFixture(t)
				f.write(f.hosts, releaseHostsContent(host))
				discard := ""
				switch kind {
				case "submodule":
					f.submodule()
				case "discard":
					f.write(filepath.Join(f.linked, "new"), "agreed")
					discard = f.check().Work.Fingerprint
				case "unregistered":
					if _, err := f.reg.Forget(f.linked); err != nil {
						t.Fatal(err)
					}
				}
				f.killAt(step, discard)
				f.want(f.run(f.linked, true, discard), "ready", "")
				if _, _, err := f.reg.Prune(); err != nil {
					t.Fatal(err)
				}
				f.want(f.archive(discard), "archived", "")
				f.wantArchived()
				if kind != "unregistered" {
					if !strings.Contains(f.read(f.log), "dropdb -w -h db.example.test -p 5999 --if-exists --force -- fixture_linked") || strings.Contains(f.read(f.hosts), host) {
						t.Fatalf("not finished: %s%s", f.read(f.log), f.read(f.hosts))
					}
				}
				f.want(f.archive(discard), "archived", "")
			})
		}
	}
}

// A run killed while the folder was set aside has not finished looking at it.
func TestArchiveKilledBeforeTheLastLookStillKeepsWork(t *testing.T) {
	f := newArchiveFixture(t)
	f.killAt("moved", "")
	f.write(filepath.Join(f.aside()[0], "late"), "work")
	f.want(f.check(), "refused", "uncommitted_changes")
	f.want(f.archive(""), "refused", "uncommitted_changes")
	if f.read(filepath.Join(f.linked, "late")) != "work" {
		t.Fatal("the late file is gone")
	}
}

func TestArchiveCommandAlwaysPrintsOneObject(t *testing.T) {
	f := newArchiveFixture(t)
	old := defaultArchiveEffects
	defaultArchiveEffects = archiveEffects{hostsFile: f.hosts, stopServer: func(string) (bool, error) { return false, nil }}
	t.Cleanup(func() { defaultArchiveEffects = old })
	run := func(args ...string) (map[string]any, error) {
		t.Helper()
		var out bytes.Buffer
		rootCmd.SetOut(&out)
		rootCmd.SetArgs(append([]string{"release"}, args...))
		defer func() {
			rootCmd.SetOut(nil)
			rootCmd.SetArgs(nil)
			for _, name := range []string{"archive", "check", "json", "discard", "force", "drop-db"} {
				flag := releaseCmd.Flags().Lookup(name)
				_ = flag.Value.Set(flag.DefValue)
				flag.Changed = false
			}
		}()
		err := rootCmd.Execute()
		if out.Len() == 0 {
			return nil, err
		}
		decoder := json.NewDecoder(&out)
		var object map[string]any
		if decodeErr := decoder.Decode(&object); decodeErr != nil || decoder.More() {
			t.Fatalf("not one object: %v", decodeErr)
		}
		return object, err
	}
	for _, args := range [][]string{{"--archive"}, {"--archive", "a", "b"}, {"--archive", "--force", f.linked}, {"--archive", f.repo}} {
		if object, err := run(append(args, "--json")...); err == nil || object["status"] != "refused" {
			t.Fatalf("%v: %v %v", args, object, err)
		}
	}
	for _, flag := range []string{"--check", "--json", "--discard=x"} {
		if object, err := run(flag, f.linked); err == nil || object != nil {
			t.Fatalf("%s without --archive: %v %v", flag, object, err)
		}
	}
	for _, args := range [][]string{{"--check"}, nil, nil} {
		object, err := run(append(args, "--archive", "--json", f.linked)...)
		if err != nil || object["reason"] != nil || object["work"] != nil || object["schema"] != float64(1) || len(object) != 6 {
			t.Fatalf("%v: %v %v", args, object, err)
		}
		if warnings, ok := object["warnings"].([]any); !ok || len(warnings) != 0 {
			t.Fatalf("warnings: %v", object)
		}
	}
	f.wantArchived()
}
