package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// ErrNotLinked means the folder is a repository of its own (a primary clone, a
// standalone clone or a submodule), not a linked worktree.
var ErrNotLinked = errors.New("not a linked worktree")

// ErrNoRecord means Git has no record of the worktree any more.
var ErrNoRecord = errors.New("git no longer knows this worktree")

// Linked is a linked worktree whose files are in Dir. Dir differs from the
// place Git has registered while an archive has moved the folder aside, so Git
// is always given both its directories and never left to find them: discovery
// from a moved folder fails for submodules and rewrites the registration.
type Linked struct {
	Dir        string
	Primary    string
	Others     []string // the repository's other linked worktrees
	gitDir     string
	common     string
	registered string
	path       string
}

// OpenLinked opens the linked worktree whose files are in dir and which belongs
// at path. It writes nothing.
func OpenLinked(ctx context.Context, dir, path string) (*Linked, error) {
	dir, path = canonicalMissing(dir), canonicalMissing(path)
	marker := filepath.Join(dir, ".git")
	info, err := os.Lstat(marker)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%s is not the root of a Git worktree", path)
	}
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, ErrNotLinked
	}
	gitDir, err := readGitFile(marker)
	if err != nil {
		return nil, err
	}
	common, err := readPathFile(filepath.Join(gitDir, "commondir"), "")
	if errors.Is(err, fs.ErrNotExist) {
		if _, statErr := os.Stat(filepath.Join(gitDir, "HEAD")); statErr == nil {
			return nil, ErrNotLinked
		}
		return nil, ErrNoRecord
	}
	if err != nil {
		return nil, err
	}
	l := &Linked{Dir: dir, path: path, gitDir: gitDir, common: common}
	at, err := readPathFile(filepath.Join(gitDir, "gitdir"), "")
	if err != nil {
		return nil, fmt.Errorf("git's record of the worktree at %s is unreadable: %w", path, err)
	}
	l.registered = filepath.Dir(at)
	if !samePath(l.registered, path) {
		// A folder moved by hand leaves the old place empty. If it is occupied
		// this folder is a copy, and the record belongs to the original.
		if _, err := os.Lstat(l.registered); !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("git has the worktree at %s registered at %s", path, l.registered)
		}
	}
	entries, err := listWorktrees(ctx, common)
	if err != nil {
		return nil, err
	}
	l.Primary = entries[0]
	for _, entry := range entries[1:] {
		if !samePath(entry, path) && !samePath(entry, l.registered) {
			l.Others = append(l.Others, entry)
		}
	}
	return l, nil
}

// Locked reports a git worktree lock and its reason.
func (l *Linked) Locked() (string, bool, error) {
	reason, err := os.ReadFile(filepath.Join(l.gitDir, "locked"))
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	return strings.TrimSpace(string(reason)), err == nil, err
}

// Registration returns Git's record of the worktree.
func (l *Linked) Registration(ctx context.Context) *Registered {
	// A detached HEAD has no branch, and neither has an unreadable one.
	ref, _ := gitDirs{gitDir: l.gitDir}.run(ctx, "symbolic-ref", "-q", "HEAD")
	branch, _ := strings.CutPrefix(strings.TrimSpace(string(ref)), "refs/heads/")
	return &Registered{ID: filepath.Base(l.gitDir), Path: l.registered, Branch: branch}
}

// Unregister removes Git's record of a worktree whose folder has already left
// the registered place. It is never forced: Git refuses a locked worktree.
func (l *Linked) Unregister(ctx context.Context) error {
	if _, err := os.Lstat(l.registered); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s exists", l.registered)
	}
	_, err := gitDirs{gitDir: l.common}.run(ctx, "worktree", "remove", "--", l.registered)
	return err
}

