package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/git-treeline/cli/internal/config"
	"github.com/git-treeline/cli/internal/database"
	"github.com/git-treeline/cli/internal/devresources"
	"github.com/git-treeline/cli/internal/format"
	"github.com/git-treeline/cli/internal/proxy"
	"github.com/git-treeline/cli/internal/registry"
	"github.com/git-treeline/cli/internal/service"
	"github.com/git-treeline/cli/internal/supervisor"
	"github.com/git-treeline/cli/internal/worktree"
	"github.com/spf13/cobra"
)

var (
	releaseArchive        bool
	releaseArchiveCheck   bool
	releaseArchiveJSON    bool
	releaseArchiveDiscard string
)

func init() {
	releaseCmd.Flags().BoolVar(&releaseArchive, "archive", false, "Remove the worktree and everything gtl made for it, refusing if work would be lost (prints JSON)")
	releaseCmd.Flags().BoolVar(&releaseArchiveCheck, "check", false, "With --archive: only report whether it would go ahead")
	releaseCmd.Flags().StringVar(&releaseArchiveDiscard, "discard", "", "With --archive: delete exactly the work that has this fingerprint")
	releaseCmd.Flags().BoolVar(&releaseArchiveJSON, "json", false, "With --archive: print the result as JSON (always on)")
}

type archiveResult struct {
	Schema   int              `json:"schema"`
	Status   string           `json:"status"`
	Reason   *string          `json:"reason"`
	Message  string           `json:"message"`
	Work     *archiveWork     `json:"work"`
	Warnings []archiveWarning `json:"warnings"`
}

type archiveWork struct {
	Fingerprint        string   `json:"fingerprint"`
	ChangedFiles       int      `json:"changed_files"`
	UntrackedFiles     int      `json:"untracked_files"`
	UnreachableCommits int      `json:"unreachable_commits"`
	Files              []string `json:"files"`
	Truncated          bool     `json:"truncated"`
}

type archiveWarning struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Detail  string `json:"detail"`
}

// archiveCommand reports the --archive form of gtl release. It prints one JSON
// object whatever happens, so it also runs the checks of the root hooks itself.
func archiveCommand(cmd *cobra.Command) bool {
	archive, _ := cmd.Flags().GetBool("archive")
	return cmd.Name() == "release" && archive
}

func runArchiveCommand(cmd *cobra.Command, args []string) error {
	cmd.SilenceUsage = true
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	a := newArchive(releaseArchiveCheck, releaseArchiveDiscard)
	var result archiveResult
	combined := ""
	for _, name := range []string{"drop-db", "remove-worktree", "project", "all", "force", "dry-run"} {
		if cmd.Flags().Changed(name) {
			combined = name
		}
	}
	switch err := guardAppManagedDev(cmd, args); {
	case err != nil:
		result = a.refuse("check_failed", err.Error())
	case combined != "":
		result = a.refuse("check_failed", "--archive cannot be combined with --"+combined+".")
	case len(args) != 1:
		result = a.refuse("check_failed", "--archive needs the path of one worktree.")
	default:
		result = a.run(ctx, args[0])
	}
	if err := json.NewEncoder(cmd.OutOrStdout()).Encode(result); err != nil {
		return err
	}
	if result.Status != "ready" && result.Status != "archived" {
		return errors.New(result.Message)
	}
	return nil
}

// archive removes one worktree. It records nothing about its own progress: where
// the folder is and whether the registration still exists say how far an
// earlier run got, and every run does what is left. So the registration goes last.
type archive struct {
	reg     *registry.Registry
	check   bool
	discard string
	// hookRan means the discarded fingerprint was taken after the pre_release
	// hook ran, so running it again could change the files once more.
	hookRan bool
	touched bool // something has been stopped or run
	path    string
	row     registry.Allocation
	primary string
	result  archiveResult
	effects archiveEffects
}

type archiveEffects struct {
	stopServer func(string) (stopped bool, err error)
	hostsFile  string       // empty is the system's
	at         func(string) // called as each step is reached
}

// Tests replace the effects that reach outside the worktree.
var defaultArchiveEffects = archiveEffects{stopServer: stopArchivedServer}

// hookRanSuffix marks a fingerprint taken after the pre_release hook ran. The
// caller hands fingerprints back as they are, so nothing has to be stored.
const hookRanSuffix = "-after-hook"

const archiveInspectTimeout = 5 * time.Minute

