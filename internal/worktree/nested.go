package worktree

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// InsideError means deleting the folder would break a worktree that is not the
// one being looked at. No agreement about this worktree's files covers that.
type InsideError struct{ Reason string }

func (e *InsideError) Error() string { return e.Reason }

// folderScan is what the scans of one worktree share.
type folderScan struct {
	dir, path string          // where the files are, and where they belong
	submodule map[string]bool // folders inspected as submodules
	hashed    map[string]bool // folders whose every file is already counted
}

// place turns a path below the worktree's own place into where it is now. Git
// writes such paths into .git files and object alternates, and they are wrong
// while the folder is set aside.
func (f *folderScan) place(path string) string {
	if f.path != "" && f.dir != f.path && within(path, f.path) {
		return f.dir + strings.TrimPrefix(path, f.path)
	}
	return path
}

// repositoriesInside looks in every folder, whatever Git ignores, for other
// repositories: Git does not mention those in an ignored folder, and deletes
// them. Symbolic links are not followed; the deletion does not follow them
// either. counted says that every file here is already work.
func (s *workScan) repositoriesInside(dir, name string, counted bool) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // a cache being tidied while we look
	}
	if err != nil {
		return err
	}
	counted = counted || s.folder.hashed[dir]
	if name != "" && slices.ContainsFunc(entries, func(e fs.DirEntry) bool { return e.Name() == ".git" }) {
		if err := s.nested(dir, name, counted, len(entries) == 1); err != nil {
			return err
		}
	}
	for _, entry := range entries {
		if entry.IsDir() && entry.Name() != ".git" {
			if err := s.repositoriesInside(filepath.Join(dir, entry.Name()), filepath.Join(name, entry.Name()), counted); err != nil {
				return err
			}
		}
	}
	return nil
}

// nested looks at one repository below the worktree. empty says that there is
// nothing in its folder but the repository.
func (s *workScan) nested(dir, name string, counted, empty bool) error {
	marker := filepath.Join(dir, ".git")
	fail := func(err error) error { return fmt.Errorf("the repository in %s: %w", name, err) }
	info, err := os.Stat(marker)
	if err != nil {
		return fail(err)
	}
	gitDir := canonicalMissing(marker)
	if !info.IsDir() {
		if gitDir, err = s.readGitFile(marker); err != nil {
			return fail(err)
		}
	}
	_, commonErr := os.Stat(filepath.Join(gitDir, "commondir"))
	if commonErr == nil || !info.IsDir() && filepath.Base(filepath.Dir(gitDir)) == "worktrees" {
		return &InsideError{"Another worktree is inside this one: " + name + ". Archive or move it first."}
	}
	if counted || s.folder.submodule[dir] {
		return nil
	}
	if _, err := os.Stat(filepath.Join(gitDir, "objects")); gone(err) {
		// Without objects there is no repository: an empty .git folder, or the
		// pointer of a submodule that was published as part of a package.
		if info.IsDir() || filepath.Base(filepath.Dir(gitDir)) == "modules" || strings.Contains(gitDir, "/modules/") {
			return nil
		}
		return fail(fmt.Errorf("%s is missing", gitDir))
	} else if err != nil {
		return fail(err)
	}
	if within(gitDir, s.folder.dir) {
		records, err := filepath.Glob(filepath.Join(globLiteral(gitDir), "worktrees", "*", "gitdir"))
		if err != nil {
			return fail(err)
		}
		for _, record := range records {
			at, err := readPathFile(record, "")
			if err != nil {
				return fail(err)
			}
			if at = s.folder.place(at); exists(at) && !within(canonicalMissing(at), s.folder.dir) {
				return &InsideError{"The repository in " + name + " is inside this worktree, and has a worktree of its own at " + filepath.Dir(at) + ". Archive or move that first."}
			}
		}
	}

	clone := newWorkScan(s.ctx, s.folder)
	repo, borrowed := s.repository(gitDir, dir)
	if borrowed != "" {
		// Package managers keep the objects in a cache that can be cleared. A
		// checkout that only ever borrowed cannot hold a commit of its own.
		if clean, err := clone.untouchedCheckout(repo); err == nil && clean {
			return nil
		}
		return fail(fmt.Errorf("its objects are in %s, which is missing", borrowed))
	}
	if within(gitDir, s.folder.dir) {
		if err := clone.ownCommits(repo); err != nil {
			return fail(err)
		}
		if err := clone.submoduleRepositories(filepath.Join(gitDir, "modules")); err != nil {
			return fail(err)
		}
	}
	// Without an index nothing was ever checked out, as after clone
	// --no-checkout, and Git would call every file deleted.
	if exists(filepath.Join(gitDir, "index")) || !empty {
		if err := clone.recordedChanges(repo); err != nil {
			return fail(err)
		}
		if err := clone.files(repo, "", gitDir); err != nil {
			return fail(err)
		}
	}
	work := clone.result()
	if work.Empty() {
		return nil
	}
	s.note("repository", name, work.Fingerprint)
	for path := range clone.changed {
		s.changed[name+"/"+path] = true
	}
	for path := range clone.untracked {
		s.untracked[name+"/"+path] = true
	}
	if work.UnreachableCommits > 0 || work.InProgress != "" {
		s.repositories[name+"/"] = true
	}
	s.work.UnreachableCommits += work.UnreachableCommits
	if work.InProgress != "" {
		s.work.InProgress = work.InProgress
	}
	return nil
}

