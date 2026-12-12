package cmd

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"strings"
	"syscall"
	"time"

	"github.com/git-treeline/cli/internal/format"
	"github.com/git-treeline/cli/internal/process"
	"github.com/git-treeline/cli/internal/registry"
	"github.com/git-treeline/cli/internal/runtimeowner"
	"github.com/git-treeline/cli/internal/supervisor"
	"github.com/google/uuid"
)

// prepareRuntimeStart registers a new launch while the caller holds lifecycle
// exclusion. Whatever the previous launch left behind, receipt or not, only
// something that is still running can refuse the new one.
func prepareRuntimeStart(ctx context.Context, reg *registry.Registry, locks *registry.LifecycleLocks, store *runtimeowner.Store, target registry.TargetIdentity, selected []startHookEntry, port int, configRevision string) (runtimeHandoff, error) {
	refuse := errors.New("runtime start ownership unavailable")
	if ctx.Err() != nil || reg == nil || store == nil || registry.VerifyReleaseTarget(target) != nil {
		return runtimeHandoff{}, refuse
	}
	revision, err := format.DatabaseCleanupConfigRevision(target.Path)
	if err != nil || revision != configRevision {
		return runtimeHandoff{}, refuse
	}
	allocation, err := reg.FindForRelease(target.Path)
	if err != nil || allocation == nil {
		return runtimeHandoff{}, refuse
	}
	prior, err := registry.AllocationRuntimeBinding(allocation)
	if err != nil || prior.Kind == "unknown" {
		return runtimeHandoff{}, refuse
	}
	ref := registry.AllocationRef{Kind: "allocated", Generation: registry.GetString(allocation, "allocation_generation")}
	if prior.Kind == "supervisor" {
		record, err := store.Get(ctx, prior.Generation)
		if err != nil && !errors.Is(err, runtimeowner.ErrUnknown) {
			return runtimeHandoff{}, err
		}
		if err == nil && record.Owner != nil {
			if err := requireSupervisorGone(*record.Owner); err != nil {
				return runtimeHandoff{}, err
			}
		}
	}
	if err := requireServerGone(supervisor.SocketPath(target.Path), port); err != nil {
		return runtimeHandoff{}, err
	}
	h, err := captureRuntimeHandoff(runtimeowner.Binding{Target: target, Allocation: ref, Generation: uuid.NewString(), ConfigDigest: revision}, selected, port)
	if err != nil {
		return runtimeHandoff{}, err
	}
	if err := store.Clear(ctx, h.Binding, requireSupervisorGone); err != nil {
		return runtimeHandoff{}, err
	}
	if _, err := reg.RegisterRuntime(locks, target, ref.Generation, prior, h.Binding.Generation); err != nil {
		return runtimeHandoff{}, err
	}
	if _, err := store.Prepare(ctx, h.Binding); err != nil {
		return runtimeHandoff{}, err
	}
	return h, nil
}

func requireSupervisorGone(owner runtimeowner.Owner) error {
	if !runtimeowner.VerifyOwner(owner) {
		return nil
	}
	return errSupervisorSilent(owner.PID)
}

func errSupervisorSilent(pid int) error {
	return &CliError{
		Message: fmt.Sprintf("The supervisor of an earlier start (pid %d) is still running for this worktree, but gtl can no longer use it.", pid),
		Hint:    fmt.Sprintf("Stop it with 'kill %d' ('kill -9 %d' if it stays), then run 'gtl start'.", pid, pid),
	}
}

// requireServerGone needs no record of the earlier server, which is lost when
// the machine restarts. It looks at what would still be there if one was alive:
// its supervisor's socket, its process group and its port.
func requireServerGone(socket string, port int) error {
	_, err := supervisor.SendWithTimeout(socket, "status", 5*time.Second)
	if err == nil {
		return &CliError{
			Message: "A supervisor is still running for this worktree, but gtl has lost its record of it.",
			Hint:    fmt.Sprintf("End it with 'kill -9 $(lsof -t %s)', then run 'gtl start'.", socket),
		}
	}
	if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ECONNREFUSED) {
		return fmt.Errorf("could not tell whether this worktree's server is still running: %w", err)
	}
	if group := supervisor.SurvivingChild(socket); group != 0 {
		return &CliError{
			Message: fmt.Sprintf("This worktree's server from an earlier start is still running without its supervisor (process group %d).", group),
			Hint:    fmt.Sprintf("Stop it with 'kill -- -%d', then run 'gtl start'.", group),
		}
	}
	return requirePortFree(port)
}

func requirePortFree(port int) error {
	if port == 0 {
		return nil
	}
	var holders []string
	var pids []int
	for _, listener := range process.ListenersOnPort(port) {
		holders = append(holders, fmt.Sprintf("%s (pid %d)", listener.Name, listener.PID))
		pids = append(pids, listener.PID)
	}
	if len(holders) > 0 {
		return &CliError{
			Message: fmt.Sprintf("Port %d, which this worktree's server needs, is in use by %s.", port, strings.Join(holders, ", ")),
			Hint:    fmt.Sprintf("gtl did not stop it. If you don't need it, stop it with 'kill %s', then run 'gtl start'.", joinPIDs(pids)),
		}
	}
	// lsof does not show another user's processes.
	for _, host := range []string{"127.0.0.1", "::1"} {
		conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, fmt.Sprint(port)), 300*time.Millisecond)
		if err != nil {
			continue
		}
		_ = conn.Close()
		return &CliError{
			Message: fmt.Sprintf("Port %d, which this worktree's server needs, is in use by a process gtl cannot see.", port),
			Hint:    fmt.Sprintf("Find it with 'sudo lsof -nP -iTCP:%d -sTCP:LISTEN' and stop it, then run 'gtl start'.", port),
		}
	}
	return nil
}