func newArchive(check bool, discard string) *archive {
	fingerprint, hookRan := strings.CutSuffix(discard, hookRanSuffix)
	return &archive{
		reg: registry.New(""), check: check, discard: fingerprint, hookRan: hookRan,
		effects: defaultArchiveEffects, result: archiveResult{Schema: 1, Warnings: []archiveWarning{}},
	}
}

func (a *archive) end(status, reason, message string) archiveResult {
	a.result.Status, a.result.Message = status, message
	if reason != "" {
		a.result.Reason = &reason
	}
	return a.result
}

func (a *archive) refuse(reason, message string) archiveResult {
	if a.touched {
		return a.end("failed", reason, message)
	}
	return a.end("refused", reason, message)
}

func (a *archive) warn(code, message, detail string) {
	a.result.Warnings = append(a.result.Warnings, archiveWarning{code, message, detail})
}

func (a *archive) step(name string) {
	if a.effects.at != nil {
		a.effects.at(name)
	}
}

func folderExists(path string) bool {
	_, err := os.Lstat(path)
	return !errors.Is(err, fs.ErrNotExist)
}

func (a *archive) run(ctx context.Context, target string) archiveResult {
	path, err := registry.CanonicalLifecycleTarget(target)
	if err != nil {
		return a.refuse("check_failed", "The worktree's path could not be checked: "+err.Error())
	}
	a.path = path
	if !a.check {
		locks, err := acquireCommandLifecycleLocks(ctx, []string{path})
		if errors.Is(err, context.DeadlineExceeded) {
			return a.refuse("busy", "Another gtl command is working on this worktree.")
		}
		if err != nil {
			return a.refuse("check_failed", "The worktree could not be locked: "+err.Error())
		}
		// Unlocking does not change what was done.
		defer func() { _ = locks.Close() }()
	}
	if a.row, err = a.reg.FindForArchive(path, nil); err != nil {
		return a.refuse("check_failed", "gtl's registry could not be read: "+err.Error())
	}

	checking, deleting := registry.ArchiveFolders(path)
	dir := ""
	switch {
	case folderExists(path) && folderExists(checking):
		return a.refuse("check_failed", "An earlier archive was interrupted and left the worktree's files in "+checking+", but there is a new folder in their place. Move one of them away.")
	case folderExists(path):
		dir = path
	case folderExists(checking):
		dir = checking
	case folderExists(deleting):
		// Checked by an earlier run, which did not finish.
	case registry.VolumeAway(a.row, path):
		return a.refuse("check_failed", "The disk this worktree is on is not mounted.")
	}
	if dir == checking && !a.check {
		if err := os.Rename(checking, path); err != nil {
			return a.refuse("check_failed", "An earlier archive was interrupted and its folder could not be put back: "+err.Error())
		}
		dir = path
	}

	if dir != "" {
		linked, refused := a.examine(ctx, dir, false)
		if refused != nil {
			return *refused
		}
		a.primary = linked.Primary
	} else if a.row["main_worktree"] == true {
		return a.refuse("primary_clone", "This is the project's primary clone, not a worktree.")
	}
	if err := a.validateManagedDev(); err != nil {
		return a.refuse("check_failed", err.Error())
	}
	if a.check {
		return a.end("ready", "", "The worktree can be archived.")
	}
	a.step("checked")

	settingsDir := dir
	if dir == "" {
		settingsDir = deleting
	}
	note := a.settings(ctx, settingsDir)
	a.stopServers()
	a.step("stopped")
	if dir != "" {
		if a.row != nil && !a.hookRan {
			if pc := parseSettings(note.Config); pc != nil && len(pc.Hooks()["pre_release"]) > 0 {
				a.touched, a.hookRan = true, true
				a.hook(ctx, "pre_release", pc, dir)
			}
		}
		a.step("hooked")
	}

	// From here the folder is on its way out. A signal would only leave the
	// rest for another run.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(signals)

	if dir != "" {
		if refused := a.setAside(ctx, checking, deleting, note); refused != nil {
			return *refused
		}
	}
	a.touched = true
	a.step("aside")
	if failed := a.deleteFolder(ctx, deleting); failed != nil {
		return *failed
	}
	a.step("deleted")
	return a.finish(ctx, note)
}

