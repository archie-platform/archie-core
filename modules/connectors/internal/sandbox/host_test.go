package sandbox

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	v1 "github.com/ai-openshell/sdk-go/openshell/v1"
	"github.com/ai-openshell/sdk-go/openshell/v1/fake"
	"github.com/ai-openshell/sdk-go/openshell/v1/types"
	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/connectors/sandbox"
)

type stubProfiles struct {
	v1.ProfileInterface
	known map[string]bool
}

func (s stubProfiles) Get(_ context.Context, _, id string) (*v1.ProviderProfile, error) {
	if s.known[id] {
		return &v1.ProviderProfile{ID: id}, nil
	}
	return nil, &types.StatusError{Code: types.ErrorNotFound, Message: "no such profile"}
}

func (s stubProfiles) Import(_ context.Context, _ string, items []v1.ProfileImportItem) (*v1.ImportResult, error) {
	for _, it := range items {
		s.known[it.Profile.ID] = true
	}
	return &v1.ImportResult{Imported: true}, nil
}

type stubProviders struct {
	v1.ProviderInterface
	profiles stubProfiles
}

func (s stubProviders) Profiles() v1.ProfileInterface { return s.profiles }

type fakeGatewayClient struct {
	*fake.Client
	providers stubProviders
}

func newFakeGatewayClient(t *testing.T) *fakeGatewayClient {
	t.Helper()
	client := fake.NewClient()
	t.Cleanup(func() { _ = client.Close() })
	return &fakeGatewayClient{
		Client:    client,
		providers: stubProviders{ProviderInterface: client.Providers(), profiles: stubProfiles{known: map[string]bool{}}},
	}
}

func (c *fakeGatewayClient) Providers() v1.ProviderInterface { return c.providers }

type stubCredResolver struct {
	byID   map[uuid.UUID]string
	byName map[string]string
}

func (s stubCredResolver) BearerTokenByID(_ context.Context, _ string, id uuid.UUID) (string, error) {
	v, ok := s.byID[id]
	if !ok {
		return "", context.DeadlineExceeded
	}
	return v, nil
}

func (s stubCredResolver) BearerTokenByName(_ context.Context, _, name string) (string, error) {
	v, ok := s.byName[name]
	if !ok {
		return "", context.DeadlineExceeded
	}
	return v, nil
}

