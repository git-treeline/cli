// Package registry provides persistent allocation state with file locking.
// Allocations (port, database, Redis assignments) are stored in registry.json
// and protected by advisory file locks to support concurrent CLI invocations.
package registry

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/git-treeline/cli/internal/platform"
)

func resolvePath(p string) string {
	// Empty input must stay empty: the ancestor walk below would otherwise
	// resolve "" through "." to the current directory, making a pathless
	// registry entry spuriously match Find/Release for whatever cwd is.
	if p == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved
	}
	// EvalSymlinks fails outright when any path component is missing — the
	// common case being a worktree directory that was already rm -rf'd. Walk
	// up to the deepest existing ancestor, resolve that, and rejoin the
	// missing tail; otherwise a deleted path under a symlinked parent (macOS
	// /var -> /private/var) never matches the canonical form that was stored
	// at allocation time, and e.g. `gtl release` silently no-ops.
	dir := filepath.Dir(p)
	tail := []string{filepath.Base(p)}
	for {
		resolved, err := filepath.EvalSymlinks(dir)
		if err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return resolved
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return p
		}
		tail = append(tail, filepath.Base(dir))
		dir = parent
	}
}

const lockTimeout = 5 * time.Second

// Allocation is a map representing a registry entry with fields like
// "worktree", "port", "ports", "database", "database_adapter", "project", etc.
type Allocation map[string]any

// currentVersion is the schema for new registries. Legacy ordinary writes
// retain schema 3; schema 4 enrollment is explicit and never adopts a runtime.
const currentVersion = 4

// RepoRef identifies one endpoint of a relationship by durable coordinates:
// the GitHub remote identity (owner/name) plus a branch. It deliberately does
// NOT include a worktree path — paths are unstable across archive/recreate, so
// the live path is resolved at read time from this (repo, branch) pair.
type RepoRef struct {
	Repo   string `json:"repo"`
	Branch string `json:"branch"`
}

// Edge is a durable, undirected relationship between two (repo, branch)
// endpoints. Stored canonically (A <= B) so each pair has exactly one row.
type Edge struct {
	A         RepoRef `json:"a"`
	B         RepoRef `json:"b"`
	Type      string  `json:"type,omitempty"`
	CreatedAt string  `json:"createdAt"`
}

// Other returns the endpoint of the edge that is not ref. If ref matches
// neither endpoint, the zero RepoRef is returned.
func (e Edge) Other(ref RepoRef) RepoRef {
	switch {
	case e.A == ref:
		return e.B
	case e.B == ref:
		return e.A
	default:
		return RepoRef{}
	}
}

// less reports whether a sorts before b, used to store edges canonically so
// relate(A, B) and relate(B, A) collapse to one row.
func (a RepoRef) less(b RepoRef) bool {
	if a.Repo != b.Repo {
		return a.Repo < b.Repo
	}
	return a.Branch < b.Branch
}

// canonicalEdge orders two endpoints deterministically.
func canonicalEdge(a, b RepoRef) (RepoRef, RepoRef) {
	if b.less(a) {
		return b, a
	}
	return a, b
}

// RegistryData is the JSON structure stored in registry.json.
type RegistryData struct {
	Version           int                `json:"version"`
	Allocations       []Allocation       `json:"allocations"`
	Edges             []Edge             `json:"edges,omitempty"`
	ReleaseOperations []ReleaseOperation `json:"release_operations,omitempty"`
}

// Registry manages persistent allocation state in a JSON file.
// All mutating operations use file locking to prevent corruption.
type Registry struct {
	Path string
}

func New(path string) *Registry {
	if path == "" {
		path = platform.RegistryFile()
	}
	return &Registry{Path: path}
}

// Snapshot reads allocations and edges together from one registry revision.
func (r *Registry) Snapshot() RegistryData {
	data, err := r.load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: failed to load registry: %v\n", err)
	}
	return data
}

func (r *Registry) Allocations() []Allocation {
	return r.Snapshot().Allocations
}

func (r *Registry) Find(worktreePath string) Allocation {
	resolved := resolvePath(worktreePath)
	for _, a := range r.Allocations() {
		if resolvePath(GetString(a, "worktree")) == resolved {
			return a
		}
	}
	return nil
}

// SnapshotStrict reads allocation and relationship state from one validated
// envelope, without migrating or writing the registry.
func (r *Registry) SnapshotStrict() (RegistryData, error) {
	data, err := r.readReleaseStore()
	if err != nil {
		return RegistryData{}, err
	}
	for _, allocation := range data.Allocations {
		if branch, present := allocation["branch"]; present {
			if _, ok := branch.(string); !ok {
				return RegistryData{}, fmt.Errorf("invalid allocation branch")
			}
		}
	}
	for _, edge := range data.Edges {
		if edge.A.Repo == "" || edge.B.Repo == "" {
			return RegistryData{}, fmt.Errorf("invalid relationship endpoint")
		}
	}
	return data, nil
}