// examine refuses anything that must not be deleted. final is the look taken
// after the folder has been moved aside.
func (a *archive) examine(ctx context.Context, dir string, final bool) (*worktree.Linked, *archiveResult) {
	refuse := func(reason, message string) (*worktree.Linked, *archiveResult) {
		result := a.refuse(reason, message)
		return nil, &result
	}
	ctx, cancel := context.WithTimeout(ctx, archiveInspectTimeout)
	defer cancel()
	linked, err := worktree.OpenLinked(ctx, dir, a.path)
	if errors.Is(err, worktree.ErrNotLinked) {
		return refuse("primary_clone", "This is a clone of its own, not a worktree of another one.")
	}
	if err != nil {
		return refuse("check_failed", "The worktree could not be checked, so nothing was deleted: "+err.Error())
	}
	if reason, locked, err := linked.Locked(); err != nil {
		return refuse("check_failed", "The worktree's lock could not be checked: "+err.Error())
	} else if locked {
		message := "The worktree is locked."
		if reason != "" {
			message = "The worktree is locked: " + reason
		}
		return refuse("locked", message)
	}
	if !final {
		if a.row == nil {
			if a.row, err = a.reg.FindForArchive(a.path, linked.Registration(ctx)); err != nil {
				return refuse("check_failed", "gtl's registry could not be read: "+err.Error())
			}
		}
		inside, err := a.worktreeInside(linked.Others)
		if err != nil {
			return refuse("check_failed", "gtl's registry could not be read: "+err.Error())
		}
		if inside != "" {
			return refuse("check_failed", "Another worktree is inside this one: "+inside+". Archive or move it first.")
		}
	}
	work, err := linked.Work(ctx)
	var inside *worktree.InsideError
	if errors.As(err, &inside) {
		return refuse("check_failed", inside.Reason)
	}
	if err != nil {
		return refuse("check_failed", "The worktree could not be checked, so nothing was deleted: "+err.Error())
	}
	if work.Empty() || work.Fingerprint == a.discard {
		return linked, nil
	}
	a.result.Work = &archiveWork{
		Fingerprint: work.Fingerprint, ChangedFiles: work.ChangedFiles, UntrackedFiles: work.UntrackedFiles,
		UnreachableCommits: work.UnreachableCommits, Files: append([]string{}, work.Files...), Truncated: work.Truncated,
	}
	if a.hookRan && final {
		a.result.Work.Fingerprint += hookRanSuffix
	}
	switch {
	case final:
		return refuse("work_changed", "The worktree changed while it was being archived, so it was kept. It has "+describeWork(work)+".")
	case a.discard != "":
		return refuse("work_changed", "The worktree is not as it was when you agreed to delete it. It has "+describeWork(work)+".")
	case work.Uncommitted():
		return refuse("uncommitted_changes", "The worktree has "+describeWork(work)+".")
	default:
		return refuse("unreachable_commits", "The worktree has "+describeWork(work)+".")
	}
}

func describeWork(work worktree.Work) string {
	var parts []string
	count := func(n int, one, many string) {
		if n == 1 {
			parts = append(parts, "1 "+one)
		} else if n > 1 {
			parts = append(parts, fmt.Sprintf("%d %s", n, many))
		}
	}
	count(work.ChangedFiles, "changed file", "changed files")
	count(work.UntrackedFiles, "new file", "new files")
	count(work.UnreachableCommits, "commit that exists nowhere else", "commits that exist nowhere else")
	if work.InProgress != "" {
		parts = append(parts, "a "+work.InProgress+" in progress")
	}
	return strings.Join(parts, ", ")
}

// worktreeInside finds a worktree below the folder. Its files are ignored ones
// as far as Git is concerned, and would be deleted unseen.
func (a *archive) worktreeInside(others []string) (string, error) {
	rows, err := a.reg.ReleasePreflight()
	if err != nil {
		return "", err
	}
	for _, row := range rows {
		others = append(others, registry.GetString(row, "worktree"))
	}
	for _, other := range others {
		if resolved, err := filepath.EvalSymlinks(other); err == nil && strings.HasPrefix(resolved, a.path+string(filepath.Separator)) {
			return resolved, nil
		}
	}
	return "", nil
}