// TestHostAuthorityPlaceholdersAndCrashSweep guards the core sandbox host:
// images come strictly from the host's accepted authority, real credentials
// stay in the gateway while sandboxes see only placeholders, Release cleans up
// both sandboxes and gateway providers, and a post-crash Sweep removes all
// orphaned sandboxes and providers.
func TestHostAuthorityPlaceholdersAndCrashSweep(t *testing.T) {
	t.Parallel()

	fc := newFakeGatewayClient(t)

	modelCredID := uuid.New()
	const realModelKey = "sk-ant-plainly-fake-model-key"
	const realForgeToken = "ghp-plainly-fake-forge-token" //nolint:gosec // plainly fake test fixture verifying secret never enters sandbox env
	creds := stubCredResolver{
		byID:   map[uuid.UUID]string{modelCredID: realModelKey},
		byName: map[string]string{"forge-read": realForgeToken},
	}

	authority := sandbox.ImageAuthority{Agent: "ghcr.io/archie/agent:v1.2.3", Script: "ghcr.io/archie/script:v1.2.3"}
	host, err := NewOpenShellHost(fc, OpenShellOptions{
		Workspace:    "default",
		Instance:     "archie-test",
		ServicesHost: "archie.internal",
		Poll:         5 * time.Millisecond,
		Log:          slog.New(slog.DiscardHandler),
	}, authority, creds, func(_ context.Context, name string) bool {
		return name == "prometheus.query"
	}, nil)
	if err != nil {
		t.Fatalf("NewOpenShellHost: %v", err)
	}

	// Action attempting to supply an image is rejected at Classify.
	if _, _, _, err := host.Classify(t.Context(), []byte(`{"task":"t1","image":"evil:latest"}`)); err == nil {
		t.Fatal("Classify accepted image in action payload")
	}

	policy := sandbox.Policy{
		Kind:      sandbox.WorkloadAgent,
		Task:      "run-1:step-1",
		ToolSet:   []string{"prometheus.query"},
		Workspace: sandbox.WorkspaceSpec{Source: "https://forge.example.com/org/repo.git", Ref: "main", ReadOnly: true, ReadCredential: "forge-read"},
		Egress:    []sandbox.EgressRule{{Host: "forge.example.com", Methods: []string{"GET"}}},
		Credentials: []sandbox.CredentialRequest{{
			Name:   "forge-read",
			EnvVar: "FORGE_READ_TOKEN",
			Hosts:  []string{"forge.example.com"},
		}},
	}
	managed, err := host.Start(t.Context(), StartRequest{
		OrgID:   "default",
		StepKey: "run-1:step-1",
		Policy:  policy,
		Endpoints: sandbox.RuntimeEndpoints{
			ToolEndpoint: &sandbox.ServiceEndpoint{Name: "mcp", URL: "https://127.0.0.1:8443/mcp", Token: "step-tok"},
			ModelProviders: []sandbox.ModelEndpoint{{
				Name: "anthropic", Class: "anthropic", CredentialID: modelCredID,
			}},
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	if managed.Info.Image != authority.Agent {
		t.Fatalf("sandbox image = %q, want authority %q", managed.Info.Image, authority.Agent)
	}
	if !managed.Info.ReadOnly {
		t.Fatal("expected read-only classification for read-only tools + GET workspace clone")
	}

	sb, err := fc.Sandboxes().Get(t.Context(), "default", managed.Instance.ID())
	if err != nil {
		t.Fatalf("fake Get sandbox: %v", err)
	}
	for k, v := range sb.Spec.Environment {
		if strings.Contains(v, realModelKey) || strings.Contains(v, realForgeToken) {
			t.Fatalf("real secret leaked into sandbox env[%s]=%q", k, v)
		}
	}
	ph := sb.Spec.Environment["FORGE_READ_TOKEN"]
	if !strings.HasPrefix(ph, "archie-ph-") {
		t.Fatalf("expected opaque placeholder in FORGE_READ_TOKEN, got %q", ph)
	}
	if len(sb.Spec.Providers) != 2 {
		t.Fatalf("expected 2 attached gateway providers (model + credential), got %v", sb.Spec.Providers)
	}

	// Releasing by step cleans up both sandbox and gateway providers.
	if _, err := host.ReleaseForStep(t.Context(), "run-1:step-1"); err != nil {
		t.Fatalf("ReleaseForStep: %v", err)
	}
	if _, err := fc.Sandboxes().Get(t.Context(), "default", managed.Instance.ID()); !v1.IsNotFound(err) {
		t.Fatalf("sandbox still exists after release: %v", err)
	}
	provs, err := fc.Providers().ListAll(t.Context(), "default")
	if err != nil {
		t.Fatal(err)
	}
	if len(provs) != 0 {
		t.Fatalf("gateway providers left after release: %d", len(provs))
	}

	// Simulate crash mid-step: start a sandbox without releasing it, then
	// construct a fresh Host for the same instance and run Sweep.
	crashed, err := host.Start(t.Context(), StartRequest{
		OrgID:   "default",
		StepKey: "run-2:step-1",
		Policy:  sandbox.Policy{Kind: sandbox.WorkloadAgent, Task: "run-2:step-1", ToolSet: []string{"prometheus.query"}},
		Endpoints: sandbox.RuntimeEndpoints{
			ModelProviders: []sandbox.ModelEndpoint{{Name: "anthropic", Class: "anthropic", CredentialID: modelCredID}},
		},
	})
	if err != nil {
		t.Fatalf("Start before crash: %v", err)
	}
	// Detach watcher goroutine without deleting gateway resources.
	host.mu.Lock()
	delete(host.active, crashed.Instance.ID())
	delete(host.byStep, "run-2:step-1")
	host.mu.Unlock()
	if oi, ok := crashed.Instance.(*openShellInstance); ok {
		oi.stop()
		<-oi.done
	}

	restarted, err := NewOpenShellHost(fc, OpenShellOptions{
		Workspace: "default",
		Instance:  "archie-test",
	}, authority, creds, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep after crash: %v", err)
	}
	if _, err := fc.Sandboxes().Get(t.Context(), "default", crashed.Instance.ID()); !v1.IsNotFound(err) {
		t.Fatalf("orphaned sandbox survived Sweep: %v", err)
	}
	leftProvs, err := fc.Providers().ListAll(t.Context(), "default")
	if err != nil {
		t.Fatal(err)
	}
	if len(leftProvs) != 0 {
		t.Fatalf("orphaned gateway providers survived Sweep: %v", slices.Collect(func(yield func(string) bool) {
			for _, p := range leftProvs {
				if !yield(p.Name) {
					return
				}
			}
		}))
	}
}
