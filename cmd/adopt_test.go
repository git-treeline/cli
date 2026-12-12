package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/git-treeline/cli/internal/registry"
	"github.com/git-treeline/cli/internal/runtimeowner"
	"github.com/git-treeline/cli/internal/service"
	"github.com/git-treeline/cli/internal/supervisor"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

var adoptFixtureTime = time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)

type fakeAdoption struct {
	sockets map[string]probeState
	pids    map[string]int
	bad     map[string]bool
	running map[int]bool
	ports   map[int]probeState
	lsofOff bool
}

func (f *fakeAdoption) deps() adoptionDeps {
	return adoptionDeps{
		socket: func(path string) probeState {
			if state, ok := f.sockets[path]; ok {
				return state
			}
			return probeAbsent
		},
		pidFile: func(path string) (int, time.Time, error) {
			if f.bad[path] {
				return 0, time.Time{}, os.ErrPermission
			}
			if pid, ok := f.pids[path]; ok {
				return pid, adoptFixtureTime, nil
			}
			return 0, time.Time{}, os.ErrNotExist
		},
		running: func(pid int, _ time.Time, _ bool) bool { return f.running[pid] },
		port: func(port int) (probeState, bool) {
			if state, ok := f.ports[port]; ok {
				return state, f.lsofOff
			}
			return probeAbsent, f.lsofOff
		},
		now: func() time.Time { return adoptFixtureTime },
	}
}

func quietAdoptionDeps() *fakeAdoption { return &fakeAdoption{} }

func stubAdoptionDeps(t *testing.T, f *fakeAdoption) {
	t.Helper()
	old := legacyAdoptionDeps
	legacyAdoptionDeps = f.deps
	t.Cleanup(func() { legacyAdoptionDeps = old })
}

func TestInspectLegacyRuntimeRefusesAnySignOfARunningRuntime(t *testing.T) {
	root, err := registry.CanonicalLifecycleTarget(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	allocation := registry.Allocation{"worktree": root, "ports": []any{float64(3010), float64(3011)}}
	socket := supervisor.SocketPath(root)
	legacy := supervisor.LegacySocketPaths(root)[0]
	serverPID := filepath.Join(root, "tmp", "pids", "server.pid")
	cases := map[string]struct {
		fake fakeAdoption
		want string
	}{
		"live socket":             {fakeAdoption{sockets: map[string]probeState{socket: probeLive}}, adoptSupervisorSocketLive},
		"live legacy socket":      {fakeAdoption{sockets: map[string]probeState{legacy: probeLive}}, adoptLegacySupervisorSocketLive},
		"unsettled socket":        {fakeAdoption{sockets: map[string]probeState{socket: probeUncertain}}, adoptInspectionIncomplete},
		"live supervisor pid":     {fakeAdoption{pids: map[string]int{supervisor.PidPath(socket): 4242}, running: map[int]bool{4242: true}}, adoptSupervisorPIDLive},
		"live legacy pid":         {fakeAdoption{pids: map[string]int{supervisor.PidPath(legacy): 4242}, running: map[int]bool{4242: true}}, adoptSupervisorPIDLive},
		"live child group":        {fakeAdoption{pids: map[string]int{supervisor.ChildPidPath(socket): 4243}, running: map[int]bool{4243: true}}, adoptSupervisorPIDLive},
		"unreadable pid file":     {fakeAdoption{bad: map[string]bool{supervisor.PidPath(socket): true}}, adoptInspectionIncomplete},
		"session pid":             {fakeAdoption{pids: map[string]int{supervisor.PidPath(socket): 1}}, adoptInspectionIncomplete},
		"second port listening":   {fakeAdoption{ports: map[int]probeState{3011: probeLive}}, adoptPortListening},
		"port unsettled":          {fakeAdoption{ports: map[int]probeState{3010: probeUncertain}}, adoptInspectionIncomplete},
		"live framework pid file": {fakeAdoption{pids: map[string]int{serverPID: 5151}, running: map[int]bool{5151: true}}, adoptServerPIDLive},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			evidence, refusal := inspectLegacyRuntime(c.fake.deps(), root, allocation)
			if refusal == nil || refusal.Reason != c.want || refusal.Detail == "" || len(evidence.Checks) != 0 {
				t.Fatalf("want %s, got %+v %+v", c.want, refusal, evidence)
			}
			if adoptReasonText[refusal.Reason] == "" || strings.Contains(adoptReasonText[refusal.Reason], root) {
				t.Fatal("reason text missing or carries a path")
			}
		})
	}
}

