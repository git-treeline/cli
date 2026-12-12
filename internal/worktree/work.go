package worktree

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

const maxWorkFiles = 50

// Work is what deleting a linked worktree would destroy: changes that are not
// committed and commits that no branch, tag or remote reaches.
type Work struct {
	// Fingerprint covers the content of every changed and untracked file, the
	// index, HEAD, an interrupted operation and the same inside submodules. It
	// does not depend on where the folder is.
	Fingerprint        string
	ChangedFiles       int
	UntrackedFiles     int
	UnreachableCommits int
	Files              []string // at most maxWorkFiles, changed ones first
	Truncated          bool
	InProgress         string // "rebase", "merge" and so on
}

// Uncommitted reports work that was never committed.
func (w Work) Uncommitted() bool {
	return w.ChangedFiles > 0 || w.UntrackedFiles > 0 || w.InProgress != ""
}

// Empty reports that deleting the worktree destroys nothing Git knows about.
// Ignored files are not work.
func (w Work) Empty() bool { return !w.Uncommitted() && w.UnreachableCommits == 0 }

// Work inspects the worktree without changing it. Any doubt is an error, never
// an empty result.
func (l *Linked) Work(ctx context.Context) (Work, error) {
	s := newWorkScan(ctx, &folderScan{dir: l.Dir, path: l.path, submodule: map[string]bool{}, hashed: map[string]bool{}})
	repo := gitDirs{gitDir: l.gitDir, workTree: l.Dir}
	if err := s.recorded(repo); err != nil {
		return Work{}, err
	}
	if err := s.files(repo, "", l.gitDir); err != nil {
		return Work{}, err
	}
	if err := s.repositoriesInside(l.Dir, "", false); err != nil {
		return Work{}, err
	}
	return s.result(), nil
}

// The files that mark an operation Git has stopped in the middle of. Some hold
// work nothing else refers to, such as the stash a rebase will restore.
var inProgress = []struct{ name, operation string }{
	{"rebase-merge", "rebase"}, {"rebase-apply", "rebase"}, {"MERGE_HEAD", "merge"}, {"MERGE_AUTOSTASH", "merge"},
	{"CHERRY_PICK_HEAD", "cherry-pick"}, {"REVERT_HEAD", "revert"}, {"sequencer", "cherry-pick"}, {"BISECT_LOG", "bisect"},
}

type workScan struct {
	ctx                context.Context
	hash               hash.Hash
	work               Work
	changed, untracked map[string]bool
	repositories       map[string]bool // those inside with commits of their own
	folder             *folderScan
}

func newWorkScan(ctx context.Context, folder *folderScan) *workScan {
	return &workScan{ctx: ctx, folder: folder, hash: sha256.New(), changed: map[string]bool{}, untracked: map[string]bool{}, repositories: map[string]bool{}}
}

func (s *workScan) result() Work {
	s.work.ChangedFiles, s.work.UntrackedFiles = len(s.changed), len(s.untracked)
	for _, set := range []map[string]bool{s.changed, s.untracked, s.repositories} {
		names := make([]string, 0, len(set))
		for name := range set {
			names = append(names, name)
		}
		slices.Sort(names)
		s.work.Files = append(s.work.Files, names...)
	}
	if len(s.work.Files) > maxWorkFiles {
		s.work.Files, s.work.Truncated = s.work.Files[:maxWorkFiles], true
	}
	s.work.Fingerprint = hex.EncodeToString(s.hash.Sum(nil))
	return s.work
}

// note adds length-prefixed fields, so no two different inputs hash alike.
func (s *workScan) note(fields ...string) {
	for _, field := range fields {
		_ = binary.Write(s.hash, binary.BigEndian, uint64(len(field)))
		_, _ = io.WriteString(s.hash, field)
	}
}

// recorded covers what Git's own record of the worktree holds, which exists
// also without the folder: staged changes, an interrupted operation and commits.
func (s *workScan) recorded(repo gitDirs) error {
	repo.workTree = ""
	if err := s.recordedChanges(repo); err != nil {
		return err
	}
	_, born, err := s.head(repo)
	if err != nil {
		return err
	}
	tips := []string{"--glob=refs/worktree/*"}
	if born {
		tips = append(tips, "HEAD")
	}
	if _, err := s.commits(repo, append(tips, "--not", "--branches", "--tags", "--remotes", "--not")); err != nil {
		return err
	}
	s.work.ChangedFiles, s.work.UntrackedFiles = len(s.changed), len(s.untracked)
	return s.submoduleRepositories(filepath.Join(repo.gitDir, "modules"))
}