// FindStrict preserves read errors rather than treating them as an absent allocation.
func (r *Registry) FindStrict(worktreePath string) (Allocation, error) {
	data, err := r.load()
	if err != nil {
		return nil, err
	}
	resolved := resolvePath(worktreePath)
	for _, a := range data.Allocations {
		if resolvePath(GetString(a, "worktree")) == resolved {
			return a, nil
		}
	}
	return nil, nil
}

// ReleasePreflight validates the original envelope before migration can turn
// missing fields into empty allocation state. It does not write the registry.
func (r *Registry) ReleasePreflight() ([]Allocation, error) {
	data, err := r.readReleaseStore()
	return data.Allocations, err
}

func (r *Registry) readReleaseStore() (RegistryData, error) {
	file, err := os.Open(r.Path)
	if errors.Is(err, os.ErrNotExist) {
		return RegistryData{Version: currentVersion, Allocations: []Allocation{}}, nil
	}
	if err != nil {
		return RegistryData{}, fmt.Errorf("reading release registry: %w", err)
	}
	// This descriptor is read-only; the read result determines success.
	defer func() { _ = file.Close() }()
	raw, err := io.ReadAll(io.LimitReader(file, maxReleaseStoreBytes+1))
	if err != nil {
		return RegistryData{}, err
	}
	if len(raw) > maxReleaseStoreBytes {
		return RegistryData{}, fmt.Errorf("registry capacity exceeded")
	}
	envelope, err := releaseObject(raw)
	if err != nil {
		return RegistryData{}, fmt.Errorf("invalid release registry: %w", err)
	}
	for key := range envelope {
		if key != "version" && key != "allocations" && key != "edges" && key != "release_operations" {
			return RegistryData{}, fmt.Errorf("unknown release registry field %q", key)
		}
	}
	if version, present := envelope["version"]; present {
		var declared int
		if err := json.Unmarshal(version, &declared); err != nil || declared < 1 || declared > currentVersion {
			return RegistryData{}, fmt.Errorf("unsupported release registry version")
		}
	}
	var rows []json.RawMessage
	if err := json.Unmarshal(envelope["allocations"], &rows); err != nil || rows == nil {
		return RegistryData{}, fmt.Errorf("release registry requires an allocations array")
	}
	seen := make(map[string]bool)
	for _, row := range rows {
		if err := uniqueReleaseKeys(row); err != nil {
			return RegistryData{}, err
		}
		fields, err := releaseObject(row)
		if err != nil {
			return RegistryData{}, fmt.Errorf("invalid release allocation: %w", err)
		}
		var target string
		if err := json.Unmarshal(fields["worktree"], &target); err != nil || !filepath.IsAbs(target) || strings.ContainsRune(target, 0) {
			return RegistryData{}, fmt.Errorf("release allocation requires an absolute worktree path")
		}
		resolved := resolvePath(target)
		if seen[resolved] {
			return RegistryData{}, fmt.Errorf("ambiguous duplicate release allocation for %q", resolved)
		}
		seen[resolved] = true
	}
	var data RegistryData
	if ops, ok := envelope["release_operations"]; ok {
		var records []json.RawMessage
		if err := json.Unmarshal(ops, &records); err != nil {
			return RegistryData{}, err
		}
		for _, raw := range records {
			var record ReleaseOperation
			if err := exactReleaseRecord(raw, &record); err != nil {
				return RegistryData{}, err
			}
		}
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		return RegistryData{}, fmt.Errorf("invalid release registry: %w", err)
	}
	if _, present := envelope["release_operations"]; present && data.Version < 3 {
		return RegistryData{}, fmt.Errorf("release operations require schema 3")
	}
	discardEarlyEnrollments(&data)
	if err := validateReleaseStore(data); err != nil {
		return RegistryData{}, err
	}
	return data, nil
}

func releaseObject(raw []byte) (map[string]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return nil, fmt.Errorf("expected a JSON object")
	}
	fields := make(map[string]json.RawMessage)
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		key, ok := token.(string)
		if !ok || fields[key] != nil {
			return nil, fmt.Errorf("duplicate or invalid JSON key")
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		fields[key] = value
	}
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, fmt.Errorf("trailing registry content")
	}
	return fields, nil
}

