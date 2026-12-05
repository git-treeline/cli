package cmd

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/git-treeline/cli/internal/registry"
	"github.com/git-treeline/cli/internal/service"
)

// The router daemon polls project aliases in the background; reading them must
// not migrate a legacy config on disk in someone's git-tracked worktree.
func TestProjectAliases_DoesNotRewriteLegacyConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".treeline.yml")
	legacy := "project: demo\ndefault_branch: develop\naliases:\n  docs: 4000\n"
	if err := os.WriteFile(path, []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}
	reg := registry.New(filepath.Join(t.TempDir(), "registry.json"))
	if err := reg.Allocate(registry.Allocation{"worktree": dir, "project": "demo"}); err != nil {
		t.Fatal(err)
	}

	if got := projectAliases(reg)(); got["docs"] != 4000 {
		t.Fatalf("aliases = %v, want docs:4000", got)
	}
	after, _ := os.ReadFile(path)
	if string(after) != legacy {
		t.Errorf("reading aliases rewrote .treeline.yml:\n%s", after)
	}
}

// serveLogsCommand selects the right viewer and args per platform without
// tailing real files: macOS tails the two launchd log files; Linux reads the
// systemd journal. --follow switches to the streaming form.
func TestServeLogsCommand_DarwinRecent(t *testing.T) {
	name, args := serveLogsCommand("darwin", false, "/logs/out.log", "/logs/err.log", "unit")
	if name != "tail" {
		t.Errorf("expected tail, got %q", name)
	}
	want := []string{"-n", "200", "/logs/out.log", "/logs/err.log"}
	if !reflect.DeepEqual(args, want) {
		t.Errorf("args = %v, want %v", args, want)
	}
}

func TestServeLogsCommand_DarwinFollow(t *testing.T) {
	name, args := serveLogsCommand("darwin", true, "/logs/out.log", "/logs/err.log", "unit")
	if name != "tail" {
		t.Errorf("expected tail, got %q", name)
	}
	want := []string{"-F", "/logs/out.log", "/logs/err.log"}
	if !reflect.DeepEqual(args, want) {
		t.Errorf("args = %v, want %v", args, want)
	}
}

func TestServeLogsCommand_LinuxRecent(t *testing.T) {
	name, args := serveLogsCommand("linux", false, "", "", "gtl-router.service")
	if name != "journalctl" {
		t.Errorf("expected journalctl, got %q", name)
	}
	want := []string{"--user", "-u", "gtl-router.service", "--no-pager", "-n", "200"}
	if !reflect.DeepEqual(args, want) {
		t.Errorf("args = %v, want %v", args, want)
	}
}

func TestServeLogsCommand_LinuxFollow(t *testing.T) {
	name, args := serveLogsCommand("linux", true, "", "", "gtl-router.service")
	if name != "journalctl" {
		t.Errorf("expected journalctl, got %q", name)
	}
	want := []string{"--user", "-u", "gtl-router.service", "--no-pager", "-f"}
	if !reflect.DeepEqual(args, want) {
		t.Errorf("args = %v, want %v", args, want)
	}
}

func TestServeLogsCommand_UnsupportedPlatform(t *testing.T) {
	name, args := serveLogsCommand("windows", false, "a", "b", "u")
	if name != "" || args != nil {
		t.Errorf("expected empty command on unsupported platform, got %q %v", name, args)
	}
}

func TestFormatPortForwardStatus_NotConfigured(t *testing.T) {
	got := formatPortForwardStatus(service.PortForwardStatus{}, 3001)
	if !strings.Contains(got, "not configured") {
		t.Errorf("got %q", got)
	}
}

func TestFormatPortForwardStatus_PfDisabled(t *testing.T) {
	got := formatPortForwardStatus(service.PortForwardStatus{
		ConfiguredOnDisk: true,
		PfStateKnown:     true,
		PfEnabled:        false,
	}, 3001)
	if !strings.Contains(got, "pf is disabled") {
		t.Errorf("expected pf-disabled message, got %q", got)
	}
	if !strings.Contains(got, "reload-pf") {
		t.Errorf("expected reload-pf hint, got %q", got)
	}
}

// The exact scenario observed on macOS Sequoia without sudo: neither
// pfctl -s info nor pfctl -s nat returns useful output. Status must NOT
// claim pf is disabled — that is just as misleading as the previous
// "Port forwarding: active" lie.
func TestFormatPortForwardStatus_PfStateUnknown(t *testing.T) {
	got := formatPortForwardStatus(service.PortForwardStatus{
		ConfiguredOnDisk: true,
		PfStateKnown:     false,
		KernelStateKnown: false,
	}, 3001)
	if strings.Contains(got, "disabled") {
		t.Errorf("must not claim pf disabled when state unknown, got %q", got)
	}
	if !strings.Contains(got, "sudo") {
		t.Errorf("expected sudo note, got %q", got)
	}
}

func TestFormatPortForwardStatus_KernelUnknown_NoFalseAlarm(t *testing.T) {
	// pfctl -s info worked (PfStateKnown) but the per-anchor query needs
	// sudo. Status should NOT scream that the rule is missing.
	got := formatPortForwardStatus(service.PortForwardStatus{
		ConfiguredOnDisk: true,
		PfStateKnown:     true,
		PfEnabled:        true,
		KernelStateKnown: false,
	}, 3001)
	if strings.Contains(got, "⚠") || strings.Contains(got, "missing") {
		t.Errorf("kernel-unknown should not warn-flag, got %q", got)
	}
	if !strings.Contains(got, "not readable without sudo") {
		t.Errorf("expected sudo note in detail, got %q", got)
	}
}

func TestFormatPortForwardStatus_RuleMissingFromKernel(t *testing.T) {
	got := formatPortForwardStatus(service.PortForwardStatus{
		ConfiguredOnDisk: true,
		PfStateKnown:     true,
		PfEnabled:        true,
		KernelStateKnown: true,
		LoadedInKernel:   false,
	}, 3001)
	if !strings.Contains(got, "⚠") {
		t.Errorf("expected warning marker, got %q", got)
	}
	if !strings.Contains(got, "reload-pf") {
		t.Errorf("expected reload-pf hint, got %q", got)
	}
}

func TestFormatPortForwardStatus_Active(t *testing.T) {
	got := formatPortForwardStatus(service.PortForwardStatus{
		ConfiguredOnDisk: true,
		PfStateKnown:     true,
		PfEnabled:        true,
		KernelStateKnown: true,
		LoadedInKernel:   true,
	}, 3001)
	if !strings.Contains(got, "active (443 → 3001)") {
		t.Errorf("expected active message, got %q", got)
	}
	if strings.Contains(got, "⚠") {
		t.Errorf("active should not warn, got %q", got)
	}
}