func (s *workScan) recordedChanges(repo gitDirs) error {
	// Staged changes and the index only need the record; a missing folder must
	// not be read as every file deleted.
	repo.workTree = ""
	head, born, err := s.head(repo)
	if err != nil {
		return err
	}
	s.note("head", head)
	index, err := repo.run(s.ctx, "ls-files", "--stage", "-z")
	if err != nil {
		return err
	}
	s.note("index", string(index))
	if born {
		staged, err := repo.run(s.ctx, "diff-index", "--cached", "--name-only", "-z", "--no-renames", "--ignore-submodules=none", "HEAD")
		if err != nil {
			return err
		}
		for _, path := range fields(staged) {
			s.changed[path] = true
		}
	} else {
		for _, entry := range fields(index) {
			_, path, _ := strings.Cut(entry, "\t")
			s.changed[path] = true
		}
	}
	for _, marker := range inProgress {
		path := filepath.Join(repo.gitDir, marker.name)
		if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		s.work.InProgress = marker.operation
		if err := s.content(path, marker.name); err != nil {
			return err
		}
	}
	return nil
}

// head returns where HEAD points and whether there is a commit. A HEAD that
// resolves to nothing is an unborn branch only when the branch does not exist.
func (s *workScan) head(repo gitDirs) (string, bool, error) {
	ref, attached, err := s.optional(repo, "symbolic-ref", "-q", "HEAD")
	if err != nil {
		return "", false, err
	}
	commit, born, err := s.optional(repo, "rev-parse", "--verify", "-q", "HEAD^{commit}")
	if err != nil {
		return "", false, err
	}
	if !born {
		if !attached {
			return "", false, errors.New("HEAD cannot be read")
		}
		if _, exists, err := s.optional(repo, "show-ref", "--verify", "--quiet", strings.TrimSpace(ref)); err != nil || exists {
			return "", false, errors.Join(errors.New("HEAD cannot be read"), err)
		}
	}
	return ref + commit, born, nil
}

// optional runs a query that answers "no" with exit status 1.
func (s *workScan) optional(repo gitDirs, args ...string) (string, bool, error) {
	out, err := repo.run(s.ctx, args...)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return "", false, nil
	}
	return string(out), err == nil, err
}

// commits counts what rev-list finds. Further revisions come on its input.
func (s *workScan) commits(repo gitDirs, args []string, revisions ...string) (int, error) {
	out, _, err := repo.exec(s.ctx, []byte(strings.Join(revisions, "\n")), append(append([]string{"rev-list"}, args...), "--stdin")...)
	if err != nil {
		return 0, err
	}
	count := bytes.Count(out, []byte{'\n'})
	if count > 0 {
		s.note("commits", string(out))
		s.work.UnreachableCommits += count
	}
	return count, nil
}

// submoduleRepositories finds the repositories of this worktree's submodules,
// which Git keeps in the worktree's own record and deletes with it. That
// includes their branches and stashes, so only what came from a remote is safe.
func (s *workScan) submoduleRepositories(dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if _, err := os.Stat(filepath.Join(path, "HEAD")); err == nil {
			if err := s.ownSubmodule(path); err != nil {
				return err
			}
			path = filepath.Join(path, "modules")
		}
		if err := s.submoduleRepositories(path); err != nil {
			return err
		}
	}
	return nil
}

func (s *workScan) ownSubmodule(gitDir string) error {
	repo, _ := s.repository(gitDir, "")
	return s.ownCommits(repo)
}

