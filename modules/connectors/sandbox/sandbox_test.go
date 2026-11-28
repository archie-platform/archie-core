package sandbox

import (
	"strings"
	"testing"
	"time"
)

// TestSpecValidateRejectsUnsafeOrMalformedPolicies guards the sandbox policy
// validation seam: unbound credential placeholders, invalid ports, unknown
// workload kinds, and half-configured proxy CAs are refused before a backend
// creates a sandbox.
func TestSpecValidateRejectsUnsafeOrMalformedPolicies(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		spec    Spec
		wantErr string
	}{
		{
			name: "valid agent sandbox with bundle workspace and bound placeholder",
			spec: Spec{
				Image:    "ghcr.io/archie/agent:v1",
				Kind:     WorkloadAgent,
				Task:     "run-1:step-2",
				Env:      map[string]string{"ARCHIE_RUN": "run-1"},
				ToolSet:  []string{"prometheus.query"},
				Lifetime: 10 * time.Minute,
				Workspace: WorkspaceSpec{
					Source:         "https://forge.example.com/org/repo.git",
					Ref:            "main",
					Depth:          1,
					ReadOnly:       true,
					ReadCredential: "git-read",
				},
				Network: NetworkPolicy{
					ToolEndpoint:   &ServiceEndpoint{Name: "tool-endpoint", URL: "https://archie.internal/mcp", Token: "step-token"},
					ModelProviders: []ModelProvider{{Name: "anthropic", Gateway: "gw-1", Host: "api.anthropic.com", Port: 443}},
					Egress:         []EgressRule{{Host: "forge.example.com", Port: 443, Protocol: "rest", Methods: []string{"GET"}}},
					Credentials:    []CredentialBinding{{Name: "git-read", EnvVar: "GIT_READ_TOKEN", Placeholder: "ph-1", Hosts: []string{"forge.example.com"}}},
				},
			},
		},
		{
			name:    "unknown workload kind",
			spec:    Spec{Image: "img", Kind: WorkloadKind("daemon")},
			wantErr: "workload kind",
		},
		{
			name:    "negative lifetime",
			spec:    Spec{Image: "img", Lifetime: -time.Second},
			wantErr: "lifetime",
		},
		{
			name:    "empty env key",
			spec:    Spec{Image: "img", Env: map[string]string{"": "v"}},
			wantErr: "empty variable name",
		},
		{
			name:    "negative workspace depth",
			spec:    Spec{Image: "img", Workspace: WorkspaceSpec{Depth: -1}},
			wantErr: "shallow depth",
		},
		{
			name:    "negative host owner uid",
			spec:    Spec{Image: "img", Workspace: WorkspaceSpec{HostOwner: &HostOwner{UID: -1, GID: 1000}}},
			wantErr: "host owner",
		},
		{
			name:    "credential binding without hosts",
			spec:    Spec{Image: "img", Network: NetworkPolicy{Credentials: []CredentialBinding{{Name: "tok", Placeholder: "ph"}}}},
			wantErr: "allowed host",
		},
		{
			name:    "model provider port out of range",
			spec:    Spec{Image: "img", Network: NetworkPolicy{ModelProviders: []ModelProvider{{Host: "api.openai.com", Port: 70000}}}},
			wantErr: "port",
		},
		{
			name:    "half configured proxy CA",
			spec:    Spec{Image: "img", Network: NetworkPolicy{ProxyCAHostPath: "/tmp/ca.pem"}},
			wantErr: "proxy CA",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := tc.spec.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate() unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Validate() error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}