// setAside moves the folder out of reach of anything that uses its path, looks
// at it one last time there, and either marks it for deletion or puts it back.
func (a *archive) setAside(ctx context.Context, checking, deleting string, note registry.ArchiveNote) *archiveResult {
	fail := func(reason, message string) *archiveResult {
		result := a.refuse(reason, message)
		return &result
	}
	// Left by an earlier run, which had checked it.
	if err := removeAll(deleting); err != nil {
		return fail("remove_failed", "Files of an earlier archive could not be deleted: "+err.Error())
	}
	if err := os.Rename(a.path, checking); err != nil {
		return fail("remove_failed", "The worktree's folder could not be moved: "+err.Error())
	}
	a.step("moved")
	_, refused := a.examine(ctx, checking, true)
	if refused == nil && a.row != nil {
		if err := a.reg.NoteArchive(registry.GetString(a.row, "worktree"), note); err != nil {
			refused = fail("busy", "gtl's registry could not be written: "+err.Error())
		}
	}
	a.step("noted")
	if refused == nil {
		if err := os.Rename(checking, deleting); err != nil {
			refused = fail("remove_failed", "The worktree's folder could not be moved: "+err.Error())
		}
	}
	if refused == nil {
		return nil
	}
	// Never over something that has appeared at the path in the meantime.
	err := fmt.Errorf("there is a new folder in its place")
	if !folderExists(a.path) {
		err = os.Rename(checking, a.path)
	}
	if err != nil {
		a.touched = true
		return fail(*refused.Reason, refused.Message+" Its files are in "+checking+": "+err.Error()+".")
	}
	return refused
}

// deleteFolder removes Git's record of the worktree and then the files, which
// were checked before they got here.
func (a *archive) deleteFolder(ctx context.Context, deleting string) *archiveResult {
	if folderExists(deleting) {
		linked, err := worktree.OpenLinked(ctx, deleting, a.path)
		if err == nil {
			err = linked.Unregister(ctx)
		} else if errors.Is(err, worktree.ErrNoRecord) || !folderExists(filepath.Join(deleting, ".git")) {
			err = nil // An earlier run got further.
		}
		if err != nil {
			a.warn("git_record_kept", "Git still lists the worktree. Run git worktree prune in the primary clone: "+err.Error(), a.path)
		}
		a.step("unregistered")
		if err := removeAll(deleting); err != nil {
			result := a.end("failed", "remove_failed", "Some of the worktree's files could not be deleted and are now in "+deleting+": "+err.Error())
			return &result
		}
		return nil
	}
	if a.primary != "" {
		if err := worktree.UnregisterMissing(ctx, a.primary, a.path); err != nil {
			a.warn("git_record_kept", "Git's record of the deleted worktree was kept: "+err.Error(), a.path)
		}
	}
	return nil
}

// removeAll also deletes folders that are read-only, as package caches are.
func removeAll(dir string) error {
	if os.RemoveAll(dir) == nil {
		return nil
	}
	_ = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, _ error) error {
		if entry != nil && entry.IsDir() {
			_ = os.Chmod(path, 0o700)
		}
		return nil
	})
	return os.RemoveAll(dir)
}

func (a *archive) finish(ctx context.Context, note registry.ArchiveNote) archiveResult {
	settings := parseSettings(note.Config)
	paths := []string{a.path}
	if a.row != nil {
		rowPath := registry.GetString(a.row, "worktree")
		paths = append(paths, rowPath)
		rows, err := a.reg.ReleasePreflight()
		if err != nil {
			return a.end("failed", "remove_failed", "The worktree's folder is deleted, but gtl's registry could not be read to finish: "+err.Error())
		}
		keep := keptDatabaseNames(rows, map[string]bool{rowPath: true})
		warned := map[string]bool{}
		for _, left := range format.DropArchivedDatabases(ctx, format.Allocation(a.row), settings, keep) {
			warned[left.Database] = true
			a.warn("database_not_dropped", "The database "+left.Database+" was not dropped: "+left.Reason, left.Database)
		}
		for _, left := range a.dropTestDatabases(ctx, settings, rows) {
			if !warned[left.Database] {
				a.warn("database_not_dropped", "The test database "+left.Database+" was not dropped: "+left.Reason, left.Database)
			}
		}
		a.step("databases")
		if host, err := a.dropHost(rows); err != nil {
			a.warn("hosts_not_updated", "The hosts file still lists "+host+" until the next gtl serve hosts sync: "+err.Error(), host)
		}
		a.step("hosts")
	}
	if err := a.reg.FinishArchive(paths...); err != nil {
		return a.end("failed", "remove_failed", "The worktree is deleted, but gtl's registration of it could not be: "+err.Error())
	}
	a.step("unregistered row")
	if a.row != nil && settings != nil && note.Primary != "" {
		a.hook(ctx, "post_release", settings, note.Primary)
	}
	if folderExists(a.path) {
		a.warn("folder_recreated", "Something wrote to the worktree's folder after it was archived. The new files were left there.", a.path)
	}
	return a.end("archived", "", "The worktree is archived.")
}

