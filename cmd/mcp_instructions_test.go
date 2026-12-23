package cmd

import (
	"regexp"
	"strings"
	"testing"

	gtlmcp "github.com/git-treeline/cli/internal/mcp"
)

// assertCommandsExist checks every backticked `gtl ...` in text resolves to a
// command of this binary, with every flag it names.
func assertCommandsExist(t *testing.T, source, text string) {
	t.Helper()
	found := 0
	for _, m := range regexp.MustCompile("`(gtl [^`]+)`").FindAllStringSubmatch(text, -1) {
		found++
		fields := strings.Fields(m[1])[1:]
		var path, flags []string
		for _, f := range fields {
			if strings.HasPrefix(f, "--") {
				flags = append(flags, strings.TrimPrefix(f, "--"))
			} else if len(flags) == 0 && !strings.HasPrefix(f, "<") && f != "." {
				path = append(path, f)
			}
		}
		c, rest, err := rootCmd.Find(path)
		if err != nil || len(rest) > 0 || c == rootCmd {
			t.Errorf("%s names %q, which is not a gtl command", source, m[1])
			continue
		}
		for _, flag := range flags {
			if c.Flags().Lookup(flag) == nil && c.InheritedFlags().Lookup(flag) == nil {
				t.Errorf("%s names %q, but %q has no --%s", source, m[1], c.CommandPath(), flag)
			}
		}
	}
	if found == 0 {
		t.Errorf("%s names no gtl commands", source)
	}
}

func TestMCPInstructionsNameExistingCommands(t *testing.T) {
	assertCommandsExist(t, "MCP instructions", gtlmcp.Instructions)
}
