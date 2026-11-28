package config

import (
	"maps"
	"slices"
	"testing"
)

func TestForTaskCarriesOnlyAliasedModelLimits(t *testing.T) {
	cases := []struct {
		name   string
		models map[string]string
		limits map[string]ModelLimits
		want   []string
	}{
		{"catalog beyond the aliases is dropped", map[string]string{"default": "a/x", "fast": "a/y"}, map[string]ModelLimits{"a/x": {}, "a/y": {}, "a/z": {}, "b/q": {}}, []string{"a/x", "a/y"}},
		{"alias without catalog entry carries nothing", map[string]string{"default": "a/x"}, map[string]ModelLimits{"b/q": {}}, nil},
		{"no aliases carries nothing", nil, map[string]ModelLimits{"b/q": {}}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := slices.Sorted(maps.Keys(Config{Models: tc.models, ModelLimits: tc.limits}.ForTask().ModelLimits))
			if !slices.Equal(got, tc.want) {
				t.Fatalf("limits = %v, want %v", got, tc.want)
			}
		})
	}
}
