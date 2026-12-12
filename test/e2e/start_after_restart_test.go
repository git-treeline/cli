//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestServeFixture is the dev server: gtl starts this test binary with it.
func TestServeFixture(t *testing.T) {
	addr := os.Getenv("E2E_SERVE")
	if addr == "" {
		t.Skip("only runs as the dev server of TestStartAfterRestart")
	}
	t.Fatal(http.ListenAndServe(addr, nil))
}

// buildWithOwnState builds the real binary with nothing changed but the names
// of its directories in /tmp, so that deleting them cannot touch another gtl.
func buildWithOwnState(t *testing.T, state, locks string) string {
	t.Helper()
	dir := t.TempDir()
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}").Output()
	if err != nil {
		t.Fatal(err)
	}
	root := strings.TrimSpace(string(out))
	overlay := map[string]map[string]string{"Replace": {}}
	for i, change := range [][3]string{
		{"internal/supervisor/supervisor.go", `namespace := "gtl"`, fmt.Sprintf("namespace := %q", state)},
		{"internal/registry/lifecycle_lock.go", `"/tmp/gtl-lifecycle-%d"`, strconv.Quote("/tmp/" + locks + "-%d")},
	} {
		file := filepath.Join(root, change[0])
		source, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(string(source), change[1]) != 1 {
			t.Fatalf("%s no longer contains %s once", change[0], change[1])
		}
		replaced := filepath.Join(dir, fmt.Sprintf("%d.go", i))
		if err := os.WriteFile(replaced, []byte(strings.Replace(string(source), change[1], change[2], 1)), 0o600); err != nil {
			t.Fatal(err)
		}
		overlay["Replace"][file] = replaced
	}
	raw, err := json.Marshal(overlay)
	if err != nil {
		t.Fatal(err)
	}
	overlayFile := filepath.Join(dir, "overlay.json")
	if err := os.WriteFile(overlayFile, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "gtl")
	if out, err := exec.Command("go", "build", "-overlay", overlayFile, "-o", bin, "github.com/git-treeline/cli").CombinedOutput(); err != nil {
		t.Fatalf("building gtl: %v\n%s", err, out)
	}
	return bin
}

