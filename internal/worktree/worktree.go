// Package worktree provides git worktree operations including creation,
// branch detection, and repository inspection. It wraps git CLI commands
// for worktree management and merged branch detection.
package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/git-treeline/cli/internal/process"
)

// ErrNotRepository indicates that a path is outside any Git repository.
var ErrNotRepository = errors.New("not a git repository")

// gitRun executes a git command in dir and returns trimmed stdout.
// On failure, the error includes the git subcommand and trimmed stderr.
// LC_ALL=C forces English messages so callers (e.g. IsDivergedPull) can
// match on them regardless of the user's locale.
func gitRun(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	if err != nil {
		detail := strings.TrimSpace(string(out))
		if detail != "" {
			return "", fmt.Errorf("git %s: %s", args[0], detail)
		}
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return strings.TrimSpace(string(out)), nil
}

// gitOutput executes a git command in dir and returns stdout only (no stderr).
// Returns "" and nil on failure for queries where absence is not an error.
func gitOutput(dir string, args ...string) string {
	return gitOutputContext(context.Background(), dir, args...)
}

// gitOutputContext is gitOutput bounded by ctx: when ctx ends the git child is
// killed and "" is returned, so a worktree on a hung mount or holding a stale
// lock can't block the caller or leave an orphaned git behind.
func gitOutputContext(ctx context.Context, dir string, args ...string) string {
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	// Bounds Wait after a kill if a grandchild is still holding the pipe.
	cmd.WaitDelay = time.Second
	if ctx.Done() == nil {
		out, err := cmd.Output()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(out))
	}

	// Cancellable callers get a process group so git's own descendants (hooks,
	// helpers) die with it. Plain gitOutput keeps the default group so terminal
	// signals still reach the child directly.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}

	// Start explicitly rather than via Output so the child's pid can be
	// recorded before it runs: that window is exactly when a SIGKILL to us
	// would orphan it, and the record is what lets the next run reap it.
	var buf bytes.Buffer
	cmd.Stdout = &buf
	if err := cmd.Start(); err != nil {
		return ""
	}
	// Setpgid makes the child its own group leader, so pgid == pid.
	process.TrackerFrom(ctx).Add(cmd.Process.Pid)
	if err := cmd.Wait(); err != nil {
		return ""
	}
	return strings.TrimSpace(buf.String())
}

// gitCheck runs a git command and returns true if it exits 0.
func gitCheck(dir string, args ...string) bool {
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	return cmd.Run() == nil
}

// RepoRoot returns the top-level directory of the current Git worktree.
// It returns an error when Git cannot resolve a repository from path.
func RepoRoot(path string) (string, error) {
	root, err := gitRun(path, "rev-parse", "--show-toplevel")
	if err != nil {
		if strings.Contains(err.Error(), "not a git repository") {
			return "", fmt.Errorf("%w: %v", ErrNotRepository, err)
		}
		return "", err
	}
	if root == "" {
		return "", fmt.Errorf("git rev-parse returned an empty repository root")
	}
	return root, nil
}

// RepoRootStrict preserves path whitespace for execution admission. Git emits
// one terminating newline; additional whitespace can belong to the directory.
func RepoRootStrict(path string) (string, error) {
	cmd := exec.Command("git", "rev-parse", "--show-toplevel")
	cmd.Dir = path
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("resolving Git worktree root: %w", err)
	}
	if !bytes.HasSuffix(out, []byte{'\n'}) {
		return "", fmt.Errorf("invalid Git worktree root output")
	}
	root := string(out[:len(out)-1])
	if !filepath.IsAbs(root) || !utf8.ValidString(root) || strings.ContainsRune(root, 0) {
		return "", fmt.Errorf("invalid Git worktree root path")
	}
	return root, nil
}

// DetectRepoRoot returns the top-level directory of the current git worktree.
// Falls back to the given path if detection fails.
func DetectRepoRoot(path string) string {
	return DetectRepoRootContext(context.Background(), path)
}

// DetectRepoRootContext is DetectRepoRoot bounded by ctx.
func DetectRepoRootContext(ctx context.Context, path string) string {
	root := gitOutputContext(ctx, path, "rev-parse", "--show-toplevel")
	if root == "" {
		return path
	}
	return root
}

