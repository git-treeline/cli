package templates

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/git-treeline/cli/internal/detect"
)

func TestWriteAgentContext_CreatesAgentsMD(t *testing.T) {
	dir := t.TempDir()
	det := &detect.Result{Framework: "nextjs", EnvFile: ".env.local"}

	path, err := WriteAgentContext(dir, "myapp", det)
	if err != nil {
		t.Fatal(err)
	}

	expected := filepath.Join(dir, "AGENTS.md")
	if path != expected {
		t.Errorf("expected %s, got %s", expected, path)
	}

	data, _ := os.ReadFile(path)
	content := string(data)

	if !strings.Contains(content, "## Git Treeline") {
		t.Error("expected Git Treeline header")
	}
	if !strings.Contains(content, "gtl port") {
		t.Error("expected gtl port instruction")
	}
	if !strings.Contains(content, "Do not assume port 3000") {
		t.Error("expected port warning")
	}
	if !strings.Contains(content, ".env.local") {
		t.Error("expected .env.local reference")
	}
}

func TestWriteAgentContext_AppendsToExistingAgentsMD(t *testing.T) {
	dir := t.TempDir()
	agentsPath := filepath.Join(dir, "AGENTS.md")
	_ = os.WriteFile(agentsPath, []byte("# Project Rules\n\nSome existing content.\n"), 0o644)

	det := &detect.Result{Framework: "rails", HasRedis: true, EnvFile: ".env.local"}

	path, err := WriteAgentContext(dir, "myapp", det)
	if err != nil {
		t.Fatal(err)
	}
	if path != agentsPath {
		t.Errorf("expected agents path, got %s", path)
	}

	data, _ := os.ReadFile(agentsPath)
	content := string(data)

	if !strings.Contains(content, "# Project Rules") {
		t.Error("original content should be preserved")
	}
	if !strings.Contains(content, "## Git Treeline") {
		t.Error("expected Git Treeline section appended")
	}
	if !strings.Contains(content, "REDIS_URL") {
		t.Error("expected REDIS_URL for rails with redis")
	}
}

func TestWriteAgentContext_SkipsDuplicateAppend(t *testing.T) {
	dir := t.TempDir()
	agentsPath := filepath.Join(dir, "AGENTS.md")
	_ = os.WriteFile(agentsPath, []byte("# Rules\n\n## Git Treeline\n\nAlready here.\n"), 0o644)

	det := &detect.Result{Framework: "node", EnvFile: ".env"}

	_, err := WriteAgentContext(dir, "myapp", det)
	if err != nil {
		t.Fatal(err)
	}

	data, _ := os.ReadFile(agentsPath)
	if strings.Count(string(data), "## Git Treeline") != 1 {
		t.Error("should not duplicate the treeline section")
	}
}

func TestWriteAgentContext_FallsBackToClaudeMD(t *testing.T) {
	dir := t.TempDir()
	claudePath := filepath.Join(dir, "CLAUDE.md")
	_ = os.WriteFile(claudePath, []byte("# Claude Config\n"), 0o644)

	det := &detect.Result{Framework: "node", EnvFile: ".env"}

	path, err := WriteAgentContext(dir, "myapp", det)
	if err != nil {
		t.Fatal(err)
	}
	if path != claudePath {
		t.Errorf("expected CLAUDE.md path, got %s", path)
	}

	data, _ := os.ReadFile(claudePath)
	content := string(data)
	if !strings.Contains(content, "# Claude Config") {
		t.Error("original content should be preserved")
	}
	if !strings.Contains(content, "gtl port") {
		t.Error("expected gtl port in appended section")
	}
}

func TestWriteAgentContext_PrefersAgentsMDOverClaudeMD(t *testing.T) {
	dir := t.TempDir()
	agentsPath := filepath.Join(dir, "AGENTS.md")
	claudePath := filepath.Join(dir, "CLAUDE.md")
	_ = os.WriteFile(agentsPath, []byte("# Agents\n"), 0o644)
	_ = os.WriteFile(claudePath, []byte("# Claude\n"), 0o644)

	det := &detect.Result{Framework: "node", EnvFile: ".env"}

	path, err := WriteAgentContext(dir, "myapp", det)
	if err != nil {
		t.Fatal(err)
	}
	if path != agentsPath {
		t.Error("should prefer AGENTS.md over CLAUDE.md")
	}

	claudeData, _ := os.ReadFile(claudePath)
	if strings.Contains(string(claudeData), "Git Treeline") {
		t.Error("should not have modified CLAUDE.md when AGENTS.md exists")
	}
}

