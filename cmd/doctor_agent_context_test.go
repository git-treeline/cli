package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/git-treeline/cli/internal/detect"
	"github.com/git-treeline/cli/internal/templates"
)

func TestDoctorJSONReportsAgentContextState(t *testing.T) {
	current := templates.AgentSection(&detect.Result{Framework: "unknown", EnvFile: ".env"})
	cases := []struct {
		name, file, content string
		state               string
		fix                 bool
	}{
		{"current", "AGENTS.md", "# Rules\n\n" + current + "\n", "current", false},
		{"stale", "AGENTS.md", "# Rules\n\n<!-- gtl:agent-context v0 -->\n## Git Treeline\nold\n<!-- /gtl:agent-context -->\n", "stale", true},
		{"legacy", "CLAUDE.md", "# Claude\n\n## Git Treeline\n\nThis project uses git-treeline.\n", "legacy", true},
		{"none", "", "", "none", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newIntrospectionFixture(t, "project: fixture\n", false)
			var before string
			if tc.file != "" {
				writeIntrospectionFile(t, filepath.Join(f.work, tc.file), tc.content)
				before = tc.content
			}
			stdout, stderr, err := runIntrospection(t, f, "doctor", "--json")
			if err != nil {
				t.Fatalf("doctor --json: %v\n%s", err, stderr)
			}
			var result struct {
				Project struct {
					AgentContext map[string]any `json:"agent_context"`
				} `json:"project"`
			}
			if err := json.Unmarshal([]byte(stdout), &result); err != nil {
				t.Fatalf("decode: %v\n%s", err, stdout)
			}
			got := result.Project.AgentContext
			if got["state"] != tc.state {
				t.Errorf("state = %v, want %s (%v)", got["state"], tc.state, got)
			}
			fix, _ := got["fix"].(string)
			if tc.fix != strings.Contains(fix, "gtl init --refresh-agent-context") {
				t.Errorf("fix = %q, want refresh command: %v", fix, tc.fix)
			}
			if tc.file != "" {
				if got["file"] != tc.file {
					t.Errorf("file = %v, want %s", got["file"], tc.file)
				}
				if after, _ := os.ReadFile(filepath.Join(f.work, tc.file)); string(after) != before {
					t.Error("doctor must not write the agent file")
				}
			}
		})
	}
}

func TestDoctorJSONOmitsAgentContextWithoutTreelineYML(t *testing.T) {
	f := newIntrospectionFixture(t, "", false)
	stdout, stderr, err := runIntrospection(t, f, "doctor", "--json")
	if err != nil {
		t.Fatalf("doctor --json: %v\n%s", err, stderr)
	}
	if strings.Contains(stdout, "agent_context") {
		t.Errorf("no .treeline.yml, so no agent_context:\n%s", stdout)
	}
}

func TestDoctorShowsStaleAgentContextFix(t *testing.T) {
	f := newIntrospectionFixture(t, "project: fixture\n", false)
	writeIntrospectionFile(t, filepath.Join(f.work, "AGENTS.md"), "<!-- gtl:agent-context v0 -->\nold\n<!-- /gtl:agent-context -->\n")
	stdout, stderr, err := runIntrospection(t, f, "doctor")
	if err != nil {
		t.Fatalf("doctor: %v\n%s", err, stderr)
	}
	for _, want := range []string{"Agent context", "AGENTS.md has v0", "fix: gtl init --refresh-agent-context"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("doctor output missing %q:\n%s", want, stdout)
		}
	}
}
