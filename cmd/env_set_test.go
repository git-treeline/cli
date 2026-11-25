package cmd

import (
	"maps"
	"slices"
	"testing"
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

func TestMissingKeys(t *testing.T) {
	tests := []struct {
		name      string
		requested []string
		removed   []string
		want      []string
	}{
		{name: "all removed", requested: []string{"A", "B"}, removed: []string{"A", "B"}, want: nil},
		{name: "none removed", requested: []string{"A", "B"}, removed: nil, want: []string{"A", "B"}},
		{name: "some removed keeps request order", requested: []string{"C", "A", "B"}, removed: []string{"A"}, want: []string{"C", "B"}},
		{name: "duplicate request reported once", requested: []string{"A", "A"}, removed: nil, want: []string{"A"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := missingKeys(tt.requested, tt.removed)
			if !slices.Equal(got, tt.want) {
				t.Errorf("missingKeys(%v, %v) = %v, want %v", tt.requested, tt.removed, got, tt.want)
			}
		})
	}
}

func TestManagedEnvKeys(t *testing.T) {
	tmpl := map[string]string{"PORT": "{port}", "DATABASE_URL": "postgres://{database}"}
	tests := []struct {
		name string
		vars map[string]string
		want []string
	}{
		{name: "none managed", vars: map[string]string{"FOO": "1"}, want: nil},
		{name: "one managed", vars: map[string]string{"FOO": "1", "PORT": "3000"}, want: []string{"PORT"}},
		{name: "all managed sorted", vars: map[string]string{"PORT": "3000", "DATABASE_URL": "x"}, want: []string{"DATABASE_URL", "PORT"}},
		{name: "empty template", vars: map[string]string{"PORT": "3000"}, want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			template := tmpl
			if tt.name == "empty template" {
				template = nil
			}
			got := managedEnvKeys(template, tt.vars)
			if !slices.Equal(got, tt.want) {
				t.Errorf("managedEnvKeys() = %v, want %v", got, tt.want)
			}
		})
	}
}