// RepoNameFromRemote returns the repo basename from the `origin` remote URL
// (e.g. "fitter" from "git@github.com:acme/fitter.git" or
// "https://gitlab.com/group/sub/fitter"). Returns "" when there's no origin
// remote or the URL can't be parsed.
func RepoNameFromRemote(repoPath string) string {
	url := gitOutput(repoPath, "remote", "get-url", "origin")
	return parseRepoNameFromURL(url)
}

// RepoSlugFromRemote returns the "owner/name" identity from the `origin`
// remote URL (e.g. "acme/fitter" from "git@github.com:acme/fitter.git" or
// "https://github.com/acme/fitter"). This is the durable repo identity used to
// key cross-worktree relationships. Returns "" when there's no origin remote
// or the URL can't be parsed into at least owner/name.
func RepoSlugFromRemote(repoPath string) string {
	return RepoSlugFromRemoteContext(context.Background(), repoPath)
}

// RepoSlugFromRemoteContext is RepoSlugFromRemote bounded by ctx.
func RepoSlugFromRemoteContext(ctx context.Context, repoPath string) string {
	url := gitOutputContext(ctx, repoPath, "remote", "get-url", "origin")
	return parseRepoSlugFromURL(url)
}

// parseRepoSlugFromURL extracts the last two path segments ("owner/name") from
// a git remote URL, stripping scheme, host, userinfo, and a trailing ".git".
// Returns "" when fewer than two segments are present.
func parseRepoSlugFromURL(url string) string {
	url = strings.TrimSpace(url)
	if url == "" {
		return ""
	}
	// Strip the host/userinfo prefix. For scheme URLs this trims "https://host"
	// or "ssh://git@host"; for scp-style "git@host:path" it trims "git@host".
	if i := strings.Index(url, "://"); i >= 0 {
		url = url[i+3:]
		if j := strings.Index(url, "/"); j >= 0 {
			url = url[j+1:]
		}
	} else if i := strings.Index(url, ":"); i >= 0 {
		url = url[i+1:]
	}
	url = strings.Trim(url, "/")
	url = strings.TrimSuffix(url, ".git")
	segments := strings.Split(url, "/")
	if len(segments) < 2 {
		return ""
	}
	return strings.Join(segments[len(segments)-2:], "/")
}

func parseRepoNameFromURL(url string) string {
	url = strings.TrimSpace(url)
	if url == "" {
		return ""
	}
	// Strip the host/userinfo prefix. For scheme URLs this trims "https://host"
	// or "ssh://git@host"; for scp-style "git@host:path" it trims "git@host".
	if i := strings.Index(url, "://"); i >= 0 {
		url = url[i+3:]
		if j := strings.Index(url, "/"); j >= 0 {
			url = url[j+1:]
		}
	} else if i := strings.Index(url, ":"); i >= 0 {
		url = url[i+1:]
	}
	url = strings.TrimRight(url, "/")
	if i := strings.LastIndex(url, "/"); i >= 0 {
		url = url[i+1:]
	}
	return strings.TrimSuffix(url, ".git")
}

// Create adds a git worktree at path. If newBranch is true, it creates a new
// branch from base. Otherwise it checks out an existing branch.
func Create(path, branch string, newBranch bool, base string) error {
	return CreateInRepo("", path, branch, newBranch, base)
}

// CreateOptions controls behavior scoped to the git worktree add process.
type CreateOptions struct {
	DeferSetup bool
}

// CreateWithOptions adds a git worktree with command-scoped behavior.
func CreateWithOptions(path, branch string, newBranch bool, base string, opts CreateOptions) error {
	return createInRepoWithOptions("", path, branch, newBranch, base, opts)
}

// CreateInRepo adds a git worktree using repoPath as the repository context.
// Unlike Create, it never falls back to the process working directory.
func CreateInRepo(repoPath, path, branch string, newBranch bool, base string) error {
	return createInRepoWithOptions(repoPath, path, branch, newBranch, base, CreateOptions{})
}

func createInRepoWithOptions(repoPath, path, branch string, newBranch bool, base string, opts CreateOptions) error {
	args := []string{"worktree", "add"}
	if newBranch {
		args = append(args, path, "-b", branch)
		if base != "" {
			args = append(args, base)
		}
	} else {
		args = append(args, path, branch)
	}

	return gitRunWithDeferredSetup(repoPath, args, opts.DeferSetup)
}

