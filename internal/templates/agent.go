package templates

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/git-treeline/cli/internal/detect"
)

const agentSectionHeader = "## Git Treeline"

// AgentContextVersion is the version of the marked agent section. Bump it
// whenever AgentSection's text changes, so doctor can tell a stale
// section from a current one.
const AgentContextVersion = 1

// RefreshAgentContextCommand rewrites gtl's agent section and nothing else.
const RefreshAgentContextCommand = "gtl init --refresh-agent-context"

const agentContextClose = "<!-- /gtl:agent-context -->"

var agentContextOpen = regexp.MustCompile(`<!-- gtl:agent-context v(\d+) -->`)

// AgentContextState is what doctor reports about a repo's agent section.
type AgentContextState string

const (
	AgentContextCurrent AgentContextState = "current"
	AgentContextStale   AgentContextState = "stale"
	AgentContextLegacy  AgentContextState = "legacy"
	AgentContextNone    AgentContextState = "none"
)

// AgentContextStatus describes the agent section found under a repo root.
// File is empty when the state is none.
type AgentContextStatus struct {
	State   AgentContextState
	File    string
	Version int
}

// agentSection locates gtl's section in one file's content.
type agentSection struct {
	start, end int // byte span; end is exclusive
	version    int // 0 for a legacy (unmarked) section
	legacy     bool
}

// findAgentSection returns the marked section (preferred) or the legacy
// "## Git Treeline" section in content, or nil. A marked section is the last
// open marker before the first close marker, so a stray unclosed marker
// earlier in the file never pulls the user's text into the span.
func findAgentSection(content string) *agentSection {
	if closeAt := strings.Index(content, agentContextClose); closeAt >= 0 {
		opens := agentContextOpen.FindAllStringSubmatchIndex(content[:closeAt], -1)
		if len(opens) > 0 {
			last := opens[len(opens)-1]
			version, _ := strconv.Atoi(content[last[2]:last[3]])
			return &agentSection{start: last[0], end: closeAt + len(agentContextClose), version: version}
		}
	}
	start := legacyHeaderIndex(content)
	if start < 0 {
		return nil
	}
	end := len(content)
	bodyFrom := start + len(agentSectionHeader)
	if next := strings.Index(content[bodyFrom:], "\n## "); next >= 0 {
		end = bodyFrom + next + 1
	}
	return &agentSection{start: start, end: end, legacy: true}
}

// legacyHeaderIndex finds "## Git Treeline" as a whole line.
func legacyHeaderIndex(content string) int {
	for from := 0; ; {
		i := strings.Index(content[from:], agentSectionHeader)
		if i < 0 {
			return -1
		}
		i += from
		after := i + len(agentSectionHeader)
		if (i == 0 || content[i-1] == '\n') && (after == len(content) || content[after] == '\n' || content[after] == '\r') {
			return i
		}
		from = after
	}
}

// locateAgentContext returns the file holding gtl's section — AGENTS.md
// first, then CLAUDE.md — with its content and the section, or "" when
// neither file has one.
func locateAgentContext(root string) (string, string, *agentSection, error) {
	for _, name := range []string{"AGENTS.md", "CLAUDE.md"} {
		path := filepath.Join(root, name)
		if !fileExists(path) {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return "", "", nil, err
		}
		if sec := findAgentSection(string(data)); sec != nil {
			return path, string(data), sec, nil
		}
	}
	return "", "", nil, nil
}

// InspectAgentContext reports the state of gtl's agent section under root.
// It only reads.
func InspectAgentContext(root string) (AgentContextStatus, error) {
	path, _, sec, err := locateAgentContext(root)
	if err != nil || sec == nil {
		return AgentContextStatus{State: AgentContextNone}, err
	}
	status := AgentContextStatus{File: path, Version: sec.version}
	switch {
	case sec.legacy:
		status.State = AgentContextLegacy
	case sec.version < AgentContextVersion:
		status.State = AgentContextStale
	default:
		status.State = AgentContextCurrent
	}
	return status, nil
}

// WriteAgentContext writes gtl's marked agent section. If AGENTS.md or
// CLAUDE.md already has a section (marked or legacy), nothing is written.
// Otherwise it appends to AGENTS.md, or to CLAUDE.md if only that exists, or
// creates AGENTS.md. Returns the path of the file holding the section.
func WriteAgentContext(root, project string, det *detect.Result) (string, error) {
	path, _, sec, err := locateAgentContext(root)
	if err != nil {
		return "", err
	}
	if sec != nil {
		return path, nil
	}
	return appendAgentSection(root, det)
}

