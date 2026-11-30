package cmd

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/git-treeline/cli/internal/config"
)

func TestParseEnvAssignments(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		want    map[string]string
		wantErr string
	}{
		{name: "single", args: []string{"FOO=bar"}, want: map[string]string{"FOO": "bar"}},
		{name: "multiple", args: []string{"FOO=bar", "BAZ=qux"}, want: map[string]string{"FOO": "bar", "BAZ": "qux"}},
		{name: "empty value", args: []string{"FOO="}, want: map[string]string{"FOO": ""}},
		{name: "value keeps later equals", args: []string{"URL=postgres://u:p@h/db?a=1"}, want: map[string]string{"URL": "postgres://u:p@h/db?a=1"}},
		{name: "value keeps spaces and quotes", args: []string{`MSG=hello "world"`}, want: map[string]string{"MSG": `hello "world"`}},
		{name: "missing equals", args: []string{"FOO"}, wantErr: `expected KEY=VALUE, got "FOO"`},
		{name: "empty key", args: []string{"=bar"}, wantErr: `invalid env key ""`},
		{name: "key with dash", args: []string{"FOO-BAR=1"}, wantErr: `invalid env key "FOO-BAR"`},
		{name: "key starting with digit", args: []string{"1FOO=1"}, wantErr: `invalid env key "1FOO"`},
		{name: "export prefix is not a key", args: []string{"export FOO=1"}, wantErr: `invalid env key "export FOO"`},
		{name: "duplicate key", args: []string{"FOO=1", "FOO=2"}, wantErr: "key FOO given more than once"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseEnvAssignments(tt.args)
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr {
					t.Fatalf("parseEnvAssignments(%q) error = %v, want %q", tt.args, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseEnvAssignments(%q) unexpected error: %v", tt.args, err)
			}
			if !maps.Equal(got, tt.want) {
				t.Errorf("parseEnvAssignments(%q) = %v, want %v", tt.args, got, tt.want)
			}
		})
	}
}

func TestManagedEnvKeys(t *testing.T) {
	tmpl := map[string]string{"PORT": "{port}", "DATABASE_URL": "postgres://{database}"}
	tests := []struct {
		name string
		tmpl map[string]string
		keys []string
		want []string
	}{
		{name: "none managed", tmpl: tmpl, keys: []string{"FOO"}, want: nil},
		{name: "one managed", tmpl: tmpl, keys: []string{"FOO", "PORT"}, want: []string{"PORT"}},
		{name: "all managed sorted", tmpl: tmpl, keys: []string{"PORT", "DATABASE_URL"}, want: []string{"DATABASE_URL", "PORT"}},
		{name: "repeated key reported once", tmpl: tmpl, keys: []string{"PORT", "PORT"}, want: []string{"PORT"}},
		{name: "empty template", tmpl: nil, keys: []string{"PORT"}, want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := managedEnvKeys(tt.tmpl, tt.keys)
			if !slices.Equal(got, tt.want) {
				t.Errorf("managedEnvKeys(%v) = %v, want %v", tt.keys, got, tt.want)
			}
		})
	}
}

func TestRequireEnvFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".env.local"), []byte("A=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name     string
		relative string
		wantMsg  string
	}{
		{name: "existing file", relative: ".env.local"},
		{name: "missing file", relative: ".env.missing", wantMsg: "Env file does not exist: " + filepath.Join(dir, ".env.missing")},
		{name: "missing nested file", relative: "config/.env.local", wantMsg: "Env file does not exist: " + filepath.Join(dir, "config", ".env.local")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := requireEnvFile(dir, tt.relative)
			if tt.wantMsg == "" {
				if err != nil {
					t.Fatalf("requireEnvFile(%q) unexpected error: %v", tt.relative, err)
				}
				return
			}
			var cliError *CliError
			if !errors.As(err, &cliError) || cliError.Message != tt.wantMsg {
				t.Fatalf("requireEnvFile(%q) error = %v, want %q", tt.relative, err, tt.wantMsg)
			}
			if _, statErr := os.Stat(filepath.Join(dir, "config")); !os.IsNotExist(statErr) {
				t.Errorf("requireEnvFile created a directory: %v", statErr)
			}
		})
	}
}

func TestResolveEnvEditTargetWorktree(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".treeline.yml"), []byte("project: app\nenv_file:\n  path: config/.env.dev\n  seed_from: .env.example\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gotDir, relative, field, err := resolveEnvEditTarget(dir, config.LoadProjectConfig(dir), false)
	if err != nil {
		t.Fatal(err)
	}
	if gotDir != dir || relative != "config/.env.dev" || field != "env_file.path" {
		t.Errorf("resolveEnvEditTarget() = (%q, %q, %q)", gotDir, relative, field)
	}
}