func TestInspectLegacyRuntimeRecordsEvidence(t *testing.T) {
	root, err := registry.CanonicalLifecycleTarget(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	socket := supervisor.SocketPath(root)
	fake := fakeAdoption{
		sockets: map[string]probeState{socket: probeStale},
		pids:    map[string]int{supervisor.PidPath(socket): 4242, filepath.Join(root, "tmp", "pids", "server.pid"): 5151},
	}
	evidence, refusal := inspectLegacyRuntime(fake.deps(), root, registry.Allocation{"worktree": root, "port": float64(3010)})
	if refusal != nil {
		t.Fatal(refusal)
	}
	if evidence.ObservedAt != "2026-12-01T09:30:00Z" || evidence.GTLVersion != Version || !evidence.WorktreePresent {
		t.Fatalf("wrong evidence header %+v", evidence)
	}
	results := map[string]string{}
	for _, check := range evidence.Checks {
		results[check.Check+" "+check.Target] = check.Result
	}
	for key, want := range map[string]string{
		"supervisor_socket " + socket:                             "stale",
		"supervisor_pid " + supervisor.PidPath(socket):            "not_running",
		"supervisor_child_pid " + supervisor.ChildPidPath(socket): "absent",
		"tcp_port 3010": "free",
		"server_pid " + filepath.Join(root, "tmp", "pids", "server.pid"): "not_running",
	} {
		if results[key] != want {
			t.Fatalf("%s: want %s, got %q in %+v", key, want, results[key], evidence.Checks)
		}
	}
	legacyChecked := false
	for _, check := range evidence.Checks {
		legacyChecked = legacyChecked || check.Check == "legacy_supervisor_socket" && check.Result == "absent"
	}
	if !legacyChecked {
		t.Fatal("older shared socket path not checked")
	}

	missing := filepath.Join(root, "removed")
	fake = fakeAdoption{lsofOff: true}
	evidence, refusal = inspectLegacyRuntime(fake.deps(), missing, registry.Allocation{"worktree": missing, "port": float64(3010)})
	if refusal != nil || evidence.WorktreePresent {
		t.Fatalf("missing directory refused or recorded as present: %+v %+v", refusal, evidence)
	}
	for _, check := range evidence.Checks {
		if check.Check == "server_pid" {
			t.Fatal("server pid read from a missing directory")
		}
		if check.Check == "tcp_port" && check.Result != "free_loopback" {
			t.Fatal("port evidence overstates what was checked without lsof")
		}
	}
}

// legacyAdoptFixture is a checked-release fixture whose allocation is relabeled
// unknown, as allocations made before gtl recorded bindings are read.
func legacyAdoptFixture(t *testing.T, ports ...int) (*releaseExecutor, registry.ReleaseRequest) {
	t.Helper()
	e, intent := releaseExecutorFixture(t)
	acquireCommandLifecycleLocks = registry.AcquireLifecycleLocks
	raw, err := os.ReadFile(e.Registry.Path)
	if err != nil {
		t.Fatal(err)
	}
	var data registry.RegistryData
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatal(err)
	}
	data.Allocations[0]["runtime_binding"] = registry.RuntimeBinding{Kind: "unknown"}
	if len(ports) > 0 {
		data.Allocations[0]["port"] = ports[0]
		data.Allocations[0]["ports"] = ports
	}
	raw, _ = json.Marshal(data)
	if err := os.WriteFile(e.Registry.Path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	return e, intent
}

func executeAdopt(t *testing.T, registryPath, path string) (adoptResult, error) {
	t.Helper()
	var output bytes.Buffer
	root := &cobra.Command{Use: "fixture", SilenceErrors: true, SilenceUsage: true}
	root.AddCommand(newAdoptCommand(registryPath))
	root.SetOut(&output)
	root.SetErr(&output)
	root.SetArgs([]string{"adopt", path, "--json"})
	err := root.Execute()
	var result adoptResult
	decoder := json.NewDecoder(&output)
	decoder.DisallowUnknownFields()
	if decodeErr := decoder.Decode(&result); decodeErr != nil {
		t.Fatalf("invalid adopt JSON: %v", decodeErr)
	}
	if result.Schema != 1 {
		t.Fatalf("wrong schema %d", result.Schema)
	}
	return result, err
}

func TestAdoptRecordsAdoptedQuiescentThenCheckedReleaseRuns(t *testing.T) {
	e, intent := legacyAdoptFixture(t, 3010)
	stubAdoptionDeps(t, quietAdoptionDeps())
	path := intent.Target.Path
	if _, _, stderr, err := executeReleaseInspectStderr(t, e.Registry.Path, path, "--operation-id", uuid.NewString()); err == nil || err.Error() != "runtime_binding_unavailable" || !strings.HasPrefix(stderr, "gtl: release refused: adoptable: ") {
		t.Fatalf("legacy inspect did not offer adoption: %v %q", err, stderr)
	}

	result, err := executeAdopt(t, e.Registry.Path, path)
	if err != nil || result.Outcome != "adopted" || result.Reason != "" || result.Worktree != path || result.RuntimeBinding == nil || result.RuntimeBinding.Kind != "adopted_quiescent" {
		t.Fatalf("adoption failed: %+v %v", result, err)
	}
	evidence := result.RuntimeBinding.Evidence
	if evidence.ObservedAt != "2026-12-01T09:30:00Z" || evidence.GTLVersion != Version || !evidence.WorktreePresent || len(evidence.Checks) == 0 {
		t.Fatalf("evidence not reported: %+v", evidence)
	}
	stored, err := e.Registry.FindForRelease(path)
	if err != nil {
		t.Fatal(err)
	}
	binding, err := registry.AllocationRuntimeBinding(stored)
	if err != nil || !registry.SameRuntimeBinding(binding, *result.RuntimeBinding) {
		t.Fatalf("binding not persisted: %+v %v", binding, err)
	}

	before, _ := os.ReadFile(e.Registry.Path)
	again, err := executeAdopt(t, e.Registry.Path, path)
	after, _ := os.ReadFile(e.Registry.Path)
	if err != nil || again.Outcome != "unchanged" || !registry.SameRuntimeBinding(*again.RuntimeBinding, binding) || !bytes.Equal(before, after) {
		t.Fatalf("repeat adoption was not a no-op: %+v %v", again, err)
	}

	request, _, err := executeReleaseInspect(t, e.Registry.Path, path, "--operation-id", uuid.NewString())
	if err != nil || request.RuntimeBinding == nil || !registry.SameRuntimeBinding(*request.RuntimeBinding, binding) {
		t.Fatalf("adopted allocation not inspectable: %+v %v", request, err)
	}
	completed, err := e.Start(context.Background(), request)
	if err != nil || completed.Outcome() != "completed" {
		t.Fatalf("checked release of adopted allocation: %v %v", completed, err)
	}
	if allocation, err := e.Registry.FindForRelease(path); err != nil || allocation != nil {
		t.Fatal("adopted allocation not retired", err)
	}
	retained, err := e.Registry.GetRelease(request.OperationID)
	if err != nil || retained == nil || !registry.SameRuntimeBinding(*retained.RuntimeBinding, binding) {
		t.Fatal("release record lost the adoption evidence", err)
	}
}

func TestAdoptRefusalsNameTheirReasonAndWriteNothing(t *testing.T) {
	for name, c := range map[string]struct {
		fake func(path string) *fakeAdoption
		want string
	}{
		"listening port": {func(string) *fakeAdoption { return &fakeAdoption{ports: map[int]probeState{3010: probeLive}} }, adoptPortListening},
		"live socket": {func(path string) *fakeAdoption {
			return &fakeAdoption{sockets: map[string]probeState{supervisor.SocketPath(path): probeLive}}
		}, adoptSupervisorSocketLive},
		"live supervisor pid": {func(path string) *fakeAdoption {
			return &fakeAdoption{pids: map[string]int{supervisor.PidPath(supervisor.SocketPath(path)): 4242}, running: map[int]bool{4242: true}}
		}, adoptSupervisorPIDLive},
	} {
		t.Run(name, func(t *testing.T) {
			e, intent := legacyAdoptFixture(t, 3010)
			stubAdoptionDeps(t, c.fake(intent.Target.Path))
			before, _ := os.ReadFile(e.Registry.Path)
			result, err := executeAdopt(t, e.Registry.Path, intent.Target.Path)
			if err == nil || err.Error() != c.want || result.Outcome != "refused" || result.Reason != c.want || result.RuntimeBinding != nil {
				t.Fatalf("want %s, got %+v %v", c.want, result, err)
			}
			after, _ := os.ReadFile(e.Registry.Path)
			if !bytes.Equal(before, after) {
				t.Fatal("refused adoption wrote the registry")
			}
			_, _, stderr, err := executeReleaseInspectStderr(t, e.Registry.Path, intent.Target.Path, "--operation-id", uuid.NewString())
			if err == nil || stderr != "gtl: release refused: "+c.want+": "+adoptReasonText[c.want]+"\n" {
				t.Fatalf("inspect did not say why adoption is refused: %q", stderr)
			}
		})
	}
}

func TestAdoptMissingDirectoryAndSchemaTwoRegistry(t *testing.T) {
	commandLifecycleEnvironment(t)
	stubAdoptionDeps(t, quietAdoptionDeps())
	root := commandLifecycleRoot(t)
	missing := filepath.Join(root, "removed-worktree")
	other := commandLifecycleRoot(t)
	reg := registry.New("")
	raw, _ := json.Marshal(map[string]any{"version": 2, "allocations": []registry.Allocation{{"worktree": missing, "port": 3010}, {"worktree": other, "port": 3020}}})
	if err := os.WriteFile(reg.Path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	acquireCommandLifecycleLocks = registry.AcquireLifecycleLocks
	result, err := executeAdopt(t, reg.Path, missing)
	if err != nil || result.Outcome != "adopted" || result.RuntimeBinding.Evidence.WorktreePresent {
		t.Fatalf("missing directory: %+v %v", result, err)
	}
	var data registry.RegistryData
	raw, _ = os.ReadFile(reg.Path)
	if err := json.Unmarshal(raw, &data); err != nil || data.Version != 4 {
		t.Fatalf("registry not upgraded: %v %d", err, data.Version)
	}
	for _, allocation := range data.Allocations {
		binding, err := registry.AllocationRuntimeBinding(allocation)
		want := "unknown"
		if registry.GetString(allocation, "worktree") == missing {
			want = "adopted_quiescent"
		}
		if err != nil || binding.Kind != want || registry.GetString(allocation, "allocation_generation") == "" {
			t.Fatalf("wrong upgraded allocation %v: %+v %v", allocation, binding, err)
		}
	}
}

func TestAdoptLeavesFreshAndRefusesTrackedBindings(t *testing.T) {
	e, intent := releaseExecutorFixture(t)
	acquireCommandLifecycleLocks = registry.AcquireLifecycleLocks
	stubAdoptionDeps(t, &fakeAdoption{ports: map[int]probeState{}, sockets: map[string]probeState{supervisor.SocketPath(intent.Target.Path): probeLive}})
	before, _ := os.ReadFile(e.Registry.Path)
	result, err := executeAdopt(t, e.Registry.Path, intent.Target.Path)
	after, _ := os.ReadFile(e.Registry.Path)
	if err != nil || result.Outcome != "unchanged" || result.RuntimeBinding.Kind != "never_started" || !bytes.Equal(before, after) {
		t.Fatalf("never_started not left alone: %+v %v", result, err)
	}

	locks, err := registry.AcquireLifecycleLocks(context.Background(), []string{intent.Target.Path})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Registry.RegisterRuntime(locks, intent.Target, intent.Allocation.Generation, registry.RuntimeBinding{Kind: "never_started"}, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	_ = locks.Close()
	result, err = executeAdopt(t, e.Registry.Path, intent.Target.Path)
	if err == nil || result.Reason != "runtime_binding_not_legacy" || result.RuntimeBinding.Kind != "supervisor" {
		t.Fatalf("tracked runtime adopted: %+v %v", result, err)
	}
	if result, err := executeAdopt(t, e.Registry.Path, filepath.Join(intent.Target.Path, "unallocated")); err == nil || result.Reason != "not_allocated" {
		t.Fatalf("unallocated path: %+v %v", result, err)
	}
}

// The checked release of an adopted allocation must be indistinguishable from
// a never-started one: same phases, same effects, no runtime probe or stop.
func TestCheckedReleaseTreatsAdoptedLikeNeverStarted(t *testing.T) {
	run := func(t *testing.T, adopt bool) ([]string, []registry.PhaseRecord) {
		e, intent := releaseExecutorFixture(t)
		if adopt {
			e, intent = legacyAdoptFixture(t)
			stubAdoptionDeps(t, quietAdoptionDeps())
			result, err := executeAdopt(t, e.Registry.Path, intent.Target.Path)
			if err != nil {
				t.Fatal(err)
			}
			intent.RuntimeBinding = result.RuntimeBinding
		}
		plan, err := loadReleaseHookPlan(intent.Target.Path)
		if err != nil {
			t.Fatal(err)
		}
		intent.HooksDigest = plan.digest()
		hosts := filepath.Join(t.TempDir(), "hosts")
		if err := os.WriteFile(hosts, []byte("127.0.0.1 localhost\n"), 0600); err != nil {
			t.Fatal(err)
		}
		var effects []string
		runtime := releaseRuntimeAdapter{Registry: e.Registry,
			Probe: func(context.Context, runtimeowner.Owner) bool { t.Fatal("runtime probed"); return false },
			Shutdown: func(context.Context, string, string) error {
				t.Fatal("runtime stopped")
				return nil
			}}
		d := &releaseDriver{registry: e.Registry, runtime: runtime, databases: releaseDatabasesAdapter{Registry: e.Registry}, hooks: releaseHooksAdapter{Registry: e.Registry, RunHook: func(_ context.Context, _, command string) checkedHookOutcome {
			effects = append(effects, command)
			return hookSettledOK
		}}, hosts: releaseHostsAdapter{Registry: e.Registry, Domain: "example.test", Read: func() (service.ManagedHostsSnapshot, error) { return service.ReadManagedHostsStrict(hosts) }}}
		e.Preflight, e.RunPhase, e.RecoverSupervisor = d.preflight, d.run, runtime.Recover
		completed, err := e.Start(context.Background(), intent)
		if err != nil || completed.Outcome() != "completed" {
			t.Fatal(completed, err)
		}
		if allocation, err := e.Registry.FindForRelease(intent.Target.Path); err != nil || allocation != nil {
			t.Fatal("not retired", err)
		}
		var phases []registry.PhaseRecord
		for _, phase := range completed.Phases {
			phase.Attempt = ""
			phases = append(phases, phase)
		}
		return effects, phases
	}
	freshEffects, freshPhases := run(t, false)
	adoptedEffects, adoptedPhases := run(t, true)
	if !reflect.DeepEqual(freshEffects, adoptedEffects) || !reflect.DeepEqual(freshPhases, adoptedPhases) {
		t.Fatalf("adopted release differs: %v %v vs %v %v", freshEffects, freshPhases, adoptedEffects, adoptedPhases)
	}
}

func TestAdoptionProbesObserveRealListenersAndPIDFiles(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if state, _ := probeTCPPort(port); state != probeLive {
		t.Fatalf("listening port read as %s", state)
	}
	_ = listener.Close()
	if state, _ := probeTCPPort(port); state != probeAbsent {
		t.Fatalf("closed port read as %s", state)
	}

	dir, err := os.MkdirTemp("/tmp", "gtl-adopt-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s.sock")
	if state := probeUnixSocket(socket); state != probeAbsent {
		t.Fatalf("missing socket read as %s", state)
	}
	unix, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	if state := probeUnixSocket(socket); state != probeLive {
		t.Fatalf("live socket read as %s", state)
	}
	unix.SetUnlinkOnClose(false)
	_ = unix.Close()
	if state := probeUnixSocket(socket); state != probeStale {
		t.Fatalf("abandoned socket read as %s", state)
	}

	pidFile := filepath.Join(dir, "server.pid")
	if _, _, err := readAdoptionPIDFile(pidFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing pid file: %v", err)
	}
	if err := os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	pid, written, err := readAdoptionPIDFile(pidFile)
	if err != nil || pid != os.Getpid() {
		t.Fatalf("pid file: %d %v", pid, err)
	}
	if !adoptionPIDRunning(pid, written, false) {
		t.Fatal("live writer read as not running")
	}
	if adoptionPIDRunning(pid, time.Unix(0, 0), false) {
		t.Fatal("pid started after its file was written read as the writer")
	}
	link := filepath.Join(dir, "link.pid")
	if err := os.Symlink(pidFile, link); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readAdoptionPIDFile(link); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatal("symlinked pid file followed or read as absent")
	}
}