func appendAgentSection(root string, det *detect.Result) (string, error) {
	agentsMD := filepath.Join(root, "AGENTS.md")
	claudeMD := filepath.Join(root, "CLAUDE.md")
	path := agentsMD
	if !fileExists(agentsMD) && fileExists(claudeMD) {
		path = claudeMD
	}
	if !fileExists(path) {
		if err := os.WriteFile(path, []byte(AgentSection(det)+"\n"), 0o644); err != nil {
			return "", err
		}
		return path, nil
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return "", err
	}
	if _, err := f.WriteString("\n" + AgentSection(det) + "\n"); err != nil {
		_ = f.Close()
		return "", err
	}
	return path, f.Close()
}

// RefreshOutcome says what RefreshAgentContext did.
type RefreshOutcome string

const (
	RefreshUnchanged      RefreshOutcome = "unchanged"       // section already current, byte for byte
	RefreshNewer          RefreshOutcome = "newer"           // written by a newer gtl; left alone
	RefreshReplaced       RefreshOutcome = "replaced"        // marked section rewritten in place
	RefreshLegacyReplaced RefreshOutcome = "legacy_replaced" // gtl-written legacy section replaced in place
	RefreshLegacyKept     RefreshOutcome = "legacy_kept"     // edited legacy section left; marked one appended
	RefreshWritten        RefreshOutcome = "written"         // no section; written as gtl init would
)

// RefreshAgentContext rewrites only gtl's agent section under root and
// returns the file it looked at and what it did. Bytes outside the section
// are never changed, and a legacy section that is not exactly what a
// released gtl wrote is never edited.
func RefreshAgentContext(root string, det *detect.Result) (string, RefreshOutcome, error) {
	path, content, sec, err := locateAgentContext(root)
	if err != nil {
		return "", "", err
	}
	if sec == nil {
		path, err := appendAgentSection(root, det)
		return path, RefreshWritten, err
	}
	want := AgentSection(det)
	var updated string
	var outcome RefreshOutcome
	switch {
	case !sec.legacy && sec.version > AgentContextVersion:
		return path, RefreshNewer, nil
	case !sec.legacy:
		if content[sec.start:sec.end] == want {
			return path, RefreshUnchanged, nil
		}
		updated = content[:sec.start] + want + content[sec.end:]
		outcome = RefreshReplaced
	default:
		old := strings.TrimRight(content[sec.start:sec.end], "\n")
		if isReleasedLegacySection(old) {
			updated = content[:sec.start] + want + content[sec.start+len(old):]
			outcome = RefreshLegacyReplaced
		} else {
			sep := "\n"
			if !strings.HasSuffix(content, "\n") {
				sep = "\n\n"
			}
			updated = content + sep + want + "\n"
			outcome = RefreshLegacyKept
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", "", err
	}
	if err := os.WriteFile(path, []byte(updated), info.Mode().Perm()); err != nil {
		return "", "", err
	}
	return path, outcome, nil
}

// AgentSection renders the marked section, without a trailing newline.
// It stays a short pointer: the lifecycle rules travel with `gtl mcp`.
func AgentSection(det *detect.Result) string {
	var b strings.Builder
	fmt.Fprintf(&b, "<!-- gtl:agent-context v%d -->\n", AgentContextVersion)
	b.WriteString(agentSectionHeader + "\n\n")
	b.WriteString("This project uses git-treeline (gtl) for per-worktree ports, databases and env.\n")
	b.WriteString("**Do not assume port 3000.** Get this worktree's port with `gtl port` (URLs: `gtl routes`).\n\n")
	fmt.Fprintf(&b, "- Allocated env vars: %s in `%s` (inspect with `gtl env --json`)\n", strings.Join(allocatedEnvVars(det), ", "), envTarget(det))
	b.WriteString("- Lifecycle rules (dev server, databases, releasing the worktree) come with gtl's MCP server; `gtl mcp-config` shows how to add it.\n")
	b.WriteString("- Without it: finish with `gtl release`, never create or drop databases by hand, leave the env lines gtl manages alone, and run `gtl doctor` when something looks wrong.\n")
	b.WriteString(agentContextClose)
	return b.String()
}

func allocatedEnvVars(det *detect.Result) []string {
	envVars := []string{"PORT"}
	switch det.Framework {
	case "nextjs":
		if det.HasPrisma {
			envVars = append(envVars, "DATABASE_URL")
		}
	case "rails":
		envVars = append(envVars, "DATABASE_NAME")
		if det.HasRedis {
			envVars = append(envVars, "REDIS_URL")
		}
	}
	return envVars
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
