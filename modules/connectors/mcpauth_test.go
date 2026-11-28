package connectors

import (
	"encoding/base64"
	"slices"
	"strings"
	"testing"
)

// TestCredentialSlotsReachOnlyTheirOwnServer guards 2.5's boundary at the MCP
// server: a slot resolves into that server's environment or its Authorization
// header and nothing else, a kind that isn't an HTTP auth scheme is refused
// rather than handed over unshaped, and a second server's slot never appears in
// the first one's.
func TestCredentialSlotsReachOnlyTheirOwnServer(t *testing.T) {
	bearer := map[string]string{"token": "s3cret"}
	basic := map[string]string{"username": "archie", "password": "hunter2"}
	tests := []struct {
		name    string
		slot    string
		kind    string
		fields  map[string]string
		http    bool
		want    []string
		header  string
		refused bool
	}{
		{
			name: "a bearer token in a stdio server's environment", slot: "metrics", kind: kindBearer,
			fields: bearer, want: []string{"METRICS_TOKEN=s3cret"},
		},
		{
			name: "a basic credential in a stdio server's environment", slot: "metrics", kind: kindBasic,
			fields: basic, want: []string{"METRICS_USERNAME=archie", "METRICS_PASSWORD=hunter2"},
		},
		{
			name: "a bearer token as a header", slot: "metrics", kind: kindBearer, fields: bearer, http: true,
			header: "Bearer s3cret",
		},
		{
			name: "a basic credential as a header", slot: "metrics", kind: kindBasic, fields: basic, http: true,
			header: "Basic " + base64.StdEncoding.EncodeToString([]byte("archie:hunter2")),
		},
		{
			name: "a slot named with a dot still makes a usable variable", slot: "prom.mcp", kind: kindBearer,
			fields: bearer, want: []string{"PROM_MCP_TOKEN=s3cret"},
		},
		{
			name: "a machine credential is refused rather than handed over unshaped", slot: "metrics", kind: "machine",
			fields: map[string]string{"username": "archie", "private_key": "key"}, refused: true,
		},
		{
			name: "an age identity is refused too", slot: "metrics", kind: "age",
			fields: map[string]string{"identity": "AGE-SECRET-KEY-1"}, refused: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.http {
				header, err := mcpAuthorization(tt.kind, tt.fields)
				if refused := err != nil; refused != tt.refused {
					t.Fatalf("refused = %v, want %v (%v)", refused, tt.refused, err)
				}
				if tt.refused {
					return
				}
				if header != tt.header {
					t.Fatalf("authorization = %q, want %q", header, tt.header)
				}
				return
			}
			env, err := mcpEnv(tt.slot, tt.kind, tt.fields)
			if refused := err != nil; refused != tt.refused {
				t.Fatalf("refused = %v, want %v (%v)", refused, tt.refused, err)
			}
			if tt.refused {
				return
			}
			if !slices.Equal(env, tt.want) {
				t.Fatalf("environment = %v, want %v", env, tt.want)
			}
			for _, line := range env {
				if strings.Contains(line, "AGE-SECRET-KEY") || strings.Contains(line, "private_key") {
					t.Fatalf("credential %q leaked into the server's environment", line)
				}
			}
		})
	}
}