func gitRunWithDeferredSetup(repoPath string, args []string, deferSetup bool) error {
	if !deferSetup {
		_, err := gitRun(repoPath, args...)
		return err
	}

	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locating gtl executable: %w", err)
	}
	shimDir, err := os.MkdirTemp("", "gtl-defer-setup-")
	if err != nil {
		return fmt.Errorf("creating gtl hook shim: %w", err)
	}
	defer func() { _ = os.RemoveAll(shimDir) }()
	// Legacy hooks call gtl by name. Put this executable first so an older gtl
	// elsewhere on PATH cannot miss GTL_DEFER_SETUP and perform setup anyway.
	if err := os.Symlink(executable, filepath.Join(shimDir, "gtl")); err != nil {
		return fmt.Errorf("creating gtl hook shim: %w", err)
	}

	cmd := exec.Command("git", args...)
	if repoPath != "" {
		cmd.Dir = repoPath
	}
	cmd.Env = append(os.Environ(),
		"LC_ALL=C",
		"GTL_DEFER_SETUP=1",
		"PATH="+shimDir+string(os.PathListSeparator)+os.Getenv("PATH"),
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		detail := strings.TrimSpace(string(out))
		if detail != "" {
			return fmt.Errorf("git %s: %s", args[0], detail)
		}
		return fmt.Errorf("git %s: %w", args[0], err)
	}
	return nil
}

// BranchExists checks whether a branch exists locally or as a remote tracking ref.
func BranchExists(branch string) bool {
	return BranchExistsInRepo("", branch)
}

// BranchExistsInRepo checks for a branch in repoPath without consulting cwd.
func BranchExistsInRepo(repoPath, branch string) bool {
	return gitCheck(repoPath, "show-ref", "--verify", "--quiet", "refs/heads/"+branch) ||
		gitCheck(repoPath, "show-ref", "--verify", "--quiet", "refs/remotes/origin/"+branch)
}

// Fetch fetches a branch from the given remote.
func Fetch(remote, branch string) error {
	return FetchInRepo("", remote, branch)
}

// FetchInRepo fetches a branch from remote in repoPath without consulting cwd.
func FetchInRepo(repoPath, remote, branch string) error {
	_, err := gitRun(repoPath, "fetch", remote, branch)
	return err
}

// Pull runs `git pull --ff-only <remote> <branch>` in dir, fast-forwarding
// the checked-out branch to match the remote without creating a merge
// commit. Use IsDivergedPull to distinguish a genuine divergence (caller
// should warn and let the user resolve manually) from other failures (no
// remote, network, etc.).
func Pull(dir, remote, branch string) error {
	_, err := gitRun(dir, "pull", "--ff-only", remote, branch)
	return err
}

// IsDivergedPull reports whether a Pull error is because the local and
// remote branches have diverged (fast-forward not possible), as opposed to
// some other failure.
func IsDivergedPull(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "Not possible to fast-forward")
}

// FindWorktreeForBranch returns the path of an existing worktree that has
// the given branch checked out, or empty string if none.
func FindWorktreeForBranch(branch string) string {
	return FindWorktreeForBranchInRepo("", branch)
}

// FindWorktreeForBranchInRepo returns an existing worktree for branch in
// repoPath without consulting cwd.
func FindWorktreeForBranchInRepo(repoPath, branch string) string {
	out := gitOutput(repoPath, "worktree", "list", "--porcelain")
	if out == "" {
		return ""
	}

	var currentPath string
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "worktree ") {
			currentPath = strings.TrimPrefix(line, "worktree ")
		}
		if line == "branch refs/heads/"+branch {
			return currentPath
		}
	}
	return ""
}

// DiscoverWorktreeTargets resolves the primary root and an optional existing
// branch root from one successful query. Admission callers must distinguish an
// absent branch from failed or ambiguous discovery; legacy readers remain
// unchanged.
func DiscoverWorktreeTargets(repoPath, branch string) (string, string, error) {
	out, err := gitRun(repoPath, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return "", "", err
	}
	return parseWorktreeTargets(out, branch)
}