// repository prepares access to a repository below the worktree. Objects it
// borrows from elsewhere below the worktree are found where they are now;
// missing names a place it borrows from that does not exist.
func (s *workScan) repository(gitDir, workTree string) (repo gitDirs, missing string) {
	repo = gitDirs{gitDir: gitDir, workTree: workTree}
	seen := map[string]bool{}
	var follow func(objects string)
	follow = func(objects string) {
		raw, err := os.ReadFile(filepath.Join(objects, "info", "alternates"))
		if err != nil {
			return
		}
		for _, line := range strings.Split(string(raw), "\n") {
			if line == "" || line[0] == '#' {
				continue
			}
			at := line
			if !filepath.IsAbs(at) {
				at = filepath.Join(objects, at)
			}
			at = s.folder.place(at)
			if seen[at] {
				continue
			}
			seen[at] = true
			if !exists(at) {
				missing = at
				continue
			}
			repo.borrows = append(repo.borrows, at)
			follow(at)
		}
	}
	follow(filepath.Join(gitDir, "objects"))
	return repo, missing
}

// untouchedCheckout reports that a checkout has no objects of its own and files
// that match its index. It needs no objects to tell.
func (s *workScan) untouchedCheckout(repo gitDirs) (bool, error) {
	own := false
	err := filepath.WalkDir(filepath.Join(repo.gitDir, "objects"), func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && filepath.Base(filepath.Dir(path)) != "info" {
			own = true
			return fs.SkipAll
		}
		return err
	})
	if err != nil || own {
		return false, err
	}
	for _, marker := range inProgress {
		if exists(filepath.Join(repo.gitDir, marker.name)) {
			return false, nil
		}
	}
	repo, _, err = s.revealHidden(repo)
	if err != nil {
		return false, err
	}
	if repo.index != "" {
		defer func() { _ = os.RemoveAll(filepath.Dir(repo.index)) }()
	}
	for _, args := range [][]string{{"diff-files", "--name-only", "--ignore-submodules=none"}, {"ls-files", "--others", "--exclude-standard"}} {
		out, said, err := repo.exec(s.ctx, nil, args...)
		if err != nil || len(out) > 0 || gitComplaint(said) != "" {
			return false, err
		}
	}
	return true, nil
}

// fetched returns what rev-list should leave out because it came from
// elsewhere although no remote branch reaches it: the oldest commits of a
// shallow clone, whatever was last fetched by name, and tags. made lists the
// commits HEAD's log says were made here, which a tag does not prove fetched.
func (s *workScan) fetched(repo gitDirs, made map[string]bool) ([]string, error) {
	var names []string
	for _, file := range []string{"shallow", "FETCH_HEAD"} {
		raw, err := os.ReadFile(filepath.Join(repo.gitDir, file))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		for _, line := range strings.Split(string(raw), "\n") {
			if name, _, _ := strings.Cut(line, "\t"); name != "" {
				names = append(names, name)
			}
		}
	}
	tags, err := s.taggedCommits(repo)
	if err != nil {
		return nil, err
	}
	names = append(names, tags...)
	return s.existing(repo, names, func(commit string) bool { return !made[commit] })
}

func (s *workScan) taggedCommits(repo gitDirs) ([]string, error) {
	out, err := repo.run(s.ctx, "for-each-ref", "--format=%(objectname)", "refs/tags")
	return strings.Fields(string(out)), err
}

// existing resolves names to the commits this repository has.
func (s *workScan) existing(repo gitDirs, names []string, want func(string) bool) ([]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	out, _, err := repo.exec(s.ctx, []byte(strings.Join(names, "^{commit}\n")+"^{commit}\n"), "cat-file", "--batch-check=%(objecttype) %(objectname)")
	if err != nil {
		return nil, err
	}
	var commits []string
	for _, line := range strings.Split(string(out), "\n") {
		if commit, ok := strings.CutPrefix(line, "commit "); ok && want(commit) {
			commits = append(commits, commit)
		}
	}
	return commits, nil
}

// madeHere reads from HEAD's log which commits were made in this repository,
// rather than checked out or cloned.
func madeHere(repo gitDirs) (map[string]bool, error) {
	raw, err := os.ReadFile(filepath.Join(repo.gitDir, "logs", "HEAD"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	made := map[string]bool{}
	for _, line := range strings.Split(string(raw), "\n") {
		who, what, _ := strings.Cut(line, "\t")
		ids := strings.SplitN(who, " ", 3)
		if len(ids) < 3 || strings.HasSuffix(what, ": Fast-forward") ||
			slices.ContainsFunc([]string{"checkout: ", "clone: ", "reset: "}, func(p string) bool { return strings.HasPrefix(what, p) }) {
			continue
		}
		made[ids[1]] = true
	}
	return made, nil
}

func (s *workScan) readGitFile(marker string) (string, error) {
	gitDir, err := readGitFile(marker)
	return s.folder.place(gitDir), err
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return !gone(err)
}

// gone also covers a path below something that is a file.
func gone(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// globLiteral escapes a path for filepath.Glob.
func globLiteral(path string) string {
	return strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`).Replace(path)
}

// gitComplaint returns the first line in which Git says it could not read
// something. Filter programs such as git-lfs write to the same place, without
// Git's prefixes. An object folder Git was told about elsewhere is no loss: the
// objects that matter are looked up, and fail if they are missing.
func gitComplaint(said string) string {
	for _, line := range strings.Split(said, "\n") {
		if strings.HasPrefix(line, "error: object directory ") || strings.HasPrefix(line, "error: unable to normalize alternate object path") {
			continue
		}
		if strings.HasPrefix(line, "warning: ") || strings.HasPrefix(line, "error: ") || strings.HasPrefix(line, "fatal: ") {
			return line
		}
	}
	return ""
}
