package registry

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

// RuntimeBinding identifies the exact runtime whose completion release needs.
// Unknown is deliberately different from a fresh, never-started enrollment.
// adopted_quiescent is different from both: it certifies only that, when a
// legacy allocation was inspected, nothing of its runtime was found running,
// and Evidence records what was checked. It is not a claim about history.
type RuntimeBinding struct {
	Kind       string           `json:"kind"`
	Generation string           `json:"generation,omitempty"`
	Evidence   AdoptionEvidence `json:"evidence,omitzero"`
}

// AdoptionEvidence records the inspection that adopted a legacy allocation.
type AdoptionEvidence struct {
	ObservedAt      string          `json:"observed_at"`
	GTLVersion      string          `json:"gtl_version"`
	WorktreePresent bool            `json:"worktree_present"`
	Checks          []AdoptionCheck `json:"checks"`
}

// AdoptionCheck is one observation made during adoption. Only results that
// show nothing running can be recorded; any other result refuses adoption.
type AdoptionCheck struct {
	Check  string `json:"check"`
	Target string `json:"target"`
	Result string `json:"result"`
}

const maxAdoptionChecks = 256

var adoptionCheckResults = map[string][]string{
	"supervisor_socket":        {"absent", "stale"},
	"legacy_supervisor_socket": {"absent", "stale"},
	"supervisor_pid":           {"absent", "not_running"},
	"supervisor_child_pid":     {"absent", "not_running"},
	"tcp_port":                 {"free", "free_loopback"},
	"server_pid":               {"absent", "not_running"},
}

func (e AdoptionEvidence) zero() bool {
	return e.ObservedAt == "" && e.GTLVersion == "" && !e.WorktreePresent && e.Checks == nil
}

func validAdoptionEvidence(e AdoptionEvidence) bool {
	observed, err := time.Parse(time.RFC3339, e.ObservedAt)
	if err != nil || observed.UTC().Format(time.RFC3339) != e.ObservedAt || e.GTLVersion == "" || !boundedText(e.GTLVersion, 128) || len(e.Checks) == 0 || len(e.Checks) > maxAdoptionChecks {
		return false
	}
	for _, check := range e.Checks {
		if check.Target == "" || !boundedText(check.Target, 4096) || !slices.Contains(adoptionCheckResults[check.Check], check.Result) {
			return false
		}
	}
	return true
}

func validRuntimeBinding(binding RuntimeBinding) bool {
	if binding.Kind == "adopted_quiescent" {
		return binding.Generation == "" && validAdoptionEvidence(binding.Evidence)
	}
	return binding.Evidence.zero() && ((binding.Kind == "never_started" || binding.Kind == "unknown") && binding.Generation == "" || binding.Kind == "supervisor" && canonicalUUID(binding.Generation))
}

// NoRuntime reports a binding under which release has no runtime to stop:
// a fresh enrollment that never started, or a legacy allocation adopted after
// an inspection found nothing running. Every other release check still applies.
func (b RuntimeBinding) NoRuntime() bool {
	return b.Kind == "never_started" || b.Kind == "adopted_quiescent"
}

// SameRuntimeBinding compares bindings including adoption evidence.
func SameRuntimeBinding(a, b RuntimeBinding) bool {
	return reflect.DeepEqual(a, b)
}

// AllocationRuntimeBinding never infers freshness from legacy absence.
func AllocationRuntimeBinding(allocation Allocation) (RuntimeBinding, error) {
	value, present := allocation["runtime_binding"]
	if !present {
		return RuntimeBinding{Kind: "unknown"}, nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return RuntimeBinding{}, err
	}
	var binding RuntimeBinding
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&binding); err != nil || !validRuntimeBinding(binding) {
		return RuntimeBinding{}, fmt.Errorf("invalid runtime binding")
	}
	canonical, _ := json.Marshal(binding)
	var originalValue, canonicalValue any
	_ = json.Unmarshal(raw, &originalValue)
	_ = json.Unmarshal(canonical, &canonicalValue)
	if !reflect.DeepEqual(originalValue, canonicalValue) {
		return RuntimeBinding{}, fmt.Errorf("noncanonical runtime binding")
	}
	return binding, nil
}

