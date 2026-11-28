package sandbox

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	v1 "github.com/ai-openshell/sdk-go/openshell/v1"
	"github.com/ai-openshell/sdk-go/openshell/v1/fake"

	"github.com/archie-platform/archie-core/modules/connectors/sandbox"
)

// TestOpenShellPolicyCompilation guards the OpenShell network, filesystem, L7,
// and placeholder boundaries: empty policy denies all egress, IP/loopback core
// endpoints rewrite to ServicesHost, L7 methods/paths map to Allow rules, and
// only placeholders enter the sandbox environment.
func TestOpenShellPolicyCompilation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		servicesHost string
		spec         sandbox.Spec
		credBindings map[string]string
		wantErr      string
		check        func(t *testing.T, got *v1.SandboxSpec)
	}{
		{
			name: "empty network policy denies all egress with non-nil map",
			spec: sandbox.Spec{
				Image: "ghcr.io/archie/agent:v1",
				Kind:  sandbox.WorkloadAgent,
				Task:  "run-1:step-1",
			},
			check: func(t *testing.T, got *v1.SandboxSpec) {
				t.Helper()
				if got.Policy == nil || got.Policy.NetworkPolicies == nil {
					t.Fatal("NetworkPolicies must be non-nil even when empty")
				}
				if len(got.Policy.NetworkPolicies) != 0 {
					t.Fatalf("NetworkPolicies = %v, want empty", got.Policy.NetworkPolicies)
				}
				if !got.Policy.Filesystem.IncludeWorkdir {
					t.Fatal("IncludeWorkdir = false, want true when workspace is not read-only")
				}
			},
		},
		{
			name:         "tool endpoint loopback rewrites to services host and read-only workspace disables workdir write",
			servicesHost: "archie.internal",
			spec: sandbox.Spec{
				Image:     "ghcr.io/archie/agent:v1",
				Kind:      sandbox.WorkloadAgent,
				Task:      "run-1:investigate",
				ToolSet:   []string{"prometheus.query", "host.disk_usage"},
				Workspace: sandbox.WorkspaceSpec{ReadOnly: true},
				Network: sandbox.NetworkPolicy{
					ToolEndpoint: &sandbox.ServiceEndpoint{
						Name:  "mcp",
						URL:   "https://127.0.0.1:8443/mcp",
						Token: "ephemeral-step-token",
					},
					ModelProviders: []sandbox.ModelProvider{
						{Name: "anthropic", Gateway: "archie-inst-gw1", Host: "api.anthropic.com", Port: 443},
					},
				},
			},
			check: func(t *testing.T, got *v1.SandboxSpec) {
				t.Helper()
				if got.Policy.Filesystem.IncludeWorkdir {
					t.Fatal("IncludeWorkdir = true on read-only workspace")
				}
				if got.Environment["ARCHIE_TOOL_ENDPOINT_URL"] != "https://archie.internal:8443/mcp" {
					t.Fatalf("ARCHIE_TOOL_ENDPOINT_URL = %q", got.Environment["ARCHIE_TOOL_ENDPOINT_URL"])
				}
				if got.Environment["ARCHIE_TOOL_SET"] != "prometheus.query,host.disk_usage" {
					t.Fatalf("ARCHIE_TOOL_SET = %q", got.Environment["ARCHIE_TOOL_SET"])
				}
				toolRule, ok := got.Policy.NetworkPolicies["archie-tool-endpoint"]
				if !ok || len(toolRule.Endpoints) != 1 || toolRule.Endpoints[0].Host != "archie.internal" {
					t.Fatalf("unexpected tool endpoint rule: %+v", toolRule)
				}
				modelRule, ok := got.Policy.NetworkPolicies["model-archie-inst-gw1"]
				if !ok || modelRule.Endpoints[0].CredentialBinding == nil || modelRule.Endpoints[0].CredentialBinding.Provider != "archie-inst-gw1" {
					t.Fatalf("unexpected model rule: %+v", modelRule)
				}
				if !slices.Equal(got.Providers, []string{"archie-inst-gw1"}) {
					t.Fatalf("Providers = %v", got.Providers)
				}
			},
		},
		{
			name: "L7 methods, paths, and credential placeholders map cleanly",
			spec: sandbox.Spec{
				Image:   "ghcr.io/archie/script:v1",
				Kind:    sandbox.WorkloadScript,
				Task:    "run-2:check",
				Command: []string{"/bin/sh", "-c", "curl https://forge.example.com/api/v1/repos"},
				Network: sandbox.NetworkPolicy{
					Egress: []sandbox.EgressRule{{
						Host:              "forge.example.com",
						Port:              443,
						Protocol:          "rest",
						Methods:           []string{"get"},
						Paths:             []string{"/api/v1/*"},
						AllowEncodedSlash: true,
					}},
					Credentials: []sandbox.CredentialBinding{{
						Name:        "git-read",
						EnvVar:      "FORGE_TOKEN",
						Placeholder: "archie-ph-test",
						Hosts:       []string{"forge.example.com"},
					}},
				},
			},
			credBindings: map[string]string{"forge.example.com": "archie-gw-cred1"},
			check: func(t *testing.T, got *v1.SandboxSpec) {
				t.Helper()
				rule, ok := got.Policy.NetworkPolicies["egress"]
				if !ok || len(rule.Endpoints) != 1 {
					t.Fatalf("missing egress rule: %+v", got.Policy.NetworkPolicies)
				}
				ep := rule.Endpoints[0]
				if len(ep.Rules) != 1 || ep.Rules[0].Allow == nil || ep.Rules[0].Allow.Method != http.MethodGet || ep.Rules[0].Allow.Path != "/api/v1/*" {
					t.Fatalf("unexpected L7 rules: %+v", ep.Rules)
				}
				if !ep.AllowEncodedSlash {
					t.Fatal("AllowEncodedSlash = false")
				}
				if ep.CredentialBinding == nil || ep.CredentialBinding.Provider != "archie-gw-cred1" {
					t.Fatalf("missing credential binding: %+v", ep.CredentialBinding)
				}
				if got.Environment["FORGE_TOKEN"] != "archie-ph-test" {
					t.Fatalf("placeholder missing in env: %v", got.Environment)
				}
			},
		},
		{
			name: "loopback tool endpoint without services host is refused",
			spec: sandbox.Spec{
				Image: "ghcr.io/archie/agent:v1",
				Kind:  sandbox.WorkloadAgent,
				Task:  "run-1:bad",
				Network: sandbox.NetworkPolicy{
					ToolEndpoint: &sandbox.ServiceEndpoint{Name: "mcp", URL: "https://127.0.0.1:8443/mcp"},
				},
			},
			wantErr: "services host",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b := NewOpenShellBackend(nil, OpenShellOptions{Instance: "archie", ServicesHost: tc.servicesHost})
			ctx := withProviderBindings(t.Context(), tc.credBindings)
			got, err := b.buildSpec(ctx, tc.spec)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("buildSpec error = %v, want substring %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("buildSpec unexpected error: %v", err)
			}
			tc.check(t, got)
		})
	}
}

