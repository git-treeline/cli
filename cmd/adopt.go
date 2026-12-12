package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/git-treeline/cli/internal/process"
	"github.com/git-treeline/cli/internal/registry"
	"github.com/git-treeline/cli/internal/style"
	"github.com/git-treeline/cli/internal/supervisor"
	"github.com/spf13/cobra"
)

func init() {
	rootCmd.AddCommand(newAdoptCommand(""))
}

// Adoption refusal reasons. They are stable for scripts and hosts; the texts
// are fixed so they never carry a path, port or environment value.
const (
	adoptSupervisorSocketLive       = "supervisor_socket_live"
	adoptLegacySupervisorSocketLive = "legacy_supervisor_socket_live"
	adoptSupervisorPIDLive          = "supervisor_pid_live"
	adoptPortListening              = "port_listening"
	adoptServerPIDLive              = "server_pid_live"
	adoptInspectionIncomplete       = "inspection_incomplete"
)

var adoptReasonText = map[string]string{
	adoptSupervisorSocketLive:       "the worktree's supervisor socket accepts connections",
	adoptLegacySupervisorSocketLive: "a supervisor socket from an older gtl accepts connections",
	adoptSupervisorPIDLive:          "a supervisor pid file names a running process",
	adoptPortListening:              "a process listens on a port allocated to the worktree",
	adoptServerPIDLive:              "the worktree's server pid file names a running process",
	adoptInspectionIncomplete:       "a runtime check could not reach a definite answer",
}

type probeState string

const (
	probeAbsent    probeState = "absent"
	probeStale     probeState = "stale"
	probeLive      probeState = "live"
	probeUncertain probeState = "uncertain"
)

// adoptionDeps are the observations adoption makes. Each must report
// uncertain rather than absent when it cannot tell.
type adoptionDeps struct {
	// socket dials a Unix socket without sending anything: absent when no file
	// exists, stale when the connection is refused, live when it is accepted.
	socket func(path string) probeState
	// pidFile reads a pid file and when it was written; os.ErrNotExist when absent.
	pidFile func(path string) (int, time.Time, error)
	// running reports whether pid (or, for group, its process group) still
	// runs and could be the process that wrote a file at written.
	running func(pid int, written time.Time, group bool) bool
	// port reports absent (no listener), live or uncertain; loopbackOnly is true when
	// only loopback connections could be checked.
	port func(port int) (state probeState, loopbackOnly bool)
	now  func() time.Time
}

type adoptionRefusal struct{ Reason, Detail string }

func (r *adoptionRefusal) Error() string { return r.Reason }

// inspectLegacyRuntime looks for anything of the allocation's runtime still
// running. It refuses on the first sign of one, and on any check it cannot
// settle; it never infers a stopped runtime from a check it could not make.
func inspectLegacyRuntime(deps adoptionDeps, path string, allocation registry.Allocation) (registry.AdoptionEvidence, *adoptionRefusal) {
	info, err := os.Stat(path)
	evidence := registry.AdoptionEvidence{
		ObservedAt:      deps.now().UTC().Format(time.RFC3339),
		GTLVersion:      Version,
		WorktreePresent: err == nil && info.IsDir(),
	}
	record := func(check, target, result string) {
		evidence.Checks = append(evidence.Checks, registry.AdoptionCheck{Check: check, Target: target, Result: result})
	}
	refuse := func(reason, detail string) (registry.AdoptionEvidence, *adoptionRefusal) {
		return registry.AdoptionEvidence{}, &adoptionRefusal{Reason: reason, Detail: detail}
	}
	pidCheck := func(check, file string, group bool, liveReason string) *adoptionRefusal {
		pid, written, err := deps.pidFile(file)
		if errors.Is(err, os.ErrNotExist) {
			record(check, file, "absent")
			return nil
		}
		if err != nil || pid <= 1 {
			return &adoptionRefusal{adoptInspectionIncomplete, "unreadable pid file " + file}
		}
		if deps.running(pid, written, group) {
			return &adoptionRefusal{liveReason, fmt.Sprintf("%s names running pid %d", file, pid)}
		}
		record(check, file, "not_running")
		return nil
	}

	type socketCandidate struct{ check, path, liveReason string }
	sockets := []socketCandidate{{"supervisor_socket", supervisor.SocketPath(path), adoptSupervisorSocketLive}}
	var legacy []string
	for _, worktree := range []string{path, registry.GetString(allocation, "worktree")} {
		for _, candidate := range supervisor.LegacySocketPaths(worktree) {
			if !slices.Contains(legacy, candidate) {
				legacy = append(legacy, candidate)
				sockets = append(sockets, socketCandidate{"legacy_supervisor_socket", candidate, adoptLegacySupervisorSocketLive})
			}
		}
	}
	for _, s := range sockets {
		switch deps.socket(s.path) {
		case probeAbsent:
			record(s.check, s.path, "absent")
		case probeStale:
			record(s.check, s.path, "stale")
		case probeLive:
			return refuse(s.liveReason, s.path+" accepts connections")
		default:
			return refuse(adoptInspectionIncomplete, "could not tell whether "+s.path+" is live")
		}
		if r := pidCheck("supervisor_pid", supervisor.PidPath(s.path), false, adoptSupervisorPIDLive); r != nil {
			return refuse(r.Reason, r.Detail)
		}
		if r := pidCheck("supervisor_child_pid", supervisor.ChildPidPath(s.path), true, adoptSupervisorPIDLive); r != nil {
			return refuse(r.Reason, r.Detail)
		}
	}
	for _, port := range registry.ExtractPorts(allocation) {
		state, loopbackOnly := deps.port(port)
		switch state {
		case probeAbsent:
			result := "free"
			if loopbackOnly {
				result = "free_loopback"
			}
			record("tcp_port", strconv.Itoa(port), result)
		case probeLive:
			return refuse(adoptPortListening, fmt.Sprintf("port %d has a listener", port))
		default:
			return refuse(adoptInspectionIncomplete, fmt.Sprintf("could not tell whether port %d has a listener", port))
		}
	}
	if evidence.WorktreePresent {
		// Rails and other Rack servers write this file; gtl already reads it
		// when a start finds the port occupied.
		if r := pidCheck("server_pid", filepath.Join(path, "tmp", "pids", "server.pid"), false, adoptServerPIDLive); r != nil {
			return refuse(r.Reason, r.Detail)
		}
	}
	return evidence, nil
}