// legacyNextJS is byte for byte what gtl through 0.63.0 appended for a Next.js
// repo with .env.local (origin/main buildAgentContent).
const legacyNextJS = "## Git Treeline\n\n" +
	"This project uses git-treeline for port and resource allocation.\n" +
	"**Do not assume port 3000.** Ports are dynamically allocated per worktree.\n\n" +
	"- After creating a worktree, run `gtl setup .` to allocate ports and configure the environment.\n" +
	"- Get the allocated port: `gtl port`\n" +
	"- Full allocation details: `gtl status --json`\n" +
	"- Check if services are running: `gtl status --check`\n" +
	"- Allocated env vars: PORT in `.env.local`\n" +
	"- Inspect the env file: `gtl env` (add `--json` for structured output)\n" +
	"- Start and wait for readiness: `gtl start --await`\n" +
	"- Resolve another project's URL: `gtl resolve <project> --json`\n" +
	"\n### Port wiring\n\n" +
	"Next.js reads PORT from the environment but not from .env files for the dev server.\n" +
	"Use {port} in your start command:\n\n" +
	"  commands:\n" +
	"    start: npm run dev -- --port {port}\n"

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestWriteAgentContext_WritesMarkedCurrentSection(t *testing.T) {
	dir := t.TempDir()
	det := &detect.Result{Framework: "rails", EnvFile: ".env"}
	path, err := WriteAgentContext(dir, "myapp", det)
	if err != nil {
		t.Fatal(err)
	}
	content := readFile(t, path)
	if !strings.HasPrefix(content, "<!-- gtl:agent-context v1 -->\n## Git Treeline\n") {
		t.Errorf("section should open with the versioned marker, got:\n%s", content)
	}
	if !strings.HasSuffix(content, "<!-- /gtl:agent-context -->\n") {
		t.Errorf("section should end with the close marker, got:\n%s", content)
	}
	for _, want := range []string{"gtl mcp-config", "gtl release", "DATABASE_NAME"} {
		if !strings.Contains(content, want) {
			t.Errorf("section should mention %q", want)
		}
	}
	status, err := InspectAgentContext(dir)
	if err != nil || status.State != AgentContextCurrent || status.File != path {
		t.Errorf("status = %+v, %v; want current in %s", status, err, path)
	}
}

func TestWriteAgentContext_LeavesExistingMarkedSection(t *testing.T) {
	dir := t.TempDir()
	original := "# Rules\n\n<!-- gtl:agent-context v0 -->\n## Git Treeline\nold\n<!-- /gtl:agent-context -->\n"
	writeFile(t, filepath.Join(dir, "AGENTS.md"), original)
	if _, err := WriteAgentContext(dir, "myapp", &detect.Result{Framework: "node"}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(dir, "AGENTS.md")); got != original {
		t.Errorf("init must not rewrite an existing section; got:\n%s", got)
	}
}

func TestInspectAgentContext_States(t *testing.T) {
	det := &detect.Result{Framework: "node", EnvFile: ".env"}
	cases := []struct {
		name, file, content string
		want                AgentContextState
	}{
		{"none", "AGENTS.md", "# Rules\n", AgentContextNone},
		{"no files", "", "", AgentContextNone},
		{"current", "AGENTS.md", "# Rules\n\n" + AgentSection(det) + "\n", AgentContextCurrent},
		{"stale", "AGENTS.md", "# Rules\n\n<!-- gtl:agent-context v0 -->\n## Git Treeline\nold\n<!-- /gtl:agent-context -->\n", AgentContextStale},
		{"legacy", "AGENTS.md", "# Rules\n\n" + legacyNextJS, AgentContextLegacy},
		{"legacy in CLAUDE.md", "CLAUDE.md", "# Claude\n\n## Git Treeline\n\nmine\n", AgentContextLegacy},
		{"header mid-line is not a section", "AGENTS.md", "See ## Git Treeline docs\n", AgentContextNone},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.file != "" {
				writeFile(t, filepath.Join(dir, tc.file), tc.content)
			}
			status, err := InspectAgentContext(dir)
			if err != nil {
				t.Fatal(err)
			}
			if status.State != tc.want {
				t.Errorf("state = %s, want %s", status.State, tc.want)
			}
			if tc.want != AgentContextNone && status.File != filepath.Join(dir, tc.file) {
				t.Errorf("file = %s, want %s", status.File, tc.file)
			}
		})
	}
}

func TestInspectAgentContext_PrefersAgentsMD(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "AGENTS.md"), "# A\n\n<!-- gtl:agent-context v0 -->\nx\n<!-- /gtl:agent-context -->\n")
	writeFile(t, filepath.Join(dir, "CLAUDE.md"), "# C\n\n## Git Treeline\n\ny\n")
	status, _ := InspectAgentContext(dir)
	if status.State != AgentContextStale || filepath.Base(status.File) != "AGENTS.md" {
		t.Errorf("status = %+v, want stale in AGENTS.md", status)
	}
}

