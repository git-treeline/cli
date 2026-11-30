package cmd

import (
	"slices"
	"testing"
)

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