// ownCommits counts the commits of a repository that is deleted as a whole:
// those nothing shows to have come from a remote or to have been sent to one.
func (s *workScan) ownCommits(repo gitDirs) error {
	head, born, err := s.head(repo)
	if err != nil {
		return err
	}
	var tips []string
	if born {
		lines := strings.Fields(head)
		tips = append(tips, lines[len(lines)-1])
	}
	if _, stashed, err := s.optional(repo, "rev-parse", "--verify", "-q", "refs/stash"); err != nil {
		return err
	} else if stashed {
		out, err := repo.run(s.ctx, "log", "-g", "--format=%H", "refs/stash")
		if err != nil {
			return err
		}
		tips = append(tips, strings.Fields(string(out))...)
	}
	made, err := madeHere(repo)
	if err != nil {
		return err
	}
	if len(made) > 0 {
		// Commits made here that only a tag keeps.
		tags, err := s.taggedCommits(repo)
		if err != nil {
			return err
		}
		tagged, err := s.existing(repo, tags, func(commit string) bool { return made[commit] })
		if err != nil {
			return err
		}
		tips = append(tips, tagged...)
	}
	remotes, err := repo.run(s.ctx, "remote")
	if err != nil {
		return err
	}
	if len(remotes) == 0 {
		_, err := s.commits(repo, []string{"--branches", "--tags"}, tips...)
		return err
	}
	// The second --not ends the first, which older Git applies to stdin too.
	args := []string{"--branches", "--not", "--remotes", "--not"}
	// Looked up only when a remote branch does not already cover everything.
	before := *s
	before.hash = sha256.New()
	if count, err := before.commits(repo, args, tips...); err != nil || count == 0 {
		return err
	}
	fetched, err := s.fetched(repo, made)
	if err != nil {
		return err
	}
	for _, commit := range fetched {
		tips = append(tips, "^"+commit)
	}
	_, err = s.commits(repo, args, tips...)
	return err
}

// files covers the folder itself: changed and untracked files, then submodules.
// record is the worktree's own Git directory.
func (s *workScan) files(repo gitDirs, prefix, record string) error {
	repo, hidden, err := s.revealHidden(repo)
	if err != nil {
		return err
	}
	if repo.index != "" {
		defer func() { _ = os.RemoveAll(filepath.Dir(repo.index)) }()
	}
	// Submodules are inspected below: Git cannot do it in a moved folder.
	status, said, err := repo.exec(s.ctx, nil, "status", "--porcelain=v2", "-z", "--untracked-files=all", "--no-renames", "--ignore-submodules=all")
	if err != nil {
		return err
	}
	// Git exits 0 when it could not read a folder, and only says so.
	if complaint := gitComplaint(said); complaint != "" {
		return fmt.Errorf("git status: %s", complaint)
	}
	for _, entry := range fields(status) {
		// Ordinary entries have 8 fields before the path, unmerged ones 10.
		skip, set := map[byte]int{'1': 8, 'u': 10, '?': 1}[entry[0]], s.changed
		parts := strings.SplitN(entry, " ", skip+1)
		if skip == 0 || len(parts) != skip+1 {
			return errors.New("git status: unexpected output")
		}
		if entry[0] == '?' {
			set = s.untracked
		}
		path := parts[skip]
		set[prefix+path] = true
		if strings.HasSuffix(path, "/") {
			s.folder.hashed[filepath.Join(repo.workTree, path)] = true
		}
		s.note("status", strings.Join(parts[:skip], " "))
		if err := s.content(filepath.Join(repo.workTree, path), prefix+path); err != nil {
			return err
		}
	}
	index, err := repo.run(s.ctx, "ls-files", "--stage", "-z")
	if err != nil {
		return err
	}
	for _, entry := range fields(index) {
		meta, path, _ := strings.Cut(entry, "\t")
		if mode, rest, _ := strings.Cut(meta, " "); mode == "160000" {
			commit, _, _ := strings.Cut(rest, " ")
			if err := s.submodule(repo, prefix, path, commit, record, hidden[path]); err != nil {
				return err
			}
		}
	}
	return nil
}

// revealHidden returns repo with a temporary index in which files marked
// assume-unchanged or skip-worktree are ordinary files again. Git hides edits to
// such files from status, and deletes them without a word.
func (s *workScan) revealHidden(repo gitDirs) (gitDirs, map[string]bool, error) {
	listed, err := repo.run(s.ctx, "ls-files", "-v", "-z")
	if err != nil {
		return repo, nil, err
	}
	hidden := map[string]bool{}
	var reveal []byte
	for _, entry := range fields(listed) {
		tag, path, _ := strings.Cut(entry, " ")
		if tag == "" || tag[0] != 'S' && (tag[0] < 'a' || tag[0] > 'z') {
			continue
		}
		hidden[path] = true
		// A sparse checkout leaves files out on purpose.
		if _, err := os.Lstat(filepath.Join(repo.workTree, path)); err == nil || tag[0] == 'h' {
			reveal = append(append(reveal, path...), 0)
		}
	}
	if len(reveal) == 0 {
		return repo, hidden, nil
	}
	index, err := os.ReadFile(filepath.Join(repo.gitDir, "index"))
	if err != nil {
		return repo, nil, err
	}
	dir, err := os.MkdirTemp("", "gtl-index-")
	if err != nil {
		return repo, nil, err
	}
	repo.index = filepath.Join(dir, "index")
	err = os.WriteFile(repo.index, index, 0o600)
	for _, flag := range []string{"--no-assume-unchanged", "--no-skip-worktree"} {
		if err == nil {
			_, _, err = repo.exec(s.ctx, reveal, "update-index", "-z", flag, "--stdin")
		}
	}
	if err != nil {
		_ = os.RemoveAll(dir)
		return repo, nil, err
	}
	return repo, hidden, nil
}