// archiveTestDatabaseServer is the unattended server connection the archive
// uses, injectable for tests.
var archiveTestDatabaseServer = func(ctx context.Context, connArgs []string) format.TestDatabaseServer {
	return database.ForArchive(ctx, connArgs)
}

// dropTestDatabases drops what the archive's database step leaves of the
// row's test databases: their hyphenated and parallel_tests worker copies
// (`<test>-<n>`, `<test><n>`), which the step's shard match does not cover. Like that step it never prompts;
// unlike it, it never forces. The folder is gone, so SQLite files went with it.
func (a *archive) dropTestDatabases(ctx context.Context, settings *config.ProjectConfig, rows []registry.Allocation) []format.DropFailure {
	row := format.Allocation(a.row)
	if len(format.TestDatabaseNames(row)) == 0 || settings == nil || settings.LoadError() != nil {
		return nil
	}
	if adapter := format.GetStr(row, "database_adapter"); adapter != "" && adapter != "postgresql" {
		return nil
	}
	live := withoutAllocations(rows, []registry.Allocation{a.row})
	guard, err := releaseTestGuard(a.row, settings, live, a.primary)
	if err != nil {
		return failAll(a.row, err.Error()).Failed
	}
	keep := keptDatabaseNames(live, nil)
	result := format.DropTestDatabases(row, settings, keep, archiveTestDatabaseServer(ctx, settings.DatabaseConnArgs()), guard)
	if result.ListErr != nil {
		result.Failed = append(result.Failed, format.DropFailure{Database: strings.Join(format.TestDatabaseNames(row), ", "), Reason: "the server could not be listed for worker copies: " + result.ListErr.Error()})
	}
	return result.Failed
}

// settings collects what the steps after the folder is gone need: the worktree's
// own config, else the one an interrupted run noted, else the primary clone's.
func (a *archive) settings(ctx context.Context, dir string) registry.ArchiveNote {
	note := registry.ArchiveNote{Path: a.path, Primary: a.primary}
	earlier := registry.ArchiveNoteOf(a.row)
	if earlier != nil && note.Primary == "" {
		note.Primary = earlier.Primary
	}
	if note.Primary == "" {
		note.Primary = a.siblingPrimary(ctx)
	}
	a.primary = note.Primary
	if raw, err := os.ReadFile(filepath.Join(dir, config.ProjectConfigFile)); err == nil {
		note.Config = string(raw)
	} else if earlier != nil && earlier.Config != "" {
		note.Config = earlier.Config
	} else if note.Primary != "" {
		if raw, err := os.ReadFile(filepath.Join(note.Primary, config.ProjectConfigFile)); err == nil {
			note.Config = string(raw)
		}
	}
	return note
}

// siblingPrimary finds the primary clone of a worktree whose folder is gone
// through another worktree registered for the same project.
func (a *archive) siblingPrimary(ctx context.Context) string {
	project := registry.GetString(a.row, "project")
	if project == "" {
		return ""
	}
	for _, row := range a.reg.FindByProject(project) {
		dir := registry.GetString(row, "worktree")
		if folderExists(dir) && folderExists(filepath.Join(dir, ".git")) {
			if linked, err := worktree.OpenLinked(ctx, dir, dir); err == nil {
				return linked.Primary
			} else if errors.Is(err, worktree.ErrNotLinked) {
				return dir
			}
		}
	}
	return ""
}

// parseSettings returns nil when there are none. A config that does not parse
// is returned with its LoadError.
func parseSettings(text string) *config.ProjectConfig {
	if text == "" {
		return nil
	}
	dir, err := os.MkdirTemp("", "gtl-archive-")
	if err != nil {
		return nil
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err := os.WriteFile(filepath.Join(dir, config.ProjectConfigFile), []byte(text), 0o600); err != nil {
		return nil
	}
	return config.LoadProjectConfigReadOnlyQuiet(dir)
}

func (a *archive) stopServers() {
	paths := []string{a.path}
	if moved := registry.GetString(a.row, "worktree"); a.row != nil && moved != a.path {
		paths = append(paths, moved)
	}
	var failure error
	for _, path := range paths {
		stopped, err := a.effects.stopServer(path)
		a.touched = a.touched || stopped
		failure = errors.Join(failure, err)
	}
	if failure != nil {
		a.warn("server_not_stopped", "The worktree's server may still be running: "+failure.Error(), a.path)
		return
	}
	for _, port := range registry.ExtractPorts(a.row) {
		if conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 200*time.Millisecond); err == nil {
			_ = conn.Close()
			a.warn("server_not_stopped", fmt.Sprintf("Something gtl did not start is still using port %d.", port), fmt.Sprint(port))
		}
	}
}

