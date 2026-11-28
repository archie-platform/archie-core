package sandbox

import (
	"strings"
	"testing"
	"time"
)

// TestDecodePolicyRejectsImageAndUnknownFields guards the policy authority
// boundary: an action may never supply an image or unknown fields.
func TestDecodePolicyRejectsImageAndUnknownFields(t *testing.T) {
	t.Parallel()

	raw := []byte(`{"task":"run-1:step-1","image":"attacker/evil:latest"}`)
	if _, err := DecodePolicy(raw); err == nil {
		t.Fatal("DecodePolicy accepted image field from action, want error")
	}

	valid := []byte(`{"kind":"agent","task":"run-1:step-1","tool_set":["prometheus.query"],"environment":"non-production"}`)
	p, err := DecodePolicy(valid)
	if err != nil {
		t.Fatalf("DecodePolicy valid: %v", err)
	}
	if p.Task != "run-1:step-1" || p.Kind != WorkloadAgent {
		t.Fatalf("unexpected decoded policy: %+v", p)
	}
}

// TestPolicyValidateAndReadOnlyClassification guards SPEC §5: a read-only
// sandbox policy requires read-only tools, no mutable workspace, no write
// egress, and no external write credentials; credential requests must bind to
// permitted egress hosts.
func TestPolicyValidateAndReadOnlyClassification(t *testing.T) {
	t.Parallel()

	roTools := func(name string) bool {
		return name == "prometheus.query" || name == "host.disk_usage"
	}

	tests := []struct {
		name         string
		policy       Policy
		wantErr      string
		wantReadOnly bool
	}{
		{
			name: "read-only investigation with lookups and no extra egress",
			policy: Policy{
				Kind:        WorkloadAgent,
				Task:        "run-1:investigate",
				ToolSet:     []string{"prometheus.query", "host.disk_usage"},
				Environment: "non-production",
			},
			wantReadOnly: true,
		},
		{
			name: "mutating tool makes policy non-read-only",
			policy: Policy{
				Kind:    WorkloadAgent,
				Task:    "run-1:remediate",
				ToolSet: []string{"prometheus.query", "host.delete_tmp"},
			},
			wantReadOnly: false,
		},
		{
			name: "L7 GET-only egress is read-only",
			policy: Policy{
				Kind:    WorkloadAgent,
				Task:    "run-1:fetch",
				ToolSet: []string{"prometheus.query"},
				Egress:  []EgressRule{{Host: "docs.example.com", Port: 443, Protocol: "rest", Methods: []string{"GET"}, Paths: []string{"/v1/*"}}},
			},
			wantReadOnly: true,
		},
		{
			name: "unconstrained egress host is non-read-only",
			policy: Policy{
				Kind:   WorkloadAgent,
				Task:   "run-1:fetch",
				Egress: []EgressRule{{Host: "api.example.com"}},
			},
			wantReadOnly: false,
		},
		{
			name: "POST egress is non-read-only",
			policy: Policy{
				Kind:   WorkloadAgent,
				Task:   "run-1:post",
				Egress: []EgressRule{{Host: "api.example.com", Methods: []string{"GET", "POST"}}},
			},
			wantReadOnly: false,
		},
		{
			name: "mutable workspace is non-read-only",
			policy: Policy{
				Kind:      WorkloadAgent,
				Task:      "run-1:code",
				Workspace: WorkspaceSpec{Source: "https://forge.example.com/org/repo.git", Ref: "main"},
			},
			wantReadOnly: false,
		},
		{
			name: "read-only workspace with read credential over GET is read-only",
			policy: Policy{
				Kind:        WorkloadAgent,
				Task:        "run-1:inspect-repo",
				Workspace:   WorkspaceSpec{Source: "https://forge.example.com/org/repo.git", Ref: "main", ReadOnly: true, ReadCredential: "git-read"},
				Egress:      []EgressRule{{Host: "forge.example.com", Methods: []string{"GET"}}},
				Credentials: []CredentialRequest{{Name: "git-read", EnvVar: "GIT_TOKEN", Hosts: []string{"forge.example.com"}}},
			},
			wantReadOnly: true,
		},
		{
			name: "credential for unpermitted host is rejected",
			policy: Policy{
				Kind:        WorkloadAgent,
				Task:        "run-1:bad-cred",
				Egress:      []EgressRule{{Host: "forge.example.com"}},
				Credentials: []CredentialRequest{{Name: "tok", EnvVar: "TOK", Hosts: []string{"evil.example.com"}}},
			},
			wantErr: "not permitted",
		},
		{
			name: "IP address egress is rejected",
			policy: Policy{
				Kind:   WorkloadAgent,
				Task:   "run-1:ip",
				Egress: []EgressRule{{Host: "10.0.0.1"}},
			},
			wantErr: "DNS name",
		},
		{
			name: "tcp with L7 methods is rejected",
			policy: Policy{
				Kind:   WorkloadAgent,
				Task:   "run-1:tcp-l7",
				Egress: []EgressRule{{Host: "db.example.com", Protocol: "tcp", Methods: []string{"GET"}}},
			},
			wantErr: "HTTP/REST",
		},
		{
			name:    "missing task is rejected",
			policy:  Policy{Kind: WorkloadAgent},
			wantErr: "task is required",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := tc.policy.Validate()
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Validate() error = %v, want substring %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Validate() unexpected error: %v", err)
			}
			if got := tc.policy.IsReadOnly(roTools); got != tc.wantReadOnly {
				t.Fatalf("IsReadOnly() = %v, want %v", got, tc.wantReadOnly)
			}
		})
	}
}

// TestPolicyActionClassStability guards SPEC §5: identical policy shapes share
// an action class across tasks and lifetimes, while any change to tool set,
// egress, credentials, or workspace mode yields a distinct class.
func TestPolicyActionClassStability(t *testing.T) {
	t.Parallel()

	p1 := Policy{
		Kind:     WorkloadAgent,
		Task:     "run-1:step-1",
		ToolSet:  []string{"prometheus.query", "host.disk_usage"},
		Lifetime: Duration(5 * time.Minute),
	}
	p2 := Policy{
		Kind:     WorkloadAgent,
		Task:     "run-2:step-9",
		ToolSet:  []string{"host.disk_usage", "prometheus.query"},
		Lifetime: Duration(15 * time.Minute),
	}
	if p1.ActionClass(true) != p2.ActionClass(true) {
		t.Fatalf("classes differ for identical policy shapes: %q vs %q", p1.ActionClass(true), p2.ActionClass(true))
	}

	p3 := p1
	p3.Egress = []EgressRule{{Host: "api.example.com"}}
	if p1.ActionClass(true) == p3.ActionClass(false) {
		t.Fatalf("adding egress did not change action class: %q", p3.ActionClass(false))
	}
}

func TestImageAuthorityResolve(t *testing.T) {
	t.Parallel()

	auth := ImageAuthority{Agent: "ghcr.io/archie/agent:v1", Script: "ghcr.io/archie/script:v1"}
	if got, err := auth.Resolve(WorkloadAgent); err != nil || got != auth.Agent {
		t.Fatalf("Resolve(agent) = (%q, %v), want %q", got, err, auth.Agent)
	}
	if got, err := auth.Resolve(WorkloadScript); err != nil || got != auth.Script {
		t.Fatalf("Resolve(script) = (%q, %v), want %q", got, err, auth.Script)
	}
	if _, err := (ImageAuthority{}).Resolve(WorkloadAgent); err == nil {
		t.Fatal("expected error when agent image is unconfigured")
	}
}