// UnregisterMissing removes Git's record of a worktree whose folder was deleted
// by something else, unless the record is all that is left of some work: staged
// changes, an interrupted operation, or commits nothing else reaches.
func UnregisterMissing(ctx context.Context, repo, path string) error {
	common, err := commonDir(ctx, repo)
	if err != nil {
		return err
	}
	records, err := os.ReadDir(filepath.Join(common, "worktrees"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, record := range records {
		gitDir := filepath.Join(common, "worktrees", record.Name())
		at, err := readPathFile(filepath.Join(gitDir, "gitdir"), "")
		if err != nil || !samePath(filepath.Dir(at), path) {
			continue
		}
		scan := newWorkScan(ctx, &folderScan{})
		if err := scan.recorded(gitDirs{gitDir: gitDir}); err != nil {
			return err
		}
		if !scan.work.Empty() {
			return errors.New("the record holds work that nothing else has")
		}
		return (&Linked{gitDir: gitDir, common: common, registered: filepath.Dir(at)}).Unregister(ctx)
	}
	return nil
}

// Registered describes one linked worktree as Git has it on record. ID is the
// record's name: it keeps the folder name the worktree was created with, also
// after git worktree move.
type Registered struct{ ID, Path, Branch string }

// RegisteredWorktrees lists the linked worktrees of the repository dir is in.
func RegisteredWorktrees(ctx context.Context, dir string) ([]Registered, error) {
	common, err := commonDir(ctx, dir)
	if err != nil {
		return nil, err
	}
	branches := WorktreeBranches(dir)
	records, err := os.ReadDir(filepath.Join(common, "worktrees"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Registered
	for _, record := range records {
		at, err := readPathFile(filepath.Join(common, "worktrees", record.Name(), "gitdir"), "")
		if err != nil {
			continue
		}
		path, err := filepath.EvalSymlinks(filepath.Dir(at))
		if err != nil {
			continue
		}
		out = append(out, Registered{ID: record.Name(), Path: path, Branch: branches[path]})
	}
	return out, nil
}

func commonDir(ctx context.Context, dir string) (string, error) {
	out, err := gitDirs{workTree: dir}.run(ctx, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(string(out), "\n"), nil
}

func listWorktrees(ctx context.Context, common string) ([]string, error) {
	out, err := gitDirs{gitDir: common}.run(ctx, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, field := range strings.Split(string(out), "\x00") {
		if path, ok := strings.CutPrefix(field, "worktree "); ok {
			paths = append(paths, path)
		}
	}
	if len(paths) == 0 {
		return nil, errors.New("git worktree list returned nothing")
	}
	return paths, nil
}

func samePath(a, b string) bool {
	return canonicalMissing(a) == canonicalMissing(b)
}

// canonicalMissing resolves the parent's symlinks, so a folder that is no longer
// there still compares equal to the place it was registered at.
func canonicalMissing(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	if parent, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
		return filepath.Join(parent, filepath.Base(path))
	}
	return filepath.Clean(path)
}

// readGitFile follows a .git file to the Git directory it names.
func readGitFile(path string) (string, error) {
	gitDir, err := readPathFile(path, "gitdir: ")
	if err != nil {
		return "", err
	}
	return canonicalMissing(gitDir), nil
}

// readPathFile reads a one-line file holding a path, which Git may have written
// relative to the file's own folder.
func readPathFile(file, prefix string) (string, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	path, ok := strings.CutPrefix(strings.TrimRight(string(raw), "\r\n"), prefix)
	if !ok || path == "" {
		return "", fmt.Errorf("invalid Git file %s", file)
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(filepath.Dir(file), path)
	}
	return filepath.Clean(path), nil
}

// gitDirs runs Git against explicit directories. With no gitDir Git finds the
// repository from workTree itself. borrows are the object folders of other
// repositories it needs, which it may name by a place they have left.
type gitDirs struct {
	gitDir, workTree, index string
	borrows                 []string
}

func (g gitDirs) run(ctx context.Context, args ...string) ([]byte, error) {
	out, _, err := g.exec(ctx, nil, args...)
	return out, err
}

// exec runs Git without its optional index refresh, hooks, caches or prompts, so
// asking about a worktree changes nothing in it and reads what is on disk.
func (g gitDirs) exec(ctx context.Context, stdin []byte, args ...string) ([]byte, string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.fsmonitor=false", "-c", "core.untrackedCache=false", "-c", "core.hooksPath=/dev/null"}, args...)...)
	for _, value := range os.Environ() {
		if !strings.HasPrefix(value, "GIT_") && !strings.HasPrefix(value, "LC_ALL=") {
			cmd.Env = append(cmd.Env, value)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1", "LC_ALL=C")
	if len(g.borrows) > 0 {
		cmd.Env = append(cmd.Env, "GIT_ALTERNATE_OBJECT_DIRECTORIES="+strings.Join(g.borrows, string(os.PathListSeparator)))
	}
	cmd.Dir = g.workTree
	if g.gitDir != "" {
		cmd.Env = append(cmd.Env, "GIT_DIR="+g.gitDir)
		if g.workTree == "" {
			// A submodule's repository names its folder in its config, and Git
			// fails if that has moved or is gone.
			g.workTree, cmd.Dir = g.gitDir, g.gitDir
		}
		cmd.Env = append(cmd.Env, "GIT_WORK_TREE="+g.workTree)
	}
	if g.index != "" {
		cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+g.index)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(stdin), &stdout, &stderr
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	said := strings.TrimSpace(stderr.String())
	if err != nil {
		if said != "" {
			err = fmt.Errorf("git %s: %s: %w", args[0], said, err)
		} else {
			err = fmt.Errorf("git %s: %w", args[0], err)
		}
	}
	return stdout.Bytes(), said, err
}
