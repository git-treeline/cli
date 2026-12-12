package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"

	"github.com/git-treeline/cli/internal/database"
	"github.com/git-treeline/cli/internal/format"
	"github.com/git-treeline/cli/internal/registry"
)

// releaseExecutor runs only through adapters that establish the entire remaining
// plan's prerequisites, including post-hook recovery and runtime quiescence.
// It does not advertise a capability or supply best-effort cleanup adapters.
type releaseExecutor struct {
	Registry  *registry.Registry
	HeldLocks *registry.LifecycleLocks
	Acquire   func(context.Context, []string) (*registry.LifecycleLocks, error)
	// Preflight returns the gate result and, for a refusal, a reason code.
	Preflight func(context.Context, registry.ReleaseOperation) (registry.PhaseResult, string)
	RunPhase  func(context.Context, registry.ReleaseOperation, registry.ReleasePhase) registry.PhaseResult
	// RecoverSupervisor only observes a durable exact-generation outcome. It must never send shutdown or replay hooks.
	RecoverSupervisor func(context.Context, registry.ReleaseOperation) bool
	// Notes are note codes for things the caller should know about a release
	// that went on. Like a refusal reason, they travel only to stderr.
	Notes []string
}

// Reason is a releaseReason code for a refused preflight gate. It travels only
// to stderr; Code stays the contract value. Holder is the operation that holds
// the reservation behind a reservation_held reason.
type releaseExecutionError struct{ Code, Reason, Holder string }

func (e *releaseExecutionError) Error() string { return e.Code }

func releaseRefusal(code string) error { return &releaseExecutionError{Code: code} }

func reservationRefusal(err error) error {
	refusal := &releaseExecutionError{Code: "reservation_refused"}
	var held *registry.ReservationError
	if errors.As(err, &held) {
		refusal.Reason, refusal.Holder = reasonReservationHeld, held.OperationID
	}
	return refusal
}

// Reason codes for a refused release. They are printed as
// "gtl: release refused: <code>: <text>" and are stable for scripts; the texts
// are fixed so they never carry a path, host, user or environment value.
// reservation_held alone adds a value: the operation ID holding the target.
const (
	reasonDatabaseUnbound   = "database_unbound"
	reasonPGEnvironment     = "pg_environment"
	reasonDatabasePlan      = "database_plan"
	reasonConfigChanged     = "config_changed"
	reasonHooksChanged      = "hooks_changed"
	reasonTargetChanged     = "target_changed"
	reasonRemovalRefused    = "removal_refused"
	reasonOperationChanged  = "operation_changed"
	reasonAllocationChanged = "allocation_changed"
	reasonSupervisor        = "supervisor"
	reasonManagedDev        = "managed_dev"
	reasonCancelled         = "cancelled"
	reasonUnconfigured      = "unconfigured"
	reasonReservationHeld   = "reservation_held"
)

// Note codes, printed as "gtl: release note: <code>: <text>" under the same rules.
const (
	noteHostsPrivilege = "hosts_privilege"
	noteManagedHosts   = "managed_hosts"
	noteSuperseded     = "superseded"
)

var releaseNoteText = map[string]string{
	noteHostsPrivilege: "editing /etc/hosts needs administrator privilege, so the worktree's managed entry was left in place; the next gtl serve hosts sync removes it",
	noteManagedHosts:   "the managed /etc/hosts entries could not be checked or updated, so the worktree's entry may remain; the next successful gtl serve hosts sync removes it",
	noteSuperseded:     "this release replaced an earlier operation for the same worktree that had not cleaned anything up",
}

func writeReleaseNotes(w io.Writer, executor *releaseExecutor) {
	for _, note := range executor.Notes {
		_, _ = fmt.Fprintf(w, "gtl: release note: %s: %s\n", note, releaseNoteText[note])
	}
}

var releaseReasonText = map[string]string{
	reasonDatabaseUnbound:   "database.host, database.port or database.user is unset and the creation defaults cannot be stated for this PostgreSQL client; set them in .treeline.yml",
	reasonPGEnvironment:     "a PG* environment variable other than PGPASSWORD or PGPASSFILE is set and could redirect the database connection",
	reasonDatabasePlan:      "the database cleanup plan could not be prepared",
	reasonConfigChanged:     "the database settings in .treeline.yml changed since the request was captured",
	reasonHooksChanged:      "the release hooks in .treeline.yml changed since the request was captured",
	reasonTargetChanged:     "the worktree directory or its Git identity changed",
	reasonRemovalRefused:    "the worktree cannot be removed as requested",
	reasonOperationChanged:  "the retained operation changed during this run",
	reasonAllocationChanged: "the allocation or other worktrees' databases could not be confirmed",
	reasonSupervisor:        "the dev server supervisor is still running or could not be verified",
	reasonManagedDev:        "the managed development release checks refused the target",
	reasonCancelled:         "the request was cancelled",
	reasonUnconfigured:      "this release executor is missing a required component",
	reasonReservationHeld:   "an unfinished release that may have cleaned something up holds this worktree; run gtl release status or gtl release resume with operation",
}