func TestStartAfterRestart(t *testing.T) {
	state := fmt.Sprintf("gtl-e2e-%d", os.Getpid())
	gtl := buildWithOwnState(t, state, state+"-locks")
	stateDir := fmt.Sprintf("/tmp/%s-%d", state, os.Geteuid())
	gtlHome := t.TempDir()
	env := gtlEnv(gtlHome, t.TempDir())
	// Away from the ports of a developer's own gtl: the test runs nuke.
	if err := os.WriteFile(filepath.Join(gtlHome, "config.json"), []byte(`{"port":{"base":47310,"increment":10}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo, dir := filepath.Join(base, "repo"), filepath.Join(base, "worktree")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	config := "project: e2erestart\nport_count: 1\nenv_file: .env.local\nenv:\n  PORT: \"{port}\"\ncommands:\n" +
		"  start: exec env E2E_SERVE=127.0.0.1:{port} " + os.Args[0] + " -test.run=^TestServeFixture$\n" +
		"hooks:\n  check:\n    pre_start: test ! -e fail-hook\n"
	if err := os.WriteFile(filepath.Join(repo, ".treeline.yml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	gitInit(t, repo, env)
	for _, args := range [][]string{{"add", "."}, {"-c", "user.name=gtl-e2e", "-c", "user.email=e2e@example.com", "commit", "-m", "config"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = repo, env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if out, err := runGtl(t, gtl, repo, env, "new", "feature/restart", "--path", dir); err != nil {
		t.Fatalf("gtl new: %v\n%s", err, out)
	}
	port := allocPort(t, findAllocation(t, gtl, dir, env))
	if port < 47310 {
		t.Fatalf("allocated port %d", port)
	}
	outcomes := filepath.Join(stateDir, "runtime-outcomes.json")
	socket := strings.Replace(socketPath(dir), fmt.Sprintf("/tmp/gtl-%d", os.Geteuid()), stateDir, 1)

	run := func(args ...string) (string, error) { return runGtl(t, gtl, dir, env, args...) }
	ok := func(t *testing.T, args ...string) {
		t.Helper()
		if out, err := run(args...); err != nil {
			t.Fatalf("gtl %v: %v\n%s", args, err, out)
		}
	}
	refused := func(t *testing.T, want string, args ...string) string {
		t.Helper()
		out, err := run(args...)
		if err == nil || !strings.Contains(out, want) {
			t.Fatalf("gtl %v = %v, want a refusal with %q:\n%s", args, err, want, out)
		}
		return out
	}
	pidIn := func(t *testing.T, path string) int {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
		if err != nil || pid <= 1 {
			t.Fatalf("%s: %q", path, raw)
		}
		return pid
	}
	supervisorPID := func(t *testing.T) int { t.Helper(); return pidIn(t, supervisorPIDPath(socket)) }
	serverPID := func(t *testing.T) int { t.Helper(); return pidIn(t, childPIDPath(socket)) }
	alive := func(pid int) bool { return syscall.Kill(pid, 0) == nil }
	kill := func(t *testing.T, pids ...int) {
		t.Helper()
		for _, pid := range pids {
			if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
		}
		for _, pid := range pids {
			if !waitFor(5*time.Second, func() bool { return !alive(pid) }) {
				t.Fatalf("process %d survived", pid)
			}
		}
	}
	crash := func(t *testing.T) { t.Helper(); kill(t, supervisorPID(t), serverPID(t)) }
	forget := func(t *testing.T) {
		t.Helper()
		if err := os.RemoveAll(stateDir); err != nil {
			t.Fatal(err)
		}
	}
	start := []string{"start", "--await", "--await-timeout", "20"}
	t.Cleanup(func() {
		_, _ = run("stop", "--kill")
		_ = os.RemoveAll(stateDir)
		_ = os.RemoveAll(fmt.Sprintf("/tmp/%s-locks-%d", state, os.Geteuid()))
	})
	// Every case begins with a running server and leaves one startable.
	step := func(name string, fn func(*testing.T)) {
		t.Helper()
		if !t.Run(name, func(t *testing.T) {
			ok(t, start...)
			fn(t)
			ok(t, start...)
			if !portListening(port) {
				t.Fatal("server is not listening")
			}
			ok(t, "stop", "--kill")
		}) {
			t.FailNow()
		}
	}

	step("killed", crash)
	step("restarted, /tmp cleared", func(t *testing.T) { crash(t); forget(t) })
	step("restarted, /tmp kept", func(t *testing.T) {
		crash(t)
		raw, err := os.ReadFile(outcomes)
		if err != nil {
			t.Fatal(err)
		}
		changed := regexp.MustCompile(`"boot_id":"[^"]*"`).ReplaceAll(raw, []byte(`"boot_id":"11111111-2222-4333-8444-555555555555"`))
		// The numbers of the dead processes belong to others now.
		other := exec.Command("sleep", "60")
		other.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := other.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = other.Process.Kill(); _ = other.Wait() })
		pid := []byte(strconv.Itoa(other.Process.Pid))
		for path, data := range map[string][]byte{outcomes: changed, supervisorPIDPath(socket): pid, childPIDPath(socket): pid} {
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		before := time.Now().Add(-time.Hour)
		if err := os.Chtimes(childPIDPath(socket), before, before); err != nil {
			t.Fatal(err)
		}
		ok(t, start...)
		if !alive(other.Process.Pid) {
			t.Fatal("killed a process that only reuses the number")
		}
		ok(t, "stop", "--kill")
	})
	step("stop, restart and nuke", func(t *testing.T) {
		crash(t)
		for range 2 {
			ok(t, "stop")
			ok(t, "stop", "--kill")
			refused(t, "The dev server is not running.", "restart")
			forget(t)
		}
		ok(t, start...)
		ok(t, "nuke", "--force")
		if portListening(port) {
			t.Fatal("nuke left the server running")
		}
	})
	step("nuke with reused pids", func(t *testing.T) {
		crash(t)
		other := exec.Command("sleep", "60")
		other.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := other.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = other.Process.Kill(); _ = other.Wait() })
		before := time.Now().Add(-time.Hour)
		for _, path := range []string{supervisorPIDPath(socket), childPIDPath(socket)} {
			if err := os.WriteFile(path, []byte(strconv.Itoa(other.Process.Pid)), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(path, before, before); err != nil {
				t.Fatal(err)
			}
		}
		out, err := run("nuke", "--force")
		if err != nil || !strings.Contains(out, fmt.Sprintf("Left pid %d running", other.Process.Pid)) {
			t.Fatalf("nuke: %v\n%s", err, out)
		}
		// A killed child stays visible until it is waited for, so ask its state.
		if state, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(other.Process.Pid)).Output(); err != nil || strings.HasPrefix(strings.TrimSpace(string(state)), "Z") {
			t.Fatalf("nuke killed a process that only reuses the number: %q %v", state, err)
		}
		for _, path := range []string{socket, supervisorPIDPath(socket), childPIDPath(socket)} {
			if _, err := os.Lstat(path); !os.IsNotExist(err) {
				t.Fatalf("%s was kept: %v", path, err)
			}
		}
	})
	step("server outlives its supervisor", func(t *testing.T) {
		server := serverPID(t)
		kill(t, supervisorPID(t))
		refused(t, fmt.Sprintf("kill -- -%d", server), start...)
		refused(t, fmt.Sprintf("kill -- -%d", server), "stop", "--kill")
		forget(t)
		refused(t, fmt.Sprintf("kill %d", server), start...)
		if !alive(server) {
			t.Fatal("gtl killed the server")
		}
		kill(t, server)
	})
	step("port held by a stranger", func(t *testing.T) {
		crash(t)
		forget(t)
		for _, host := range []string{"127.0.0.1", "::1"} {
			listener, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
			if err != nil {
				t.Logf("skipping %s: %v", host, err)
				continue
			}
			refused(t, fmt.Sprintf("Port %d, which this worktree's server needs, is in use by", port), start...)
			if err := listener.Close(); err != nil {
				t.Fatal(err)
			}
		}
	})
	step("living server whose record is gone", func(t *testing.T) {
		supervisor, server := supervisorPID(t), serverPID(t)
		if err := os.Remove(outcomes); err != nil {
			t.Fatal(err)
		}
		ok(t, start...)
		if supervisorPID(t) != supervisor || serverPID(t) != server {
			t.Fatal("a second server was started")
		}
		// Follow the printed commands, as a person would.
		follow := func(out string, pid int) {
			t.Helper()
			command := regexp.MustCompile(`'(kill [^']+)'`).FindStringSubmatch(out)
			if command == nil {
				t.Fatalf("no way out is named:\n%s", out)
			}
			if out, err := exec.Command("sh", "-c", command[1]).CombinedOutput(); err != nil {
				t.Fatalf("%s: %v\n%s", command[1], err, out)
			}
			if !waitFor(5*time.Second, func() bool { return !alive(pid) }) {
				t.Fatalf("%s left pid %d running", command[1], pid)
			}
		}
		out := refused(t, "gtl has lost its record of it", "stop", "--kill")
		if !strings.Contains(out, "kill -9 $(lsof -t "+socket+")") {
			t.Fatalf("unexpected command:\n%s", out)
		}
		follow(out, supervisor)
		follow(refused(t, "without its supervisor", "stop", "--kill"), server)
	})
	step("living supervisor whose socket is gone", func(t *testing.T) {
		supervisor := supervisorPID(t)
		if err := os.Remove(socket); err != nil {
			t.Fatal(err)
		}
		refused(t, fmt.Sprintf("kill %d", supervisor), start...)
		if err := syscall.Kill(supervisor, syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		if !waitFor(15*time.Second, func() bool { return !alive(supervisor) && !portListening(port) }) {
			t.Fatal("the named way out did not work")
		}
	})
	step("failed hook", func(t *testing.T) {
		ok(t, "stop", "--kill")
		marker := filepath.Join(dir, "fail-hook")
		if err := os.WriteFile(marker, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		refused(t, "pre-start hook", append(start, "--with", "check")...)
		if err := os.Remove(marker); err != nil {
			t.Fatal(err)
		}
	})
	step("two starts at once", func(t *testing.T) {
		crash(t)
		forget(t)
		type result struct {
			out string
			err error
		}
		results := make(chan result, 2)
		for range 2 {
			go func() {
				out, err := run(start...)
				results <- result{out, err}
			}()
		}
		for range 2 {
			if r := <-results; r.err != nil {
				t.Errorf("start: %v\n%s", r.err, r.out)
			}
		}
		out, err := exec.Command("pgrep", "-f", "__supervise --config "+gtlHome).Output()
		if err != nil || len(strings.Fields(string(out))) != 1 {
			t.Fatalf("supervisors: %q %v", out, err)
		}
	})
}