func productionAdoptionDeps() adoptionDeps {
	return adoptionDeps{socket: probeUnixSocket, pidFile: readAdoptionPIDFile, running: adoptionPIDRunning, port: probeTCPPort, now: time.Now}
}

// legacyAdoptionDeps is replaced in tests.
var legacyAdoptionDeps = productionAdoptionDeps

func probeUnixSocket(path string) probeState {
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return probeAbsent
	} else if err != nil {
		return probeUncertain
	}
	conn, err := net.DialTimeout("unix", path, time.Second)
	if err == nil {
		_ = conn.Close()
		return probeLive
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return probeStale
	}
	if errors.Is(err, syscall.ENOENT) {
		return probeAbsent
	}
	return probeUncertain
}

func readAdoptionPIDFile(path string) (int, time.Time, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return 0, time.Time{}, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return 0, time.Time{}, errors.New("not a regular pid file")
	}
	raw, err := io.ReadAll(io.LimitReader(f, 64))
	if err != nil {
		return 0, time.Time{}, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		return 0, time.Time{}, err
	}
	return pid, info.ModTime(), nil
}

// adoptionPIDRunning treats a live pid as running unless the process provably
// started after the file was written, which only a recycled pid can do.
func adoptionPIDRunning(pid int, written time.Time, group bool) bool {
	if group && syscall.Kill(-pid, 0) != syscall.ESRCH {
		return true
	}
	if !process.Alive(pid) {
		return false
	}
	started, ok := process.StartTime(pid)
	return !ok || !started.After(written)
}

func probeTCPPort(port int) (probeState, bool) {
	for _, host := range []string{"127.0.0.1", "::1"} {
		conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), 500*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return probeLive, false
		}
		if errors.Is(err, syscall.ECONNREFUSED) || host == "::1" && (errors.Is(err, syscall.EADDRNOTAVAIL) || errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EAFNOSUPPORT)) {
			continue
		}
		return probeUncertain, false
	}
	listeners, ok := process.LookupListeners(port)
	if len(listeners) > 0 {
		return probeLive, false
	}
	return probeAbsent, !ok
}

// writeAdoptability adds one line to a runtime_binding_unavailable refusal,
// in the release reason format: "gtl: release refused: adoptable: <text>"
// when gtl adopt would succeed now, or the adoption refusal reason otherwise.
func writeAdoptability(w io.Writer, path string, allocation registry.Allocation) {
	reason, text := "adoptable", "nothing of this legacy allocation's runtime is running; gtl adopt can record that, then inspect again"
	if _, refusal := inspectLegacyRuntime(legacyAdoptionDeps(), path, allocation); refusal != nil {
		reason, text = refusal.Reason, adoptReasonText[refusal.Reason]
	}
	_, _ = fmt.Fprintf(w, "gtl: release refused: %s: %s\n", reason, text)
}