func (r *Registry) FindForRelease(worktreePath string) (Allocation, error) {
	allocations, err := r.ReleasePreflight()
	if err != nil {
		return nil, err
	}
	resolved := resolvePath(worktreePath)
	for _, allocation := range allocations {
		if resolvePath(GetString(allocation, "worktree")) == resolved {
			return allocation, nil
		}
	}
	return nil, nil
}

func (r *Registry) FindByProject(project string) []Allocation {
	var result []Allocation
	for _, a := range r.Allocations() {
		if GetString(a, "project") == project {
			result = append(result, a)
		}
	}
	return result
}

// FindProjectBranch returns the allocation matching both project name and branch.
// Returns nil if no match is found.
func (r *Registry) FindProjectBranch(project, branch string) Allocation {
	for _, a := range r.Allocations() {
		if GetString(a, "project") == project && GetString(a, "branch") == branch {
			return a
		}
	}
	return nil
}

func (r *Registry) UsedPorts() []int {
	return allocationsUsedPorts(r.Allocations())
}

func (r *Registry) UsedRedisDbs() []int {
	return allocationsUsedRedisDbs(r.Allocations())
}

// allocationsUsedPorts derives every port claimed by the given allocations,
// covering both the "ports" array and the legacy single "port" field. It is a
// pure function so it can be evaluated against an in-lock RegistryData snapshot.
func allocationsUsedPorts(allocs []Allocation) []int {
	var ports []int
	for _, a := range allocs {
		ports = append(ports, ExtractPorts(a)...)
	}
	return ports
}

// allocationsUsedRedisDbs derives every Redis database index claimed by the
// given allocations. Pure, for the same reason as allocationsUsedPorts.
func allocationsUsedRedisDbs(allocs []Allocation) []int {
	var dbs []int
	for _, a := range allocs {
		if v, ok := a["redis_db"].(float64); ok {
			dbs = append(dbs, int(v))
		}
	}
	return dbs
}

// UsedResources is the in-lock snapshot of already-claimed resources handed to
// an AllocateTx compute callback so it can choose non-colliding values.
type UsedResources struct {
	Ports    []int
	RedisDbs []int
}