func parseWorktreeTargets(out, branch string) (string, string, error) {
	invalid := func() (string, string, error) {
		return "", "", fmt.Errorf("invalid or ambiguous git worktree discovery")
	}
	if !utf8.ValidString(out) || !strings.HasSuffix(out, "\x00\x00") {
		return invalid()
	}
	var main, target string
	paths, branches := map[string]bool{}, map[string]bool{}
	for _, record := range strings.Split(strings.TrimSuffix(out, "\x00\x00"), "\x00\x00") {
		fields := strings.Split(record, "\x00")
		if !strings.HasPrefix(fields[0], "worktree ") {
			return invalid()
		}
		path := strings.TrimPrefix(fields[0], "worktree ")
		if !filepath.IsAbs(path) || len(path) > 4096 || paths[path] {
			return invalid()
		}
		paths[path] = true
		values := map[string]string{}
		for _, field := range fields[1:] {
			key, value, hasValue := strings.Cut(field, " ")
			if _, duplicate := values[key]; duplicate {
				return invalid()
			}
			switch key {
			case "HEAD":
				if !hasValue || len(value) != 40 && len(value) != 64 || strings.Trim(value, "0123456789abcdef") != "" {
					return invalid()
				}
			case "branch":
				if !strings.HasPrefix(value, "refs/heads/") || len(value) == len("refs/heads/") || branches[value] {
					return invalid()
				}
				branches[value] = true
			case "detached", "bare":
				if hasValue {
					return invalid()
				}
			case "locked", "prunable":
			default:
				return invalid()
			}
			values[key] = value
		}
		_, bare := values["bare"]
		_, detached := values["detached"]
		_, hasBranch := values["branch"]
		if bare && (main != "" || values["HEAD"] != "" || detached || hasBranch) {
			return invalid()
		}
		if !bare && (values["HEAD"] == "" || detached == hasBranch) {
			return invalid()
		}
		if main == "" {
			main = path
		}
		if values["branch"] == "refs/heads/"+branch {
			target = path
		}
	}
	if main == "" {
		return invalid()
	}
	return main, target, nil
}

// MergedBranches returns branch names that have been merged into the default
// branch. If defaultBranchOverride is non-empty it is used directly; otherwise
// the default branch is detected via symbolic-ref, falling back to "main"
// then "master".
func MergedBranches(repoPath, defaultBranchOverride string) ([]string, error) {
	defaultBranch := defaultBranchOverride
	if defaultBranch == "" {
		defaultBranch = DetectDefaultBranch(repoPath)
	}
	out, err := gitRun(repoPath, "branch", "--merged", defaultBranch)
	if err != nil {
		return nil, fmt.Errorf("%w\n\nSet merge_target in .treeline.yml if your integration branch is not main/master", err)
	}

	var branches []string
	for _, line := range strings.Split(out, "\n") {
		name := strings.TrimSpace(line)
		name = strings.TrimPrefix(name, "* ")
		name = strings.TrimPrefix(name, "+ ")
		name = strings.TrimSpace(name)
		if name == "" || name == defaultBranch {
			continue
		}
		branches = append(branches, name)
	}
	return branches, nil
}

// CurrentBranch returns the currently checked-out branch in dir.
// Returns "" if dir is not a git repo or HEAD is detached.
func CurrentBranch(dir string) string {
	return CurrentBranchContext(context.Background(), dir)
}

// CurrentBranchContext is CurrentBranch bounded by ctx.
func CurrentBranchContext(ctx context.Context, dir string) string {
	branch := gitOutputContext(ctx, dir, "rev-parse", "--abbrev-ref", "HEAD")
	if branch == "HEAD" {
		return ""
	}
	return branch
}

// DetectDefaultBranch resolves the default branch for the repo at repoPath.
// It tries (in order): local symbolic-ref, `git remote show origin` (network),
// then common local branch names. Returns branch name and true if found,
// or "main" and false if detection failed entirely.
func DetectDefaultBranch(repoPath string) string {
	if b := detectBranchFromSymbolicRef(repoPath); b != "" {
		return b
	}
	if b := detectBranchFromRemoteShow(repoPath); b != "" {
		return b
	}
	if b := detectBranchFromLocalCandidates(repoPath); b != "" {
		return b
	}
	return "main"
}

func detectBranchFromSymbolicRef(repoPath string) string {
	ref := gitOutput(repoPath, "symbolic-ref", "refs/remotes/origin/HEAD")
	if ref == "" {
		return ""
	}
	parts := strings.Split(ref, "/")
	if len(parts) > 0 {
		return parts[len(parts)-1]
	}
	return ""
}

func detectBranchFromRemoteShow(repoPath string) string {
	out := gitOutput(repoPath, "remote", "show", "origin")
	if out == "" {
		return ""
	}
	return parseHeadBranch(out)
}

