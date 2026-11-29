package connectors

import (
	"encoding/base64"
	"testing"
)

// TestCredentialSlotBecomesOnlyItsServersHeader guards 2.5's boundary at the
// MCP server: a slot's credential becomes an Authorization header and nothing
// else, and a kind that isn't an HTTP auth scheme is refused rather than handed
// over unshaped.
func TestCredentialSlotBecomesOnlyItsServersHeader(t *testing.T) {
	bearer := map[string]string{"token": "s3cret"}
	basic := map[string]string{"username": "archie", "password": "hunter2"}
	tests := []struct {
		name    string
		kind    string
		fields  map[string]string
		header  string
		refused bool
	}{
		{name: "a bearer token", kind: kindBearer, fields: bearer, header: "Bearer s3cret"},
		{
			name: "a basic credential", kind: kindBasic, fields: basic,
			header: "Basic " + base64.StdEncoding.EncodeToString([]byte("archie:hunter2")),
		},
		{
			name: "a machine credential", kind: "machine",
			fields: map[string]string{"username": "archie", "private_key": "key"}, refused: true,
		},
		{name: "an age identity", kind: "age", fields: map[string]string{"identity": "AGE-SECRET-KEY-1"}, refused: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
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
		})
	}
}