// AllocateTx performs resource selection and persistence as a single locked
// transaction. Under one lock acquisition it computes the resources already in
// use (excluding any prior entry for worktree, which is being replaced), invokes
// compute to choose a new allocation against that fresh state, and — only if
// compute succeeds — applies the same worktree-filtering, links-preservation,
// allocated_at stamping and append that Allocate does before saving. If compute
// returns an error nothing is written. This closes the read→choose→write race
// where two concurrent callers pick the same Redis DB from a stale snapshot.
func (r *Registry) AllocateTx(worktree string, compute func(used UsedResources) (Allocation, error)) (Allocation, error) {
	resolved := resolvePath(worktree)
	var result Allocation
	err := r.withLockE(func(data *RegistryData) error {
		if err := reservationFor(data, resolved); err != nil {
			return err
		}
		filtered := make([]Allocation, 0, len(data.Allocations))
		var links map[string]any
		for _, a := range data.Allocations {
			if resolvePath(GetString(a, "worktree")) != resolved {
				filtered = append(filtered, a)
			} else if l, ok := a["links"].(map[string]any); ok && len(l) > 0 {
				links = l
			}
		}

		entry, cerr := compute(UsedResources{
			Ports:    allocationsUsedPorts(filtered),
			RedisDbs: allocationsUsedRedisDbs(filtered),
		})
		if cerr != nil {
			return cerr
		}

		entry["worktree"] = resolved
		recordVolume(entry, resolved)
		if links != nil {
			entry["links"] = links
		}
		if entry["allocated_at"] == nil {
			entry["allocated_at"] = time.Now().UTC().Format(time.RFC3339)
		}
		data.Allocations = append(filtered, entry)
		result = entry
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// AssignRedisDBTx moves the existing allocation for worktree onto its own Redis
// database in one locked transaction. pick chooses the index from those every
// other allocation holds, so two concurrent runs cannot take the same slot.
// Only the Redis fields change: ports, databases, links and the enrollment
// identity stay as they are, which a replacement through AllocateTx would not
// guarantee. An allocation that already holds a database (a concurrent run got
// there first) keeps it. If pick fails, or the worktree has no allocation,
// nothing is written.
//
// There is deliberately no inverse. A database, once assigned, may already be
// in an env file that this or a concurrent run wrote; freeing it could hand it
// to another worktree while this one still uses it.
func (r *Registry) AssignRedisDBTx(worktree string, pick func(usedDbs []int) (int, error)) (int, error) {
	resolved := resolvePath(worktree)
	var db int
	err := r.withLockE(func(data *RegistryData) error {
		if err := reservationFor(data, resolved); err != nil {
			return err
		}
		var entry Allocation
		others := make([]Allocation, 0, len(data.Allocations))
		for _, a := range data.Allocations {
			if entry == nil && resolvePath(GetString(a, "worktree")) == resolved {
				entry = a
				continue
			}
			others = append(others, a)
		}
		if entry == nil {
			return fmt.Errorf("no allocation for %s", resolved)
		}
		if held, ok := entry["redis_db"].(float64); ok && held > 0 {
			db = int(held)
			return nil
		}
		picked, err := pick(allocationsUsedRedisDbs(others))
		if err != nil {
			return err
		}
		if picked < 1 {
			return fmt.Errorf("invalid Redis database %d", picked)
		}
		entry["redis_db"] = picked
		entry["redis_prefix"] = nil
		db = picked
		return nil
	})
	if err != nil {
		return 0, err
	}
	return db, nil
}

func (r *Registry) Allocate(entry Allocation) error {
	return r.withLock(func(data *RegistryData) {
		// Normalize worktree path to canonical form (resolve symlinks)
		// This ensures consistent matching on systems like macOS where
		// /var is a symlink to /private/var
		worktree := GetString(entry, "worktree")
		resolved := resolvePath(worktree)
		entry["worktree"] = resolved
		recordVolume(entry, resolved)

		filtered := make([]Allocation, 0, len(data.Allocations))
		for _, a := range data.Allocations {
			if resolvePath(GetString(a, "worktree")) != resolved {
				filtered = append(filtered, a)
			} else if links, ok := a["links"].(map[string]any); ok && len(links) > 0 {
				entry["links"] = links
			}
		}
		if entry["allocated_at"] == nil {
			entry["allocated_at"] = time.Now().UTC().Format(time.RFC3339)
		}
		data.Allocations = append(filtered, entry)
	})
}

func (r *Registry) Release(worktreePath string) (bool, error) {
	resolved := resolvePath(worktreePath)
	removed := false
	err := r.withLock(func(data *RegistryData) {
		filtered := make([]Allocation, 0, len(data.Allocations))
		for _, a := range data.Allocations {
			if resolvePath(GetString(a, "worktree")) == resolved {
				removed = true
			} else {
				filtered = append(filtered, a)
			}
		}
		data.Allocations = filtered
	})
	return removed, err
}

// FindMergedAllocations returns allocations whose worktree path maps to a
// branch in the merged set. worktreeBranches maps worktree paths to branch
// names (from git worktree list). Paths are compared using canonical form
// (symlinks resolved) since Allocate normalizes paths on write.
func (r *Registry) FindMergedAllocations(mergedBranches []string, worktreeBranches map[string]string) []Allocation {
	branchSet := make(map[string]bool, len(mergedBranches))
	for _, b := range mergedBranches {
		branchSet[b] = true
	}

	var result []Allocation
	for _, a := range r.Allocations() {
		wtPath := resolvePath(GetString(a, "worktree"))
		if branch, ok := worktreeBranches[wtPath]; ok && branchSet[branch] {
			result = append(result, a)
		}
	}
	return result
}

// ReleaseMany removes all allocations whose worktree paths match the given
// list. Uses a single lock acquisition. Returns the number of entries removed.
func (r *Registry) ReleaseMany(worktreePaths []string) (int, error) {
	pathSet := make(map[string]bool, len(worktreePaths))
	for _, p := range worktreePaths {
		pathSet[resolvePath(p)] = true
	}

	count := 0
	err := r.withLock(func(data *RegistryData) {
		filtered := make([]Allocation, 0, len(data.Allocations))
		for _, a := range data.Allocations {
			if pathSet[resolvePath(GetString(a, "worktree"))] {
				count++
			} else {
				filtered = append(filtered, a)
			}
		}
		data.Allocations = filtered
	})
	return count, err
}

// UpdateField sets a single field on the allocation matching worktreePath.
func (r *Registry) UpdateField(worktreePath, key, value string) error {
	if key == "allocation_generation" || key == "worktree" || key == "runtime_binding" {
		return fmt.Errorf("immutable enrollment field")
	}
	resolved := resolvePath(worktreePath)
	return r.withLock(func(data *RegistryData) {
		for _, a := range data.Allocations {
			if resolvePath(GetString(a, "worktree")) == resolved {
				a[key] = value
				return
			}
		}
	})
}

// UpdateBranches sets the branch on every allocation whose worktree path is a
// key in changes, under a single lock acquisition so callers pay at most one
// lock wait rather than one per worktree. Paths match through resolvePath,
// like UpdateField.
func (r *Registry) UpdateBranches(changes map[string]string) error {
	if len(changes) == 0 {
		return nil
	}
	resolved := make(map[string]string, len(changes))
	for wt, branch := range changes {
		resolved[resolvePath(wt)] = branch
	}
	return r.withLock(func(data *RegistryData) {
		for _, a := range data.Allocations {
			if branch, ok := resolved[resolvePath(GetString(a, "worktree"))]; ok {
				a["branch"] = branch
			}
		}
	})
}

// SetLink stores a resolve override for the given worktree. When the worktree's
// env template contains {resolve:project}, the link causes it to resolve against
// the specified branch instead of the same-branch default.
func (r *Registry) SetLink(worktreePath, project, branch string) error {
	resolved := resolvePath(worktreePath)
	return r.withLock(func(data *RegistryData) {
		for _, a := range data.Allocations {
			if resolvePath(GetString(a, "worktree")) == resolved {
				links, _ := a["links"].(map[string]any)
				if links == nil {
					links = make(map[string]any)
				}
				links[project] = branch
				a["links"] = links
				return
			}
		}
	})
}

// RemoveLink removes a resolve override, reverting the worktree to same-branch
// default resolution. No-op if the link doesn't exist.
func (r *Registry) RemoveLink(worktreePath, project string) error {
	resolved := resolvePath(worktreePath)
	return r.withLock(func(data *RegistryData) {
		for _, a := range data.Allocations {
			if resolvePath(GetString(a, "worktree")) == resolved {
				links, _ := a["links"].(map[string]any)
				if links != nil {
					delete(links, project)
					if len(links) == 0 {
						delete(a, "links")
					}
				}
				return
			}
		}
	})
}

// GetLinks returns the active resolve overrides for a worktree as a map of
// project name to branch. Returns nil if the worktree has no links.
func (r *Registry) GetLinks(worktreePath string) map[string]string {
	return LinksFromAllocation(r.Find(worktreePath))
}

// LinksFromAllocation projects links from an already-read allocation.
func LinksFromAllocation(alloc Allocation) map[string]string {
	raw, _ := alloc["links"].(map[string]any)
	if raw == nil {
		return nil
	}
	result := make(map[string]string, len(raw))
	for k, v := range raw {
		if s, ok := v.(string); ok {
			result[k] = s
		}
	}
	return result
}

// AllEdges returns every stored relationship edge.
func (r *Registry) AllEdges() []Edge {
	return r.Snapshot().Edges
}

// EdgesFor returns every edge that has ref as one of its endpoints.
func (r *Registry) EdgesFor(ref RepoRef) []Edge {
	var result []Edge
	for _, e := range r.AllEdges() {
		if e.A == ref || e.B == ref {
			result = append(result, e)
		}
	}
	return result
}

// RelateOutcome reports how Relate reconciled a (pair, type) request against
// the stored edge for that pair.
type RelateOutcome int

const (
	// RelateUnchanged means the pair already existed with the requested type.
	RelateUnchanged RelateOutcome = iota
	// RelateCreated means a new edge was inserted.
	RelateCreated
	// RelateUpdated means the pair existed but its Type was changed.
	RelateUpdated
)

// Relate creates or reconciles a durable, symmetric edge between two endpoints.
// Edges dedupe on the (A, B) pair regardless of type, so re-relating an existing
// pair with a different edgeType updates the stored Type in place rather than
// silently dropping the request. It is idempotent: re-relating with the same
// type is a no-op. edgeType defaults to "related" when empty. Returns which of
// create / update / no-op occurred.
func (r *Registry) Relate(a, b RepoRef, edgeType string) (RelateOutcome, error) {
	if edgeType == "" {
		edgeType = "related"
	}
	ca, cb := canonicalEdge(a, b)
	outcome := RelateCreated
	err := r.withLock(func(data *RegistryData) {
		for i, e := range data.Edges {
			if e.A == ca && e.B == cb {
				if e.Type == edgeType {
					outcome = RelateUnchanged
				} else {
					data.Edges[i].Type = edgeType
					outcome = RelateUpdated
				}
				return
			}
		}
		data.Edges = append(data.Edges, Edge{
			A:         ca,
			B:         cb,
			Type:      edgeType,
			CreatedAt: time.Now().UTC().Format(time.RFC3339),
		})
	})
	return outcome, err
}

// Unrelate removes the edge between two endpoints. It is idempotent:
// unrelating a pair that isn't related is a no-op success. Returns true when
// an edge was removed, false when there was nothing to remove.
func (r *Registry) Unrelate(a, b RepoRef) (bool, error) {
	ca, cb := canonicalEdge(a, b)
	removed := false
	err := r.withLock(func(data *RegistryData) {
		filtered := make([]Edge, 0, len(data.Edges))
		for _, e := range data.Edges {
			if e.A == ca && e.B == cb {
				removed = true
				continue
			}
			filtered = append(filtered, e)
		}
		data.Edges = filtered
	})
	return removed, err
}

// GCDanglingEdges removes relationship edges whose BOTH endpoints are
// unresolvable according to resolvable, returning the removed edges. The
// two-sided rule is deliberately conservative: an edge with even one live
// endpoint is kept, so an edge pointing at a worktree that is only temporarily
// archived (its sibling still checked out) survives to be re-linked later. Only
// edges where neither side maps to anything live are treated as truly obsolete
// (typo'd or long-abandoned) and reclaimed.
func (r *Registry) GCDanglingEdges(resolvable func(RepoRef) bool) ([]Edge, error) {
	var removed []Edge
	err := r.withLock(func(data *RegistryData) {
		filtered := make([]Edge, 0, len(data.Edges))
		for _, e := range data.Edges {
			if !resolvable(e.A) && !resolvable(e.B) {
				removed = append(removed, e)
				continue
			}
			filtered = append(filtered, e)
		}
		data.Edges = filtered
	})
	return removed, err
}

// OrphanedBranchAllocations returns allocations whose worktree directory still
// exists on disk but whose recorded branch no longer resolves in that
// worktree's git repo. These are the inverse of the usual stale case: the dir
// survives (so PruneStale keeps it) yet its route points at a branch that was
// deleted underneath it, leaving a live-looking allocation aimed at nothing.
func (r *Registry) OrphanedBranchAllocations() []Allocation {
	return r.orphanedBranchAllocations(branchExistsInWorktree)
}

// orphanedBranchAllocations is the testable core of OrphanedBranchAllocations
// with the git branch-existence check injected.
func (r *Registry) orphanedBranchAllocations(branchExists func(worktree, branch string) bool) []Allocation {
	var out []Allocation
	for _, a := range r.Allocations() {
		wt := GetString(a, "worktree")
		branch := GetString(a, "branch")
		if wt == "" || branch == "" {
			continue
		}
		info, err := os.Stat(wt)
		if err != nil || !info.IsDir() {
			continue // directory gone — that's ordinary staleness, not this case
		}
		if !branchExists(wt, branch) {
			out = append(out, a)
		}
	}
	return out
}

// branchExistsInWorktree reports whether branch still resolves as a local ref
// in the git repo backing the given worktree directory. A failed git call is
// treated as "exists" so a transient/unreadable repo never mislabels a live
// allocation as orphaned.
func branchExistsInWorktree(worktreePath, branch string) bool {
	err := exec.Command("git", "-C", worktreePath, "show-ref", "--verify", "--quiet", "refs/heads/"+branch).Run()
	if err == nil {
		return true
	}
	// Distinguish "branch missing" (exit 1) from "git couldn't run" (other):
	// only a clean non-zero exit means the ref is genuinely absent.
	var exit *exec.ExitError
	return !errors.As(err, &exit)
}

// ReservedAllocation is a row that stays because an unfinished release that may
// have had an effect holds it.
type ReservedAllocation struct{ Worktree, OperationID string }

// Prune removes allocations whose directory is gone (see AllocationGone), after
// following the worktrees that were moved. Like PruneStale it returns how many
// it removed and the rows it had to keep for a release.
func (r *Registry) Prune() (int, []ReservedAllocation, error) {
	if _, err := r.FollowMoves(); err != nil {
		return 0, nil, err
	}
	return r.dropAllocations(AllocationGone)
}

// Forget removes the allocation of one path, refusing with a ReservationError
// when an unfinished release that may have had an effect holds it.
func (r *Registry) Forget(worktreePath string) (bool, error) {
	resolved := resolvePath(worktreePath)
	count, reserved, err := r.dropAllocations(func(a Allocation) bool {
		return resolvePath(GetString(a, "worktree")) == resolved
	})
	if err == nil && len(reserved) > 0 {
		err = &ReservationError{reserved[0].OperationID}
	}
	return count > 0, err
}

// dropAllocations removes the selected rows in one write. An untouched release
// operation holding a row goes with it: the store refuses an unfinished
// operation without its allocation. A row held by any other unfinished
// operation stays.
func (r *Registry) dropAllocations(selected func(Allocation) bool) (count int, reserved []ReservedAllocation, err error) {
	err = r.registryTransaction(func(data *RegistryData) error {
		kept := make([]Allocation, 0, len(data.Allocations))
		for _, a := range data.Allocations {
			if !selected(a) {
				kept = append(kept, a)
				continue
			}
			err := dropUntouched(data, resolvePath(GetString(a, "worktree")))
			var held *ReservationError
			if errors.As(err, &held) {
				reserved = append(reserved, ReservedAllocation{GetString(a, "worktree"), held.OperationID})
				kept = append(kept, a)
				continue
			}
			count++
		}
		data.Allocations = kept
		return nil
	}, true)
	if err != nil {
		return 0, nil, err
	}
	return count, reserved, nil
}

// PathIsGone reports whether a Stat error means the path no longer exists.
// Any other failure, such as a permission error, says nothing about the
// worktree, so pruning must keep the allocation.
//
// A missing path is not proof the worktree was deleted: see AllocationGone.
func PathIsGone(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// PruneStale removes allocations where the directory doesn't exist OR the
// directory exists, is a git worktree (not a standalone clone), and is not
// registered with its parent repo's worktree list.
//
// Standalone clones are explicitly preserved: they are full repositories
// not tied to a parent's worktree list, and the older check incorrectly
// flagged them as stale (this is what nuked Conductor workspaces).
func (r *Registry) PruneStale() (int, []ReservedAllocation, error) {
	if _, err := r.FollowMoves(); err != nil {
		return 0, nil, err
	}
	return r.dropAllocations(isStaleEntry)
}

// isStaleEntry returns true when the registry entry should be removed by
// PruneStale. Stale = directory missing, OR the entry is a git worktree
// (not a standalone clone) that no longer appears in the parent repo's
// worktree list.
func isStaleEntry(a Allocation) bool {
	wt := GetString(a, "worktree")
	if wt == "" {
		return false
	}
	info, err := os.Stat(wt)
	if err != nil {
		return AllocationGone(a)
	}
	if !info.IsDir() {
		return true
	}
	gitMarker, err := os.Stat(filepath.Join(wt, ".git"))
	if err != nil {
		// No .git at all — directory is not a git checkout; treat as stale.
		return PathIsGone(err)
	}
	if gitMarker.IsDir() {
		// Standalone clone — directory exists, full repo. Keep.
		return false
	}
	// Git worktree (.git is a pointer file). Cross-reference parent's
	// worktree list. If the parent can't be queried, prefer to keep the
	// entry rather than nuke it.
	known := listGitWorktreesFor(wt)
	if known == nil {
		return false
	}
	return !known[wt]
}

// listGitWorktreesFor returns the worktrees registered with the parent of
// the given worktree directory (`git -C <dir> worktree list --porcelain`).
// Returns nil if the command fails so callers can default to "keep".
func listGitWorktreesFor(dir string) map[string]bool {
	out, err := exec.Command("git", "-C", dir, "worktree", "list", "--porcelain").Output()
	if err != nil {
		return nil
	}
	result := make(map[string]bool)
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "worktree ") {
			result[strings.TrimPrefix(line, "worktree ")] = true
		}
	}
	return result
}

func (r *Registry) withLock(fn func(data *RegistryData)) error {
	return r.withLockE(func(data *RegistryData) error {
		fn(data)
		return nil
	})
}

// withLockE runs fn under the exclusive registry file lock, saving only when fn
// returns nil. Callers that must abort the transaction (leaving the file
// untouched) return a non-nil error from fn.
func (r *Registry) withLockE(fn func(data *RegistryData) error) error {
	return r.registryTransaction(fn, false)
}

func (r *Registry) registryTransaction(fn func(data *RegistryData) error, release bool) error {
	if err := os.MkdirAll(filepath.Dir(r.Path), platform.DirMode); err != nil {
		return err
	}

	lockPath := r.Path + ".lock"
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, platform.PrivateFileMode)
	if err != nil {
		return fmt.Errorf("opening lock file: %w", err)
	}
	defer func() { _ = lockFile.Close() }()

	start := time.Now()
	deadline := start.Add(lockTimeout)
	for {
		err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			waited := time.Since(start).Round(time.Millisecond)
			return fmt.Errorf(
				"timed out after %s waiting for registry lock\n\n"+
					"  Another gtl process is holding the lock. Find and quit it, then retry.\n"+
					"  The lock (%s) releases automatically when that process exits — even\n"+
					"  on a crash — so do not delete it; removing the file breaks mutual\n"+
					"  exclusion for any process still running",
				waited, lockPath)
		}
		time.Sleep(100 * time.Millisecond)
	}
	defer func() { _ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN) }()

	data, err := r.readReleaseStore()
	if err != nil {
		return err
	}
	before := cloneReleaseData(data)
	if err := fn(&data); err != nil {
		return err
	}
	if !release {
		if err := protectReservations(before, data); err != nil {
			return err
		}
		preserveGenerations(before, &data)
	}
	upgradeEnrollments(&data)
	if err := validateReleaseStore(data); err != nil {
		return err
	}
	if sameJSON(before, data) {
		return nil
	}
	return r.save(data)
}

