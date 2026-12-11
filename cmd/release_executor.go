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
	// Notice receives the informational line for a passed gate that carries a
	// notice code, once per run. Nil discards it.
	Notice io.Writer
}

// Reason is a releaseReason code for a refused preflight gate. It travels only
// to stderr; Code stays the contract value.
type releaseExecutionError struct{ Code, Reason string }

func (e *releaseExecutionError) Error() string { return e.Code }

func releaseRefusal(code string) error { return &releaseExecutionError{Code: code} }

// Reason codes for a refused release preflight. They are printed as
// "gtl: release refused: <code>: <text>" and are stable for scripts; the texts
// are fixed so they never carry a path, host, user or environment value.
const (
	reasonDatabaseUnbound    = "database_unbound"
	reasonPGEnvironment      = "pg_environment"
	reasonDatabasePlan       = "database_plan"
	reasonConfigChanged      = "config_changed"
	reasonHooksChanged       = "hooks_changed"
	reasonTargetChanged      = "target_changed"
	reasonRemovalRefused     = "removal_refused"
	reasonOperationChanged   = "operation_changed"
	reasonAllocationChanged  = "allocation_changed"
	reasonManagedHosts       = "managed_hosts"
	reasonHostsPrivilege     = "hosts_privilege"
	reasonSupervisor         = "supervisor"
	reasonManagedDev         = "managed_dev"
	reasonCancelled          = "cancelled"
	reasonUnconfigured       = "unconfigured"
	reasonTargetAbsentSQLite = "target_absent_sqlite"
	reasonTargetAbsentConfig = "target_absent_config"
)

// Notice codes for a gate that passes with a changed plan. They are printed as
// "gtl: release notice: <code>: <text>" under the same fixed-text rule.
const (
	reasonTargetAbsent      = "target_absent"
	reasonTargetAbsentHooks = "target_absent_hooks_skipped"
)

var releaseNoticeText = map[string]string{
	reasonTargetAbsent:      "the worktree directory no longer exists; no release hooks were configured, worktree removal has nothing to remove and is recorded as completed, and the remaining phases run as requested",
	reasonTargetAbsentHooks: "the worktree directory no longer exists; its configured release hooks cannot run and are recorded as completed without running, so nothing they do (such as a dump before a database drop) has happened; the remaining phases run as requested",
}

var releaseReasonText = map[string]string{
	reasonDatabaseUnbound:    "database.host, database.port or database.user is unset and the creation defaults cannot be stated for this PostgreSQL client; set them in .treeline.yml",
	reasonPGEnvironment:      "a PG* environment variable other than PGPASSWORD or PGPASSFILE is set and could redirect the database connection",
	reasonDatabasePlan:       "the database cleanup plan could not be prepared",
	reasonConfigChanged:      "the database settings in .treeline.yml changed since the request was captured",
	reasonHooksChanged:       "the release hooks in .treeline.yml changed since the request was captured",
	reasonTargetChanged:      "the worktree directory or its Git identity changed",
	reasonRemovalRefused:     "the worktree cannot be removed as requested",
	reasonOperationChanged:   "the retained operation changed during this run",
	reasonAllocationChanged:  "the allocation or other worktrees' databases could not be confirmed",
	reasonManagedHosts:       "the managed hosts entries or router domain changed or could not be read",
	reasonHostsPrivilege:     "updating the managed hosts entries needs administrator privilege",
	reasonSupervisor:         "the dev server supervisor is still running or could not be verified",
	reasonManagedDev:         "the managed development release checks refused the target",
	reasonCancelled:          "the request was cancelled",
	reasonUnconfigured:       "this release executor is missing a required component",
	reasonTargetAbsentSQLite: "the worktree directory no longer exists and held its SQLite databases, so their drop cannot be checked",
	reasonTargetAbsentConfig: "the worktree directory no longer exists and the main worktree's .treeline.yml is not identical to the one captured with the request, so the database connection cannot be bound; restore that content there and resume",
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
		writeReleaseReason(w, refusal.Reason)
	}
}

func writeReleaseReason(w io.Writer, reason string) {
	text, ok := releaseReasonText[reason]
	if !ok {
		return
	}
	_, _ = fmt.Fprintf(w, "gtl: release refused: %s: %s\n", reason, text)
}

func writeReleaseNotice(w io.Writer, notice string) {
	text, ok := releaseNoticeText[notice]
	if !ok || w == nil {
		return
	}
	_, _ = fmt.Fprintf(w, "gtl: release notice: %s: %s\n", notice, text)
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
		if err := e.Registry.CheckReleaseReservations([]string{intent.Target.Path}); err != nil {
			return nil, releaseRefusal("reservation_refused")
		}
		prepared, _, err := e.Registry.PrepareRelease(intent)
		if err != nil {
			return nil, releaseRefusal("prepare_refused")
		}
		op = &prepared
	}
	noticed := map[string]bool{}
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
		if gateCode == "" && reason != "" && !noticed[reason] {
			noticed[reason] = true
			writeReleaseNotice(e.Notice, reason)
		}
		if ctx.Err() != nil {
			return op, releaseRefusal("cancelled")
		}
		token, err := e.Registry.BeginReleasePhase(intent.OperationID, next, op.Revision)
		if err != nil {
			latest, refusal := e.latest(intent.OperationID, "phase_refused")
			if gateCode != "" {
				// The registry refused to record the gate, which a replaced
				// target causes; the gate's reason still says why.
				refusal = &releaseExecutionError{Code: "phase_refused", Reason: reason}
			}
			return latest, refusal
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