func withRuntimeTargetLock(locks *LifecycleLocks, target TargetIdentity, fn func() error) error {
	if locks == nil {
		return fmt.Errorf("runtime binding requires lifecycle lock")
	}
	locks.mu.Lock()
	defer locks.mu.Unlock()
	if locks.closed || !slices.Contains(locks.paths, target.Path) {
		return fmt.Errorf("runtime target lifecycle lock is not held")
	}
	return fn()
}

// EnrollFreshAllocation creates an allocation in the same locked operation that
// certifies it has never started. The caller must own the fresh supported
// creation sequence; this API must not be used to adopt an existing worktree's
// legacy runtime. Existing allocation paths and supplied identities are refused.
func (r *Registry) EnrollFreshAllocation(locks *LifecycleLocks, target TargetIdentity, entry Allocation) (Allocation, error) {
	return r.EnrollFreshAllocationTx(locks, target, func(UsedResources) (Allocation, error) { return entry, nil })
}

// EnrollFreshAllocationTx selects resources and certifies fresh enrollment in
// one registry transaction, under the caller's creation lifecycle lock.
func (r *Registry) EnrollFreshAllocationTx(locks *LifecycleLocks, target TargetIdentity, compute func(UsedResources) (Allocation, error)) (Allocation, error) {
	if compute == nil {
		return nil, fmt.Errorf("fresh allocation computation is required")
	}
	var result Allocation
	err := withRuntimeTargetLock(locks, target, func() error {
		return r.registryTransaction(func(data *RegistryData) error {
			if err := verifyTarget(target, false); err != nil {
				return err
			}
			if err := reservationFor(data, target.Path); err != nil {
				return err
			}
			if allocationAt(*data, target.Path) != nil {
				return fmt.Errorf("fresh enrollment target is already allocated")
			}
			entry, err := compute(UsedResources{Ports: allocationsUsedPorts(data.Allocations), RedisDbs: allocationsUsedRedisDbs(data.Allocations)})
			if err != nil {
				return err
			}
			if _, exists := entry["allocation_generation"]; exists {
				return fmt.Errorf("fresh enrollment cannot supply generation")
			}
			if _, exists := entry["runtime_binding"]; exists {
				return fmt.Errorf("fresh enrollment cannot supply runtime binding")
			}
			raw, err := json.Marshal(entry)
			if err != nil {
				return err
			}
			var allocation Allocation
			if err := json.Unmarshal(raw, &allocation); err != nil {
				return err
			}
			if allocation == nil {
				return fmt.Errorf("fresh allocation is required")
			}
			if err := verifyTarget(target, false); err != nil {
				return err
			}
			if path := GetString(allocation, "worktree"); path != "" && resolvePath(path) != target.Path {
				return fmt.Errorf("fresh allocation target mismatch")
			}
			if allocation["allocated_at"] == nil {
				allocation["allocated_at"] = time.Now().UTC().Format(time.RFC3339)
			}
			allocation["worktree"] = target.Path
			allocation["allocation_generation"] = uuid.NewString()
			allocation["runtime_binding"] = RuntimeBinding{Kind: "never_started"}
			// Fresh creation does not adopt existing runtimes. Preserve legacy
			// allocations with unknown ownership in the same atomic transaction.
			data.Version = max(data.Version, 4)
			upgradeEnrollments(data)
			data.Allocations = append(data.Allocations, allocation)
			result = allocation
			return nil
		}, true)
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// RegisterRuntime persists the generation before launch effects. A supervisor
// predecessor may only be replaced after the caller verifies its exact durable
// completed outcome under the held lifecycle lock. Unknown ownership cannot be
// adopted. An identical generation is an observation, not permission to launch
// again after an interrupted registration.
func (r *Registry) RegisterRuntime(locks *LifecycleLocks, target TargetIdentity, allocationGeneration string, expected RuntimeBinding, generation string) (Allocation, error) {
	var result Allocation
	err := withRuntimeTargetLock(locks, target, func() error {
		return r.registryTransaction(func(data *RegistryData) error {
			if data.Version < 4 || !canonicalUUID(allocationGeneration) || !validRuntimeBinding(expected) || expected.Kind == "unknown" || !canonicalUUID(generation) {
				return fmt.Errorf("invalid runtime registration")
			}
			if err := verifyTarget(target, false); err != nil {
				return err
			}
			if err := reservationFor(data, target.Path); err != nil {
				return err
			}
			allocation := allocationAt(*data, target.Path)
			if allocation == nil || GetString(allocation, "allocation_generation") != allocationGeneration {
				return fmt.Errorf("runtime allocation changed")
			}
			binding, err := AllocationRuntimeBinding(allocation)
			next := RuntimeBinding{Kind: "supervisor", Generation: generation}
			if err != nil || !SameRuntimeBinding(binding, expected) && !SameRuntimeBinding(binding, next) {
				return fmt.Errorf("runtime predecessor changed")
			}
			allocation["runtime_binding"] = next
			result = allocation
			return nil
		}, true)
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// AdoptLegacyRuntime records adopted_quiescent for an allocation whose runtime
// ownership is unknown. It never writes never_started: the caller observed that
// nothing was running, which says nothing about whether it ever ran. The caller
// must hold the target's lifecycle lock across its inspection and this call, and
// expected is the allocation it inspected; any change since refuses, so ports
// added after the inspection cannot be adopted unchecked. The directory need not
// exist. A binding that already needs no stop is returned unchanged with false;
// a supervisor binding is refused, since its runtime is known.
func (r *Registry) AdoptLegacyRuntime(locks *LifecycleLocks, path string, expected Allocation, evidence AdoptionEvidence) (RuntimeBinding, bool, error) {
	adopted := RuntimeBinding{Kind: "adopted_quiescent", Evidence: evidence}
	if !validRuntimeBinding(adopted) {
		return RuntimeBinding{}, false, fmt.Errorf("invalid adoption evidence")
	}
	var result RuntimeBinding
	changed := false
	err := withRuntimeTargetLock(locks, TargetIdentity{Path: path}, func() error {
		return r.registryTransaction(func(data *RegistryData) error {
			if err := reservationFor(data, path); err != nil {
				return err
			}
			allocation := allocationAt(*data, path)
			if allocation == nil {
				return fmt.Errorf("adoption target is not allocated")
			}
			binding, err := AllocationRuntimeBinding(allocation)
			if err != nil {
				return err
			}
			if binding.NoRuntime() {
				result = binding
				return nil
			}
			if binding.Kind != "unknown" {
				return fmt.Errorf("runtime ownership is not legacy")
			}
			if !sameJSON(allocation, expected) {
				return fmt.Errorf("adoption target changed")
			}
			data.Version = max(data.Version, 4)
			upgradeEnrollments(data)
			allocation["runtime_binding"] = adopted
			result, changed = adopted, true
			return nil
		}, true)
	})
	if err != nil {
		return RuntimeBinding{}, false, err
	}
	return result, changed, nil
}

// CaptureReleaseTarget captures the canonical directory and Git-common identity
// without trusting inherited Git redirection or adopting runtime ownership.
func CaptureReleaseTarget(path string) (TargetIdentity, error) {
	canonical, err := CanonicalLifecycleTarget(path)
	if err != nil {
		return TargetIdentity{}, err
	}
	directory, err := directoryIdentity(canonical)
	if err != nil {
		return TargetIdentity{}, err
	}
	target := TargetIdentity{Path: canonical, Directory: directory}
	raw, gitErr := identityGit(canonical, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if gitErr == nil {
		commonPath := strings.TrimSuffix(string(raw), "\n")
		if commonPath == string(raw) || !filepath.IsAbs(commonPath) {
			return TargetIdentity{}, fmt.Errorf("git common identity unavailable")
		}
		commonPath, err = filepath.EvalSymlinks(commonPath)
		if err != nil {
			return TargetIdentity{}, err
		}
		commonDirectory, err := directoryIdentity(commonPath)
		if err != nil {
			return TargetIdentity{}, err
		}
		target.Common = &CommonIdentity{Path: commonPath, DirectoryIdentity: commonDirectory}
	}
	if err := VerifyReleaseTarget(target); err != nil {
		return TargetIdentity{}, err
	}
	return target, nil
}