func (r *Registry) load() (RegistryData, error) {
	raw, err := os.ReadFile(r.Path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return RegistryData{Version: currentVersion, Allocations: []Allocation{}, Edges: []Edge{}}, nil
		}
		return RegistryData{}, fmt.Errorf("reading registry: %w", err)
	}
	var data RegistryData
	if err := json.Unmarshal(raw, &data); err != nil {
		return RegistryData{}, fmt.Errorf("registry is corrupt (%s): %w — fix or delete the file", r.Path, err)
	}
	if data.Version == 3 || data.Version == 4 {
		if err := validateReleaseStore(data); err != nil {
			return RegistryData{}, err
		}
	}
	discardEarlyEnrollments(&data)
	migrate(&data)
	return data, nil
}

// migrate upgrades registry data loaded from disk to the current schema in
// place. It is additive and idempotent: existing allocations and edges are
// preserved untouched, absent fields are initialized, and the version is
// bumped so the next save persists the upgrade. This is why a schema change
// never requires deleting registry.json — old files are read, upgraded in
// memory, and written back with their existing contents intact.
func migrate(data *RegistryData) {
	if data.Allocations == nil {
		data.Allocations = []Allocation{}
	}
	// v1 -> v2: introduce relationship edges. Nothing to transform on existing
	// rows; the field simply didn't exist before, so initialize it empty.
	if data.Edges == nil {
		data.Edges = []Edge{}
	}
	if data.Version < 2 {
		data.Version = 2
	}
}