func TestRefreshAgentContext_StaleMarkedRewritesOnlyBetweenMarkers(t *testing.T) {
	dir := t.TempDir()
	det := &detect.Result{Framework: "rails", EnvFile: ".env"}
	before := "# Rules\n\nKeep me.\n\n"
	old := "<!-- gtl:agent-context v0 -->\n## Git Treeline\n\nold text\n<!-- /gtl:agent-context -->"
	after := "\n\n## Mine\n\nAlso keep me, no trailing newline"
	path := filepath.Join(dir, "AGENTS.md")
	writeFile(t, path, before+old+after)

	got, outcome, err := RefreshAgentContext(dir, det)
	if err != nil {
		t.Fatal(err)
	}
	if got != path || outcome != RefreshReplaced {
		t.Fatalf("refresh = %s, %s; want replaced in %s", got, outcome, path)
	}
	if content := readFile(t, path); content != before+AgentSection(det)+after {
		t.Errorf("only the marked span may change; got:\n%q", content)
	}

	_, outcome, err = RefreshAgentContext(dir, det)
	if err != nil || outcome != RefreshUnchanged {
		t.Errorf("second refresh = %s, %v; want unchanged", outcome, err)
	}
}

func TestRefreshAgentContext_NewerVersionLeftAlone(t *testing.T) {
	dir := t.TempDir()
	original := "<!-- gtl:agent-context v999 -->\nfuture\n<!-- /gtl:agent-context -->\n"
	writeFile(t, filepath.Join(dir, "AGENTS.md"), original)
	_, outcome, err := RefreshAgentContext(dir, &detect.Result{Framework: "node"})
	if err != nil || outcome != RefreshNewer {
		t.Fatalf("outcome = %s, %v; want newer", outcome, err)
	}
	if readFile(t, filepath.Join(dir, "AGENTS.md")) != original {
		t.Error("a newer gtl's section must not be downgraded")
	}
}

func TestRefreshAgentContext_ExactLegacyReplacedInPlace(t *testing.T) {
	for _, tail := range []string{"", "\n## Later\n\nuser text\n"} {
		dir := t.TempDir()
		det := &detect.Result{Framework: "nextjs", EnvFile: ".env.local"}
		before := "# Rules\n\nKeep me.\n\n"
		path := filepath.Join(dir, "CLAUDE.md")
		writeFile(t, path, before+legacyNextJS+tail)

		_, outcome, err := RefreshAgentContext(dir, det)
		if err != nil || outcome != RefreshLegacyReplaced {
			t.Fatalf("tail %q: outcome = %s, %v; want legacy_replaced", tail, outcome, err)
		}
		want := before + AgentSection(det) + "\n" + tail
		if got := readFile(t, path); got != want {
			t.Errorf("tail %q: got\n%q\nwant\n%q", tail, got, want)
		}
	}
}

func TestRefreshAgentContext_EditedLegacyKeptAndMarkedAppended(t *testing.T) {
	dir := t.TempDir()
	det := &detect.Result{Framework: "nextjs", EnvFile: ".env.local"}
	edited := strings.Replace(legacyNextJS, "Get the allocated port", "Get the allocated porT", 1)
	original := "# Rules\n\n" + edited
	path := filepath.Join(dir, "AGENTS.md")
	writeFile(t, path, original)

	_, outcome, err := RefreshAgentContext(dir, det)
	if err != nil || outcome != RefreshLegacyKept {
		t.Fatalf("outcome = %s, %v; want legacy_kept", outcome, err)
	}
	got := readFile(t, path)
	if got != original+"\n"+AgentSection(det)+"\n" {
		t.Errorf("edited legacy text must stay and a marked section be appended; got:\n%q", got)
	}
	if status, _ := InspectAgentContext(dir); status.State != AgentContextCurrent {
		t.Errorf("after append the marked section wins: %+v", status)
	}
}

func TestRefreshAgentContext_NoSectionWritesOne(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "CLAUDE.md"), "# Claude\n")
	path, outcome, err := RefreshAgentContext(dir, &detect.Result{Framework: "node"})
	if err != nil || outcome != RefreshWritten || filepath.Base(path) != "CLAUDE.md" {
		t.Fatalf("refresh = %s, %s, %v; want written to CLAUDE.md", path, outcome, err)
	}
}

func TestFindAgentSection_StrayOpenMarkerNotSwallowed(t *testing.T) {
	content := "<!-- gtl:agent-context v1 -->\nuser text\n" + AgentSection(&detect.Result{Framework: "node"}) + "\n"
	sec := findAgentSection(content)
	if sec == nil || !strings.HasPrefix(content[sec.start:], "<!-- gtl:agent-context v1 -->\n## Git Treeline") {
		t.Fatalf("span should start at the open marker nearest the close marker: %+v", sec)
	}
}
