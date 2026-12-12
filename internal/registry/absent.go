package registry

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/git-treeline/cli/internal/worktree"
)

// isMountPoint reports whether dir is where a volume is mounted right now. A
// variable so tests can pretend a volume is there.
var isMountPoint = func(dir string) bool {
	device, ok := deviceOf(dir)
	parent, parentOK := deviceOf(filepath.Dir(dir))
	return ok && parentOK && device != parent
}

func deviceOf(dir string) (uint64, bool) {
	info, err := os.Lstat(dir)
	if err != nil {
		return 0, false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(stat.Dev), true
}

// recordVolume stores where the worktree's volume is mounted, unless that is
// the volume the home directory is on, so a later look can tell a worktree on a
// disk that is away from a deleted one.
func recordVolume(entry Allocation, path string) {
	delete(entry, "volume")
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	if volume := mountPointOf(path); volume != "/" && volume != mountPointOf(resolvePath(home)) {
		entry["volume"] = volume
	}
}

func mountPointOf(path string) string {
	for path != "/" && path != "." && !isMountPoint(path) {
		path = filepath.Dir(path)
	}
	return path
}

// VolumeAway reports that path is missing because its disk is not mounted, as
// far as can be told. Rows written before the volume was recorded, and paths
// without a row, count as away under a place disks are mounted when no disk is
// mounted there.
func VolumeAway(a Allocation, path string) bool {
	if volume := GetString(a, "volume"); volume != "" {
		return !isMountPoint(volume)
	}
	for _, base := range []string{"/Volumes", "/run/media", "/media", "/mnt"} {
		if !strings.HasPrefix(path, base+"/") {
			continue
		}
		for dir := path; dir != "/"; dir = filepath.Dir(dir) {
			if isMountPoint(dir) {
				return false
			}
		}
		return true
	}
	return false
}

// AllocationGone reports that the allocation's worktree was deleted. A worktree
// on a disk that is away, or that an interrupted archive has set aside, is not.
func AllocationGone(a Allocation) bool {
	path := GetString(a, "worktree")
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return PathIsGone(err) && !VolumeAway(a, path) && !ArchiveUnfinished(a, path)
}

// Move is an allocation whose worktree now lives somewhere else.
type Move struct{ From, To string }

// FollowMoves updates the allocations of worktrees moved with git worktree move
// to their new path, so they keep their ports and databases. An allocation a
// release holds stays as it is.
func (r *Registry) FollowMoves() ([]Move, error) {
	data, err := r.readReleaseStore()
	if err != nil {
		return nil, err
	}
	found := findMoves(data.Allocations)
	if len(found) == 0 {
		return nil, nil
	}
	var moves []Move
	err = r.registryTransaction(func(data *RegistryData) error {
		for _, move := range found {
			a := allocationAt(*data, move.From)
			if a == nil || allocationAt(*data, move.To) != nil || reservationFor(data, move.From) != nil || reservationFor(data, move.To) != nil {
				continue
			}
			a["worktree"] = move.To
			recordVolume(a, move.To)
			// A started runtime is bound to the old path and cannot be proven
			// for the new one.
			if binding, err := AllocationRuntimeBinding(a); err == nil && binding.Kind == "supervisor" {
				a["runtime_binding"] = RuntimeBinding{Kind: "unknown"}
			}
			moves = append(moves, move)
		}
		return nil
	}, true)
	if err != nil {
		return nil, err
	}
	return moves, nil
}

// findMoves matches deleted-looking rows with the worktrees Git lists for
// another worktree of the same project.
func findMoves(allocations []Allocation) []Move {
	known := map[string]bool{}
	repositories := map[string][]string{}
	var gone []Allocation
	for _, a := range allocations {
		path, project := GetString(a, "worktree"), GetString(a, "project")
		known[resolvePath(path)] = true
		if AllocationGone(a) {
			gone = append(gone, a)
		} else if _, err := os.Stat(path); err == nil && project != "" {
			repositories[project] = append(repositories[project], path)
		}
	}
	registered := map[string][]worktree.Registered{}
	var moves []Move
	for _, a := range gone {
		project := GetString(a, "project")
		if _, done := registered[project]; !done {
			registered[project] = nil
			for _, dir := range repositories[project] {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				list, err := worktree.RegisteredWorktrees(ctx, dir)
				cancel()
				if err == nil {
					registered[project] = list
					break
				}
			}
		}
		for _, w := range registered[project] {
			if !known[w.Path] && movedFrom(a, w) {
				known[w.Path] = true
				moves = append(moves, Move{GetString(a, "worktree"), w.Path})
				break
			}
		}
	}
	return moves
}

var recordSuffix = regexp.MustCompile(`^[0-9]*$`)

// movedFrom reports that w is the worktree a was registered for. Git names its
// record after the first folder, adding digits when the name is taken, and
// keeps that name when the worktree moves. The branch tells it from another
// worktree made later in a folder of the same name.
func movedFrom(a Allocation, w worktree.Registered) bool {
	suffix, ok := strings.CutPrefix(w.ID, filepath.Base(GetString(a, "worktree")))
	branch := GetString(a, "branch")
	return ok && recordSuffix.MatchString(suffix) && branch != "" && branch == w.Branch
}

// KeptAllocation is a row pruning keeps although its folder is missing.
type KeptAllocation struct{ Worktree, Reason string }

// MissingButKept lists the rows AllocationGone tells apart from deleted ones.
func (r *Registry) MissingButKept() []KeptAllocation {
	var kept []KeptAllocation
	for _, a := range r.Allocations() {
		path := GetString(a, "worktree")
		if path == "" {
			continue
		}
		if _, err := os.Stat(path); !PathIsGone(err) {
			continue
		}
		if VolumeAway(a, path) {
			kept = append(kept, KeptAllocation{path, "its disk is not mounted"})
		} else if ArchiveUnfinished(a, path) {
			kept = append(kept, KeptAllocation{path, "its archive did not finish; run gtl release " + path + " --archive"})
		}
	}
	return kept
}

// ArchiveNote is what an archive needs to finish once the worktree's folder is
// gone. It is kept in the allocation and goes with it.
type ArchiveNote struct {
	Path    string // the folder, which a moved worktree's row does not name
	Primary string
	Config  string // the worktree's .treeline.yml
}

// ArchiveNoteOf returns the note of an archive that did not finish.
func ArchiveNoteOf(a Allocation) *ArchiveNote {
	fields, ok := a["archive"].(map[string]any)
	if !ok {
		return nil
	}
	text := func(key string) string { value, _ := fields[key].(string); return value }
	return &ArchiveNote{Path: text("path"), Primary: text("primary"), Config: text("config")}
}

// FindForArchive returns the row an archive of path has to clear: the path's own,
// or one an earlier archive of it noted, or that of the folder w was moved from.
func (r *Registry) FindForArchive(path string, w *worktree.Registered) (Allocation, error) {
	data, err := r.readReleaseStore()
	if err != nil {
		return nil, err
	}
	if a := allocationAt(data, path); a != nil {
		return a, nil
	}
	for _, a := range data.Allocations {
		if note := ArchiveNoteOf(a); note != nil && note.Path == path || w != nil && AllocationGone(a) && movedFrom(a, *w) {
			return a, nil
		}
	}
	return nil, nil
}

// NoteArchive records the note in the row of rowPath.
func (r *Registry) NoteArchive(rowPath string, note ArchiveNote) error {
	return r.registryTransaction(func(data *RegistryData) error {
		a := allocationAt(*data, rowPath)
		if a == nil {
			return errors.New("the worktree's registration disappeared")
		}
		a["archive"] = map[string]any{"path": note.Path, "primary": note.Primary, "config": note.Config}
		return nil
	}, true)
}

// FinishArchive deletes the rows of the given paths together with any
// unfinished release operation for them. Receipts of finished releases stay:
// hosts that use the checked release still look them up.
func (r *Registry) FinishArchive(paths ...string) error {
	return r.registryTransaction(func(data *RegistryData) error {
		generations := map[string]bool{}
		data.Allocations = slices.DeleteFunc(data.Allocations, func(a Allocation) bool {
			if !slices.Contains(paths, resolvePath(GetString(a, "worktree"))) {
				return false
			}
			if g := GetString(a, "allocation_generation"); g != "" {
				generations[g] = true
			}
			return true
		})
		data.ReleaseOperations = slices.DeleteFunc(data.ReleaseOperations, func(o ReleaseOperation) bool {
			return o.Outcome() != "completed" && (slices.Contains(paths, o.Target.Path) || generations[o.Allocation.Generation])
		})
		return nil
	}, true)
}

// ArchiveFolders names the two places an archive of path moves the folder to:
// first while it is checked a last time, then, once nothing in it can be lost,
// until it is deleted. Where the folder is says how far an archive got.
func ArchiveFolders(path string) (checking, deleting string) {
	name := strings.TrimSuffix(filepath.Base(lifecycleLockPath("", path)), ".lock")[:16]
	dir := filepath.Dir(path)
	return filepath.Join(dir, ".gtl-archive-"+name), filepath.Join(dir, ".gtl-archived-"+name)
}

// ArchiveUnfinished reports that an archive of path was interrupted: it noted
// what is left to do in the row, or left the folder in one of those places.
func ArchiveUnfinished(a Allocation, path string) bool {
	if ArchiveNoteOf(a) != nil {
		return true
	}
	checking, deleting := ArchiveFolders(path)
	for _, dir := range []string{checking, deleting} {
		if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
			return true
		}
	}
	return false
}

// SnapshotForRelease validates the allocation's cleanup fields and returns them.
func SnapshotForRelease(a Allocation) (*CleanupSnapshot, error) { return snapshot(a) }