func (r *Registry) save(data RegistryData) error {
	// A newer gtl build may have added top-level fields this struct doesn't
	// know about. Writing here would silently drop them, so refuse instead —
	// reads stay permissive (load never errors on this), only writes bail.
	if data.Version > currentVersion {
		return fmt.Errorf("%s was written by a newer version of gtl (schema v%d, this build supports up to v%d) — upgrade gtl before making changes", r.Path, data.Version, currentVersion)
	}

	if err := os.MkdirAll(filepath.Dir(r.Path), platform.DirMode); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	if len(raw)+1 > maxReleaseStoreBytes {
		return fmt.Errorf("registry capacity exceeded")
	}
	if err := platform.AtomicWriteFile(r.Path, append(raw, '\n'), platform.PrivateFileMode); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(r.Path))
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// GetString extracts a string field from an allocation.
func GetString(a Allocation, key string) string {
	if v, ok := a[key].(string); ok {
		return v
	}
	return ""
}

// ExtractDatabases extracts the ordered database list from an allocation,
// handling both the "databases" array and the legacy single "database" field
// written by older gtl versions. Returns nil when neither is present.
func ExtractDatabases(a Allocation) []string {
	switch dbs := a["databases"].(type) {
	case []string:
		if len(dbs) > 0 {
			return dbs
		}
	case []any:
		result := make([]string, 0, len(dbs))
		for _, d := range dbs {
			if s, ok := d.(string); ok && s != "" {
				result = append(result, s)
			}
		}
		if len(result) > 0 {
			return result
		}
	}
	if db, ok := a["database"].(string); ok && db != "" {
		return []string{db}
	}
	return nil
}

// ExtractExtraDatabases returns the named auxiliary databases of an
// allocation, or nil for entries written from a positional database.extra.
func ExtractExtraDatabases(a Allocation) map[string]string {
	raw, ok := a["database_extra"].(map[string]any)
	if !ok {
		return nil
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		if s, ok := v.(string); ok && s != "" {
			out[k] = s
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ExtractExtraDatabaseKeys returns the names of an allocation's auxiliary
// databases, sorted — the same order they occupy in the "databases" array
// after the primary.
func ExtractExtraDatabaseKeys(a Allocation) []string {
	extras := ExtractExtraDatabases(a)
	if len(extras) == 0 {
		return nil
	}
	keys := make([]string, 0, len(extras))
	for k := range extras {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ExtractPorts extracts the port list from an allocation, handling both
// the "ports" array and legacy single "port" field.
func ExtractPorts(a Allocation) []int {
	if ps, ok := a["ports"].([]any); ok {
		result := make([]int, 0, len(ps))
		for _, p := range ps {
			if f, ok := p.(float64); ok {
				result = append(result, int(f))
			}
		}
		if len(result) > 0 {
			return result
		}
	}
	if p, ok := a["port"].(float64); ok {
		return []int{int(p)}
	}
	return nil
}