// TestOpenShellLifecycleAndSweep guards sandbox lifetime, release, and sweep:
// sandboxes stop on exit or lifetime expiration, release removes them from the
// gateway, and Sweep removes orphaned sandboxes of this instance while sparing
// live step-owned sandboxes and other instances' sandboxes.
func TestOpenShellLifecycleAndSweep(t *testing.T) {
	t.Parallel()

	t.Run("exit and lifetime expiration", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name       string
			lifetime   time.Duration
			agentExits bool
			wantExit   bool
			wantDetail string
		}{
			{name: "released while running"},
			{name: "agent exits", agentExits: true, wantExit: true, wantDetail: "exit code 3"},
			{name: "outlives lifetime", lifetime: 30 * time.Millisecond, wantExit: true, wantDetail: "maximum lifetime"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				fc := fake.NewClient()
				t.Cleanup(func() { _ = fc.Close() })
				b := NewOpenShellBackend(fc, OpenShellOptions{Instance: "archie", Poll: 5 * time.Millisecond})

				inst, err := b.Acquire(t.Context(), sandbox.Spec{
					Image:    "agent:test",
					Kind:     sandbox.WorkloadAgent,
					Task:     "run-1:step-1",
					Lifetime: tc.lifetime,
				})
				if err != nil {
					t.Fatalf("Acquire: %v", err)
				}
				if tc.agentExits {
					sb, err := fc.Sandboxes().Get(t.Context(), "default", inst.ID())
					if err != nil {
						t.Fatal(err)
					}
					code := int32(3)
					sb.Status.ExitCode = &code
					sb.Status.Phase = v1.SandboxError
					fc.AddSandbox("default", sb)
				}
				wait := 2 * time.Second
				if !tc.wantExit {
					wait = 50 * time.Millisecond
				}
				select {
				case <-inst.Exited():
					if !tc.wantExit {
						t.Fatalf("sandbox exited unexpectedly (%q)", inst.ExitDetail())
					}
					if !strings.Contains(inst.ExitDetail(), tc.wantDetail) {
						t.Fatalf("ExitDetail = %q, want substring %q", inst.ExitDetail(), tc.wantDetail)
					}
				case <-time.After(wait):
					if tc.wantExit {
						t.Fatal("sandbox exit never reported")
					}
				}
				if _, err := b.Release(t.Context(), inst); err != nil {
					t.Fatalf("Release: %v", err)
				}
				if _, err := fc.Sandboxes().Get(t.Context(), "default", inst.ID()); !v1.IsNotFound(err) {
					t.Fatalf("sandbox still exists after release: %v", err)
				}
			})
		}
	})

	t.Run("sweep removes only unowned sandboxes of this instance", func(t *testing.T) {
		t.Parallel()
		fc := fake.NewClient()
		t.Cleanup(func() { _ = fc.Close() })
		b := NewOpenShellBackend(fc, OpenShellOptions{Instance: "archie", Poll: 5 * time.Millisecond})

		liveInst, err := b.Acquire(t.Context(), sandbox.Spec{Image: "agent:test", Kind: sandbox.WorkloadAgent, Task: "live-step"})
		if err != nil {
			t.Fatal(err)
		}
		fc.AddSandbox("default", &v1.Sandbox{
			Name: "archie-orphan-1",
			Spec: v1.SandboxSpec{Template: &v1.SandboxTemplate{Labels: map[string]string{InstanceLabel: "archie"}}},
		})
		fc.AddSandbox("default", &v1.Sandbox{
			Name: "staging-sandbox-1",
			Spec: v1.SandboxSpec{Template: &v1.SandboxTemplate{Labels: map[string]string{InstanceLabel: "staging"}}},
		})
		fc.AddSandbox("default", &v1.Sandbox{Name: "unlabeled-sandbox"})

		if err := b.Sweep(context.Background()); err != nil {
			t.Fatalf("Sweep: %v", err)
		}
		pager, err := fc.Sandboxes().List("default", v1.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		left, err := pager.All(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, sb := range left {
			names = append(names, sb.Name)
		}
		slices.Sort(names)
		want := []string{liveInst.ID(), "staging-sandbox-1", "unlabeled-sandbox"}
		slices.Sort(want)
		if !slices.Equal(names, want) {
			t.Fatalf("left after sweep = %v, want %v", names, want)
		}
		if _, err := b.Release(t.Context(), liveInst); err != nil {
			t.Fatal(err)
		}
		if !maps.Equal(b.live, map[string]*openShellInstance{}) {
			t.Fatalf("live map not empty after release: %v", b.live)
		}
	})
}
