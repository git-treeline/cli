package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/git-treeline/cli/internal/config"
	"github.com/git-treeline/cli/internal/detect"
	"github.com/git-treeline/cli/internal/templates"
)

// agentContextRepo is a git repo with temp GTL_HOME/HOME and no editor.
func agentContextRepo(t *testing.T) string {
	t.Helper()
	isolateInitGlobals(t)
	dir := t.TempDir()
	initGitRepo(t, dir)
	t.Chdir(dir)
	t.Setenv("GTL_HOME", filepath.Join(t.TempDir(), "gtl-home"))
	t.Setenv("GTL_HEADLESS", "1")
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", "")
	return dir
}

// runInitCapture runs gtl init and returns its stdout.
func runInitCapture(t *testing.T) (string, error) {
	t.Helper()
	var err error
	out := captureStdout(t, func() { err = initCmd.RunE(initCmd, nil) })
	return out, err
}

func TestInitWritesMarkedAgentSectionAndSetupLeavesIt(t *testing.T) {
	dir := agentContextRepo(t)
	if err := initCmd.RunE(initCmd, nil); err != nil {
		t.Fatal(err)
	}
	agents := filepath.Join(dir, "AGENTS.md")
	before, err := os.ReadFile(agents)
	if err != nil {
		t.Fatal(err)
	}
	status, err := templates.InspectAgentContext(dir)
	if err != nil || status.State != templates.AgentContextCurrent {
		t.Fatalf("init should write a current marked section: %+v, %v", status, err)
	}

	originalDryRun, originalMainRepo := setupDryRun, setupMainRepo
	t.Cleanup(func() { setupDryRun, setupMainRepo = originalDryRun, originalMainRepo })
	setupDryRun, setupMainRepo = false, dir
	setupCmd.SetContext(context.Background())
	if err := setupCmd.RunE(setupCmd, []string{dir}); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(agents)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Errorf("gtl setup changed AGENTS.md:\n%s", after)
	}
}

func TestInitRefreshAgentContextRewritesOnlyMarkedSpan(t *testing.T) {
	dir := agentContextRepo(t)
	configPath := filepath.Join(dir, config.ProjectConfigFile)
	configBody := "project: fixture\nenv_file:\n  path: .env.local\n"
	if err := os.WriteFile(configPath, []byte(configBody), 0o644); err != nil {
		t.Fatal(err)
	}
	head := "# Rules\n\nKeep me.\n\n"
	tail := "\n\n## Mine\n\nKeep me too.\n"
	stale := "<!-- gtl:agent-context v0 -->\n## Git Treeline\n\nold\n<!-- /gtl:agent-context -->"
	agents := filepath.Join(dir, "AGENTS.md")
	if err := os.WriteFile(agents, []byte(head+stale+tail), 0o644); err != nil {
		t.Fatal(err)
	}
	initRefreshAgentContext = true

	out, err := runInitCapture(t)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, agents) {
		t.Errorf("refresh should print the file it changed, got %q", out)
	}
	got, _ := os.ReadFile(agents)
	section := strings.TrimSuffix(strings.TrimPrefix(string(got), head), tail)
	if !strings.HasPrefix(string(got), head) || !strings.HasSuffix(string(got), tail) {
		t.Fatalf("bytes outside the markers changed:\n%q", got)
	}
	if !strings.HasPrefix(section, "<!-- gtl:agent-context v1 -->") || !strings.Contains(section, "`.env.local`") {
		t.Errorf("section should be current and use the configured env file:\n%s", section)
	}
	if body, _ := os.ReadFile(configPath); string(body) != configBody {
		t.Errorf(".treeline.yml changed:\n%s", body)
	}
	if _, err := os.Stat(os.Getenv("GTL_HOME")); !os.IsNotExist(err) {
		t.Errorf("refresh must not create user config or state (stat %v)", err)
	}

	out, err = runInitCapture(t)
	if err != nil || !strings.Contains(out, "nothing to change") {
		t.Errorf("second refresh should report nothing to change: %q, %v", out, err)
	}
}

func TestInitRefreshAgentContextLegacy(t *testing.T) {
	// The repo is empty, so the new section is rendered for an unknown
	// framework with the env file .treeline.yml names.
	det := &detect.Result{Framework: "unknown", EnvFile: ".env"}
	legacy := "## Git Treeline\n\n" +
		"This project uses git-treeline for port and resource allocation.\n" +
		"**Do not assume port 3000.** Ports are dynamically allocated per worktree.\n\n" +
		"- After creating a worktree, run `gtl setup .` to allocate ports and configure the environment.\n" +
		"- Get the allocated port: `gtl port`\n" +
		"- Full allocation details: `gtl status --json`\n" +
		"- Check if services are running: `gtl status --check`\n" +
		"- Allocated env vars: PORT, DATABASE_NAME, REDIS_URL in `.env`\n" +
		"- Inspect the env file: `gtl env` (add `--json` for structured output)\n" +
		"- Start and wait for readiness: `gtl start --await`\n" +
		"- Resolve another project's URL: `gtl resolve <project> --json`\n"
	for _, tc := range []struct {
		name, section string
		replaced      bool
	}{
		{"exact", legacy, true},
		{"edited by one character", strings.Replace(legacy, "allocation.", "allocation!", 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := agentContextRepo(t)
			if err := os.WriteFile(filepath.Join(dir, config.ProjectConfigFile), []byte("project: fixture\nenv_file:\n  path: .env\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			original := "# Rules\n\n" + tc.section
			agents := filepath.Join(dir, "AGENTS.md")
			if err := os.WriteFile(agents, []byte(original), 0o644); err != nil {
				t.Fatal(err)
			}
			initRefreshAgentContext = true
			out, err := runInitCapture(t)
			if err != nil {
				t.Fatal(err)
			}
			got, _ := os.ReadFile(agents)
			want := original + "\n" + templates.AgentSection(det) + "\n"
			if tc.replaced {
				want = "# Rules\n\n" + templates.AgentSection(det) + "\n"
			}
			if string(got) != want {
				t.Errorf("got\n%q\nwant\n%q", got, want)
			}
			if notice := strings.Contains(out, "Delete it by hand"); notice == tc.replaced {
				t.Errorf("delete-by-hand notice shown=%v, want %v: %q", notice, !tc.replaced, out)
			}
		})
	}
}

func TestInitRefreshAgentContextNeedsTreelineYML(t *testing.T) {
	dir := agentContextRepo(t)
	initRefreshAgentContext = true
	if err := initCmd.RunE(initCmd, nil); err == nil {
		t.Fatal("refresh without .treeline.yml should fail")
	}
	for _, name := range []string{"AGENTS.md", config.ProjectConfigFile} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Errorf("refresh without .treeline.yml wrote %s", name)
		}
	}
}

func TestAgentSectionNamesExistingCommands(t *testing.T) {
	assertCommandsExist(t, "agent section", templates.AgentSection(&detect.Result{Framework: "rails", HasRedis: true}))
	assertCommandsExist(t, "refresh command", "`"+templates.RefreshAgentContextCommand+"`")
}