// databaseCleanupReason names a refused checked-cleanup plan.
func databaseCleanupReason(err error) string {
	switch {
	case errors.Is(err, database.ErrCleanupAmbient):
		return reasonPGEnvironment
	case errors.Is(err, database.ErrCleanupUnbound):
		return reasonDatabaseUnbound
	case errors.Is(err, format.ErrDatabaseCleanupConfig):
		return reasonConfigChanged
	}
	return reasonDatabasePlan
}

// printReleaseReason writes the one-line refusal reason carried by err, if any.
func printReleaseReason(w io.Writer, err error) {
	var refusal *releaseExecutionError
	if errors.As(err, &refusal) && refusal.Reason != "" {
		writeReleaseReason(w, refusal.Reason, refusal.Holder)
	}
}

func writeReleaseReason(w io.Writer, reason, holder string) {
	text, ok := releaseReasonText[reason]
	if !ok {
		return
	}
	if holder != "" {
		text += " " + holder
	}
	_, _ = fmt.Fprintf(w, "gtl: release refused: %s: %s\n", reason, text)
}

func (e *releaseExecutor) Start(ctx context.Context, intent registry.ReleaseRequest) (*registry.ReleaseOperation, error) {
	return e.run(ctx, intent, false)
}

func (e *releaseExecutor) Resume(ctx context.Context, intent registry.ReleaseRequest) (*registry.ReleaseOperation, error) {
	return e.run(ctx, intent, true)
}

