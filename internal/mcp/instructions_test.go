package mcp

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"testing"
)

// InstructionTokens returns every backticked token in the instructions.
func instructionTokens() []string {
	var out []string
	for _, m := range regexp.MustCompile("`([^`]+)`").FindAllStringSubmatch(Instructions, -1) {
		out = append(out, m[1])
	}
	return out
}

func TestInitializeReturnsInstructions(t *testing.T) {
	s := NewServer("test")
	req := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`
	raw, err := json.Marshal(s.HandleMessage(context.Background(), []byte(req)))
	if err != nil {
		t.Fatal(err)
	}
	var resp struct {
		Result struct {
			Instructions string `json:"instructions"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatal(err)
	}
	got := resp.Result.Instructions
	if got != Instructions {
		t.Fatalf("initialize instructions = %q", got)
	}
	if lines := strings.Count(got, "\n") + 1; lines > 15 {
		t.Errorf("instructions have %d lines, max 15", lines)
	}
	if len(got) > 2000 {
		t.Errorf("instructions have %d characters, max 2000", len(got))
	}
	for _, want := range []string{"gtl release", "gtl db reset", "PARALLEL_WORKERS", "doctor"} {
		if !strings.Contains(got, want) {
			t.Errorf("instructions should mention %q", want)
		}
	}
}

func TestInstructionsNameOnlyRegisteredTools(t *testing.T) {
	tools := NewServer("test").ListTools()
	named := 0
	for _, token := range instructionTokens() {
		if strings.HasPrefix(token, "gtl ") {
			continue // commands are checked against the CLI in cmd
		}
		named++
		if _, ok := tools[token]; !ok {
			t.Errorf("instructions name tool %q, which the server does not register", token)
		}
	}
	if named == 0 {
		t.Error("expected the instructions to name tools")
	}
}