// stopArchivedServer asks the supervisor of the worktree to stop, through its
// socket. A socket nobody listens on is left from a crash or a restart.
func stopArchivedServer(path string) (stopped bool, err error) {
	if present, err := supervisor.LegacyPresent(path); err != nil {
		return false, err
	} else if present {
		if err := supervisor.ShutdownLegacy(path); err != nil {
			return true, err
		}
		stopped = true
	}
	socket := supervisor.SocketPath(path)
	if _, err := os.Lstat(socket); err != nil {
		return stopped, nil
	}
	response, err := supervisor.Send(socket, "shutdown")
	if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, fs.ErrNotExist) {
		return stopped, nil
	}
	if err == nil && strings.TrimSpace(response) != "ok" {
		err = errors.New(strings.TrimSpace(response))
	}
	return true, err
}

// hook runs the commands until one fails. Their output goes to stderr: stdout
// carries the result.
func (a *archive) hook(ctx context.Context, name string, settings *config.ProjectConfig, dir string) {
	for _, command := range settings.Hooks()[name] {
		if err := runArchiveHook(ctx, command, dir); err != nil {
			a.warn("hook_failed", fmt.Sprintf("The %s hook failed: %s", name, err), name)
			return
		}
	}
}

func runArchiveHook(ctx context.Context, command, dir string) error {
	ctx, cancel := context.WithTimeout(ctx, checkedHookTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, os.Stderr, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	err := cmd.Run()
	if ctx.Err() != nil {
		return errors.New("it did not finish in time")
	}
	return err
}

// dropHost takes the worktree's name out of the managed hosts block. It never
// asks for a password, and only touches this one name.
func (a *archive) dropHost(rows []registry.Allocation) (string, error) {
	project := registry.GetString(a.row, "project")
	if project == "" {
		return "", nil
	}
	uc := config.LoadUserConfig("")
	if appManagedDev() && uc.RouterMode() == config.RouterModeDisabled {
		return "", nil
	}
	domain := uc.RouterDomain()
	name := func(row registry.Allocation) string {
		return strings.ToLower(proxy.RouteKey(registry.GetString(row, "project"), registry.GetString(row, "branch")) + "." + domain)
	}
	host := name(a.row)
	for _, row := range rows {
		if registry.GetString(row, "worktree") != registry.GetString(a.row, "worktree") && registry.GetString(row, "project") != "" && name(row) == host {
			return host, nil
		}
	}
	snapshot, err := service.ReadManagedHostsStrict(a.effects.hostsFile)
	if err != nil {
		return host, err
	}
	hosts := snapshot.Hostnames()
	if !slices.ContainsFunc(hosts, func(h string) bool { return strings.EqualFold(h, host) }) {
		return host, nil
	}
	return host, service.SyncManagedHostsNoninteractive(snapshot, slices.DeleteFunc(hosts, func(h string) bool { return strings.EqualFold(h, host) }))
}

// validateManagedDev applies the limits of an app-managed development host, where
// only disposable worktrees may be released.
func (a *archive) validateManagedDev() error {
	if !devresources.Active() || a.row == nil {
		return nil
	}
	snapshot, err := registry.SnapshotForRelease(a.row)
	if err != nil {
		return err
	}
	op := registry.ReleaseOperation{Snapshot: snapshot}
	op.Target.Path = a.path
	op.Allocation = registry.AllocationRef{Kind: "allocated", Generation: registry.GetString(a.row, "allocation_generation")}
	var plan releaseHookPlan
	if folderExists(a.path) {
		if op.Target, err = registry.CaptureReleaseTarget(a.path); err != nil {
			return err
		}
		if plan, err = loadReleaseHookPlan(a.path); err != nil {
			return err
		}
	}
	op.HooksDigest = plan.digest()
	return validateManagedDevRelease(op)
}