func parseHeadBranch(output string) string {
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "HEAD branch:") {
			branch := strings.TrimSpace(strings.TrimPrefix(line, "HEAD branch:"))
			if branch != "" && branch != "(unknown)" {
				return branch
			}
		}
	}
	return ""
}

func detectBranchFromLocalCandidates(repoPath string) string {
	for _, candidate := range []string{"main", "master", "develop", "trunk"} {
		if gitCheck(repoPath, "show-ref", "--verify", "--quiet", "refs/heads/"+candidate) {
			return candidate
		}
	}
	return ""
}

// WorktreeBranches returns a map of worktree absolute path → branch name
// by parsing `git worktree list --porcelain`. Paths are normalized via
// filepath.EvalSymlinks to match the paths stored in the registry.
func WorktreeBranches(repoPath string) map[string]string {
	out := gitOutput(repoPath, "worktree", "list", "--porcelain")
	if out == "" {
		return nil
	}

	result := make(map[string]string)
	var currentPath string
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "worktree ") {
			p := strings.TrimPrefix(line, "worktree ")
			if resolved, err := filepath.EvalSymlinks(p); err == nil {
				p = resolved
			}
			currentPath = p
		}
		if strings.HasPrefix(line, "branch refs/heads/") {
			branch := strings.TrimPrefix(line, "branch refs/heads/")
			result[currentPath] = branch
		}
	}
	return result
}

// Checkout switches the current directory's worktree to a different branch.
func Checkout(branch string) error {
	return CheckoutWithOptions(branch, CheckoutOptions{})
}

type CheckoutOptions struct {
	DeferSetup bool
}

// CheckoutWithOptions can defer legacy automatic setup to an admitted caller
// without suppressing other post-checkout hook behavior.
func CheckoutWithOptions(branch string, opts CheckoutOptions) error {
	return CheckoutInRepoWithOptions("", branch, opts)
}

// CheckoutInRepoWithOptions keeps admitted checkout execution bound to its
// resolved worktree directory even when the caller runs from a subdirectory.
func CheckoutInRepoWithOptions(repoPath, branch string, opts CheckoutOptions) error {
	return gitRunWithDeferredSetup(repoPath, []string{"checkout", branch}, opts.DeferSetup)
}

// ListBranches returns branch names matching the given prefix.
// Lists both local and remote branches, deduplicating origin/ variants.
func ListBranches(prefix string) []string {
	out := gitOutput("", "branch", "-a", "--format=%(refname:short)")
	if out == "" {
		return nil
	}

	seen := make(map[string]bool)
	var result []string
	for _, line := range strings.Split(out, "\n") {
		name := strings.TrimPrefix(line, "origin/")
		if name == "" || name == "HEAD" || seen[name] {
			continue
		}
		if prefix == "" || strings.HasPrefix(name, prefix) {
			seen[name] = true
			result = append(result, name)
		}
	}
	return result
}