func (e *releaseExecutor) run(ctx context.Context, intent registry.ReleaseRequest, resume bool) (*registry.ReleaseOperation, error) {
	if e.Registry == nil || e.Preflight == nil || e.RunPhase == nil {
		return nil, releaseRefusal("executor_unconfigured")
	}
	// The caller and adapters cannot change the binding held by this invocation.
	if intent.RuntimeBinding != nil {
		binding := *intent.RuntimeBinding
		intent.RuntimeBinding = &binding
	}
	if intent.Target.Common != nil {
		common := *intent.Target.Common
		intent.Target.Common = &common
	}
	acquire := e.Acquire
	if acquire == nil {
		acquire = acquireCommandLifecycleLocks
	}
	locks := e.HeldLocks
	if locks != nil {
		if !slices.Contains(locks.Paths(), intent.Target.Path) {
			return nil, releaseRefusal("execution_lock_unavailable")
		}
	} else {
		var err error
		locks, err = acquire(ctx, []string{intent.Target.Path})
		if err != nil || locks == nil {
			return nil, releaseRefusal("execution_lock_unavailable")
		}
		// Cleanup does not change the completed operation or its receipt.
		defer func() { _ = locks.Close() }()
	}

	op, err := e.Registry.GetRelease(intent.OperationID)
	if err != nil {
		return nil, releaseRefusal("registry_unavailable")
	}
	if op != nil {
		if !reflect.DeepEqual(op.ReleaseRequest, intent) {
			return op, releaseRefusal("binding_conflict")
		}
	} else {
		if resume {
			return nil, releaseRefusal("not_found")
		}
		superseded, err := e.Registry.CheckNewRelease(intent.Target.Path)
		if err != nil {
			return nil, reservationRefusal(err)
		}
		prepared, _, err := e.Registry.PrepareRelease(intent)
		if err != nil {
			return nil, releaseRefusal("prepare_refused")
		}
		if len(superseded) > 0 {
			e.Notes = append(e.Notes, noteSuperseded)
		}
		op = &prepared
	}
	for {
		if op.Outcome() == "completed" {
			return op, nil
		}
		if op.Outcome() == "uncertain" {
			recovered := false
			if e.RecoverSupervisor != nil && ctx.Err() == nil {
				for _, phase := range op.Phases {
					if phase.Name == registry.PhaseSupervisor && phase.State == "started" && e.RecoverSupervisor(ctx, cloneReleaseOperation(*op)) {
						updated, err := e.Registry.RecordReleasePhase(registry.PhaseToken{OperationID: op.OperationID, Phase: phase.Name, Attempt: phase.Attempt}, registry.PhaseResult{State: "completed", Code: "ok"})
						if err != nil {
							return e.latest(intent.OperationID, "receipt_unavailable")
						}
						op, recovered = &updated, true
						break
					}
				}
			}
			if recovered {
				continue
			}
			return op, releaseRefusal("uncertain")
		}
		if ctx.Err() != nil {
			return op, releaseRefusal("cancelled")
		}
		var next registry.ReleasePhase
		for _, phase := range op.Phases {
			if phase.State != "completed" {
				next = phase.Name
				break
			}
		}
		gate, reason := e.Preflight(ctx, cloneReleaseOperation(*op))
		gateCode := ""
		if gate.State != "completed" || gate.Code != "ok" {
			gateCode = "preflight_blocked"
			if gate.State != "blocked" || !validReleaseBlockedCode(gate.Code) {
				// No effect ran. An unavailable prerequisite is a blocked gate,
				// not evidence of an uncertain external dispatch.
				gate = registry.PhaseResult{State: "blocked", Code: "failed"}
				gateCode = "preflight_unavailable"
			}
		}
		if ctx.Err() != nil {
			return op, releaseRefusal("cancelled")
		}
		token, err := e.Registry.BeginReleasePhase(intent.OperationID, next, op.Revision)
		if err != nil {
			return e.latest(intent.OperationID, "phase_refused")
		}
		if gateCode != "" {
			if _, err := e.Registry.RecordReleasePhase(token, gate); err != nil {
				return e.latest(intent.OperationID, "receipt_unavailable")
			}
			latest, _ := e.latest(intent.OperationID, gateCode)
			return latest, &releaseExecutionError{Code: gateCode, Reason: reason}
		}
		started, err := e.Registry.GetRelease(intent.OperationID)
		if err != nil || started == nil {
			return e.latest(intent.OperationID, "receipt_unavailable")
		}
		if ctx.Err() != nil {
			// Begin is durable but no dispatch occurred; retain its conservative
			// uncertainty rather than inventing a phase completion.
			return started, releaseRefusal("cancelled")
		}
		if next == registry.PhaseAllocation {
			retired, err := e.Registry.RetireReleaseAllocation(token)
			if err != nil {
				return e.latest(intent.OperationID, "receipt_unavailable")
			}
			op = &retired
			continue
		}
		result := e.RunPhase(ctx, cloneReleaseOperation(*started), next)
		if !validReleaseEffectResult(result, next, intent.Policy) {
			result = registry.PhaseResult{State: "uncertain", Code: "unknown"}
		}
		if next == registry.PhaseSupervisor && result.State == "uncertain" {
			// Keep the original attempt eligible for read-only receipt recovery;
			// BeginReleasePhase still refuses another dispatch of this attempt.
			return started, releaseRefusal("uncertain")
		}
		updated, err := e.Registry.RecordReleasePhase(token, result)
		if err != nil {
			return e.latest(intent.OperationID, "receipt_unavailable")
		}
		op = &updated
		if result.State != "completed" {
			return op, releaseRefusal(result.State)
		}
	}
}

func (e *releaseExecutor) latest(id string, code string) (*registry.ReleaseOperation, error) {
	if current, err := e.Registry.GetRelease(id); err == nil && current != nil {
		return current, releaseRefusal(code)
	}
	return nil, releaseRefusal(code)
}

func cloneReleaseOperation(op registry.ReleaseOperation) registry.ReleaseOperation {
	data, _ := json.Marshal(op)
	var cloned registry.ReleaseOperation
	_ = json.Unmarshal(data, &cloned)
	return cloned
}

func validReleaseBlockedCode(code string) bool {
	return code == "failed" || code == "privilege_required" || code == "config_changed" || code == "identity_changed"
}

func validReleaseEffectResult(result registry.PhaseResult, phase registry.ReleasePhase, policy registry.ReleasePolicy) bool {
	switch result.State {
	case "completed":
		return result.Code == "ok" || result.Code == "ignored_hook_failure" && policy.IgnoreHookFailure && (phase == registry.PhasePreHook || phase == registry.PhasePostHook)
	case "blocked":
		return validReleaseBlockedCode(result.Code)
	case "uncertain":
		return result.Code == "unknown"
	}
	return false
}