type adoptResult struct {
	Schema         int                      `json:"schema"`
	Outcome        string                   `json:"outcome"`
	Reason         string                   `json:"reason,omitempty"`
	Detail         string                   `json:"detail,omitempty"`
	Worktree       string                   `json:"worktree,omitempty"`
	RuntimeBinding *registry.RuntimeBinding `json:"runtime_binding,omitempty"`
}

// runAdopt holds the target's lifecycle lock from before the inspection until
// the binding is written, so no gtl lifecycle command can start the runtime
// in between. Refusals carry a reason code and change nothing.
func runAdopt(ctx context.Context, registryPath, arg string, deps adoptionDeps) adoptResult {
	result := adoptResult{Schema: 1, Outcome: "refused"}
	refuse := func(reason, detail string) adoptResult {
		result.Reason, result.Detail = reason, detail
		return result
	}
	path, err := registry.CanonicalLifecycleTarget(arg)
	if err != nil {
		return refuse("invalid_request", "")
	}
	result.Worktree = path
	locks, err := acquireCommandLifecycleLocks(ctx, []string{path})
	if err != nil {
		return refuse("execution_lock_unavailable", "")
	}
	defer func() { _ = locks.Close() }()
	reg := registry.New(registryPath)
	if err := reg.CheckReleaseReservations([]string{path}); err != nil {
		return refuse("reservation_refused", "a release of this worktree is in progress")
	}
	allocation, err := reg.FindForRelease(path)
	if err != nil {
		return refuse("registry_unavailable", "")
	}
	if allocation == nil {
		return refuse("not_allocated", "")
	}
	binding, err := registry.AllocationRuntimeBinding(allocation)
	if err != nil {
		return refuse("runtime_binding_invalid", "")
	}
	if binding.NoRuntime() {
		result.Outcome, result.RuntimeBinding = "unchanged", &binding
		return result
	}
	if binding.Kind != "unknown" {
		result.RuntimeBinding = &binding
		return refuse("runtime_binding_not_legacy", "the runtime is tracked by its supervisor generation")
	}
	evidence, refusal := inspectLegacyRuntime(deps, path, allocation)
	if refusal != nil {
		return refuse(refusal.Reason, refusal.Detail)
	}
	if ctx.Err() != nil {
		return refuse("cancelled", "")
	}
	adopted, changed, err := reg.AdoptLegacyRuntime(locks, path, allocation, evidence)
	if err != nil {
		return refuse("registry_refused", "the allocation changed or could not be written; inspect again")
	}
	result.Outcome, result.RuntimeBinding = "unchanged", &adopted
	if changed {
		result.Outcome = "adopted"
	}
	return result
}

func newAdoptCommand(registryPath string) *cobra.Command {
	var asJSON bool
	command := &cobra.Command{
		Use:   "adopt <worktree-path>",
		Short: "Record that nothing runs for a legacy allocation so checked release can use it",
		Long: `Inspects an allocation made before gtl recorded runtime ownership and, if
nothing of its runtime is running, records the binding adopted_quiescent with
the evidence: what was checked, when, and by which gtl version. Checked
release (gtl release inspect/start) can then release it.

Adoption refuses when the worktree's supervisor socket (current or from an
older gtl) accepts connections, a supervisor pid file names a running process,
any allocated port has a listener, the worktree's tmp/pids/server.pid names a
running process, or a check cannot be settled. A missing worktree directory
does not refuse; the evidence records it.

Adopting an adopted or never-started allocation changes nothing. An allocation
whose runtime is tracked by a supervisor is refused.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			result := runAdopt(cmd.Context(), registryPath, args[0], legacyAdoptionDeps())
			if asJSON {
				if err := json.NewEncoder(cmd.OutOrStdout()).Encode(result); err != nil {
					return errors.New("output_unavailable")
				}
				if result.Outcome == "refused" {
					return cliErr(cmd, errors.New(result.Reason))
				}
				return nil
			}
			out := cmd.OutOrStdout()
			switch result.Outcome {
			case "adopted":
				_, _ = fmt.Fprintln(out, style.Successf("Adopted %s: nothing of its runtime is running.", result.Worktree))
			case "unchanged":
				_, _ = fmt.Fprintln(out, style.Dimf("%s already needs no runtime stop (%s).", result.Worktree, result.RuntimeBinding.Kind))
			default:
				message := "Adoption refused: " + result.Reason
				if text, ok := adoptReasonText[result.Reason]; ok {
					message += " (" + text + ")"
				}
				return cliErr(cmd, &CliError{Message: message, Hint: result.Detail})
			}
			return nil
		},
	}
	command.Flags().BoolVar(&asJSON, "json", false, "Output as JSON")
	return command
}