// ValidateRemoval refuses primary clones and non-root paths before release effects.
func ValidateRemoval(worktreePath string) (string, error) {
	root, err := filepath.EvalSymlinks(worktreePath)
	if err != nil {
		return "", err
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return "", err
	}
	top, err := removalGit(root, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	topPath, err := filepath.EvalSymlinks(strings.TrimSuffix(string(top), "\n"))
	if err != nil || topPath != root {
		return "", fmt.Errorf("release target is not a Git worktree root")
	}
	listing, err := removalGit(root, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return "", err
	}
	first, _, found := strings.Cut(string(listing), "\x00")
	if !found || !strings.HasPrefix(first, "worktree ") {
		return "", fmt.Errorf("cannot establish the primary worktree")
	}
	primary, err := filepath.EvalSymlinks(strings.TrimPrefix(first, "worktree "))
	if err != nil {
		return "", err
	}
	if primary == root {
		return "", fmt.Errorf("cannot remove the main worktree")
	}
	return primary, nil
}

// AbsentWorktreeEntry confirms that Git no longer tracks worktreePath as a
// live worktree of the repository whose common directory is commonDir: its
// entry is gone or prunable. A locked or otherwise live entry is refused. It
// returns the primary worktree's resolved path, or "" for a bare repository or
// a primary that cannot be resolved.
func AbsentWorktreeEntry(commonDir, worktreePath string) (string, error) {
	listing, err := removalGit(commonDir, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return "", err
	}
	primary, err := parseAbsentWorktreeListing(string(listing), worktreePath, resolveListedPath)
	if err != nil || primary == "" {
		return "", err
	}
	if primary, err = filepath.EvalSymlinks(primary); err != nil {
		return "", nil
	}
	return primary, nil
}

// resolveListedPath resolves the existing parent of a listed worktree path, so
// a path Git recorded through a directory alias still matches.
func resolveListedPath(p string) string {
	if parent, err := filepath.EvalSymlinks(filepath.Dir(p)); err == nil {
		return filepath.Join(parent, filepath.Base(p))
	}
	return filepath.Clean(p)
}

func parseAbsentWorktreeListing(listing, worktreePath string, resolve func(string) string) (string, error) {
	primary := ""
	for i, record := range strings.Split(strings.TrimSuffix(listing, "\x00\x00"), "\x00\x00") {
		path, prunable, bare := "", false, false
		for _, field := range strings.Split(strings.TrimSuffix(record, "\x00"), "\x00") {
			switch {
			case strings.HasPrefix(field, "worktree "):
				path = strings.TrimPrefix(field, "worktree ")
			case field == "prunable" || strings.HasPrefix(field, "prunable "):
				prunable = true
			case field == "bare":
				bare = true
			}
		}
		if path == "" {
			return "", fmt.Errorf("cannot read the worktree list")
		}
		if i == 0 && !bare {
			primary = path
		}
		if resolve(path) == worktreePath && (i == 0 || !prunable) {
			return "", fmt.Errorf("git still tracks the worktree")
		}
	}
	return primary, nil
}

func removalGit(dir string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.fsmonitor=false"}, args...)...)
	cmd.Dir = dir
	for _, value := range os.Environ() {
		if !strings.HasPrefix(value, "GIT_") && !strings.HasPrefix(value, "LC_ALL=") {
			cmd.Env = append(cmd.Env, value)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_OPTIONAL_LOCKS=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(exit.Stderr) > 0 {
			return nil, fmt.Errorf("git %s failed: %s: %w", args[0], strings.TrimSpace(string(exit.Stderr)), err)
		}
		return nil, fmt.Errorf("git %s failed: %w", args[0], err)
	}
	return out, nil
}

// Remove runs git worktree remove after validating the target, preserving errors.
func Remove(worktreePath string, force bool) error {
	mainRepo, err := ValidateRemoval(worktreePath)
	if err != nil {
		return err
	}
	root, err := filepath.EvalSymlinks(worktreePath)
	if err != nil {
		return err
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return err
	}
	args := []string{"worktree", "remove"}
	if force {
		args = append(args, "--force")
	}
	_, err = removalGit(mainRepo, append(args, "--", root)...)
	return err
}

// HasUncommittedChanges returns true if the worktree has staged or unstaged changes.
func HasUncommittedChanges(worktreePath string) bool {
	return !gitCheck(worktreePath, "diff", "--quiet") ||
		!gitCheck(worktreePath, "diff", "--cached", "--quiet")
}

// UnpushedCommitCount returns the number of commits on the current branch that
// haven't been pushed to the remote. Returns 0 if the remote branch doesn't exist
// or if the check fails (e.g., offline).
func UnpushedCommitCount(worktreePath string) int {
	branch := CurrentBranch(worktreePath)
	if branch == "" || branch == "HEAD" {
		return 0
	}

	remote := gitOutput(worktreePath, "rev-parse", "--verify", "--quiet", "origin/"+branch)
	if remote == "" {
		// No remote branch — all local commits are "unpushed"
		out := gitOutput(worktreePath, "rev-list", "--count", branch)
		if out == "" {
			return 0
		}
		var count int
		if _, err := fmt.Sscanf(out, "%d", &count); err != nil {
			return 0
		}
		return count
	}

	out := gitOutput(worktreePath, "rev-list", "--count", "origin/"+branch+"..HEAD")
	if out == "" {
		return 0
	}
	var count int
	if _, err := fmt.Sscanf(out, "%d", &count); err != nil {
		return 0
	}
	return count
}

// DetectMainRepo returns the root worktree path (the main repo) by parsing
// `git worktree list --porcelain`. Falls back to the given path.
func DetectMainRepo(worktreePath string) string {
	out := gitOutput(worktreePath, "worktree", "list", "--porcelain")
	if out == "" {
		return worktreePath
	}
	lines := strings.Split(out, "\n")
	if len(lines) > 0 && strings.HasPrefix(lines[0], "worktree ") {
		return strings.TrimPrefix(lines[0], "worktree ")
	}
	return worktreePath
}