func (s *workScan) submodule(parent gitDirs, prefix, path, commit, record string, hidden bool) error {
	dir, name := filepath.Join(parent.workTree, path), prefix+path
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) && hidden {
		return nil
	}
	if errors.Is(err, fs.ErrNotExist) || err == nil && !info.IsDir() {
		s.changed[name] = true
		return s.content(dir, name)
	}
	if err != nil {
		return err
	}
	marker := filepath.Join(dir, ".git")
	gitDir := marker
	if info, err := os.Lstat(marker); err == nil && !info.IsDir() {
		if gitDir, err = s.readGitFile(marker); err != nil {
			return err
		}
	}
	if _, err := os.Stat(filepath.Join(gitDir, "HEAD")); errors.Is(err, fs.ErrNotExist) {
		// Not checked out. Git reports nothing for files put in its place.
		s.folder.hashed[dir] = true
		return s.unknownFiles(dir, name)
	} else if err != nil {
		return err
	}
	s.folder.submodule[dir] = true
	repo, _ := s.repository(gitDir, dir)
	head, _, err := s.head(repo)
	if err != nil {
		return err
	}
	if !strings.HasSuffix(strings.TrimSpace(head), commit) {
		s.changed[name] = true
	}
	s.note("submodule", name, head)
	staged := newWorkScan(s.ctx, s.folder)
	if err := staged.recorded(repo); err != nil {
		return err
	}
	for path := range staged.changed {
		s.changed[name+"/"+path] = true
	}
	if staged.work.InProgress != "" {
		s.work.InProgress = staged.work.InProgress
	}
	s.note(hex.EncodeToString(staged.hash.Sum(nil)))
	// A submodule repository inside the record was counted with it; one inside
	// the folder goes with the folder.
	if !within(gitDir, record) {
		if within(gitDir, dir) {
			if err := s.ownCommits(repo); err != nil {
				return err
			}
			if err := s.submoduleRepositories(filepath.Join(gitDir, "modules")); err != nil {
				return err
			}
		} else {
			s.work.UnreachableCommits += staged.work.UnreachableCommits
		}
	}
	return s.files(repo, name+"/", record)
}

func (s *workScan) unknownFiles(dir, name string) error {
	return filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		s.untracked[name+"/"+rel] = true
		return s.content(path, name+"/"+rel)
	})
}

// content notes what is at path: a file's bytes, a link's target, or everything
// below a folder, which Git lists as one entry when it is a repository itself.
func (s *workScan) content(path, name string) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		s.note("absent", name)
		return nil
	}
	if err != nil {
		return err
	}
	s.note("content", name, info.Mode().String())
	switch {
	case info.IsDir():
		entries, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := s.content(filepath.Join(path, entry.Name()), name+"/"+entry.Name()); err != nil {
				return err
			}
		}
	case info.Mode()&fs.ModeSymlink != 0:
		target, err := os.Readlink(path)
		if err != nil {
			return err
		}
		s.note(target)
	case info.Mode().IsRegular():
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		// The descriptor is read-only; the copy's result decides.
		defer func() { _ = file.Close() }()
		sum := sha256.New()
		if _, err := io.Copy(sum, file); err != nil {
			return err
		}
		s.note(hex.EncodeToString(sum.Sum(nil)))
	}
	return nil
}

func fields(out []byte) []string {
	if len(out) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
}

func within(path, dir string) bool {
	return path == dir || strings.HasPrefix(path, dir+string(filepath.Separator))
}
