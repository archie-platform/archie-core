package archied

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-openshell/sdk-go/openshell/v1/fake"
	"github.com/moby/moby/client"

	"github.com/archie-platform/archie-core/internal/container"
	"github.com/archie-platform/archie-core/internal/infrastructure/openshell"
	"github.com/archie-platform/archie-core/internal/storage"
	"github.com/archie-platform/archie-core/modules/connectors/sandbox"
)

type stubStorageBackend struct {
	setupCalls    []storage.TaskRef
	teardownCalls []storage.TaskRef
	mounts        []storage.Mount
}

func (s *stubStorageBackend) Setup(_ context.Context, ref storage.TaskRef) ([]storage.Mount, error) {
	s.setupCalls = append(s.setupCalls, ref)
	return s.mounts, nil
}

func (s *stubStorageBackend) Teardown(_ context.Context, ref storage.TaskRef) error {
	s.teardownCalls = append(s.teardownCalls, ref)
	return nil
}

func (s *stubStorageBackend) CleanupExpired(context.Context, time.Duration) (int, error) {
	return 0, nil
}

type noopSandboxNetworks struct{}

func (noopSandboxNetworks) Create(context.Context, string) error { return nil }
func (noopSandboxNetworks) Remove(context.Context, string) error { return nil }

// TestDockerSandboxBackendFoldsReownIntoHandBack guards that workspace
// ownership repair runs inside Release hand-back when a host workspace has
// unreadable or non-caller-owned entries, and is skipped when ownership is
// already clean.
func TestDockerSandboxBackendFoldsReownIntoHandBack(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		ownerUID  int
		ownerGID  int
		wantReown bool
	}{
		{
			name:      "matching owner skips reown",
			ownerUID:  os.Getuid(),
			ownerGID:  os.Getgid(),
			wantReown: false,
		},
		{
			name:      "mismatched owner triggers reown during hand-back",
			ownerUID:  os.Getuid() + 1,
			ownerGID:  os.Getgid() + 1,
			wantReown: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/create"):
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"Id":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}`))
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/start"):
					w.WriteHeader(http.StatusNoContent)
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/wait"):
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]int{"StatusCode": 0})
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/stop"),
					r.Method == http.MethodDelete:
					w.WriteHeader(http.StatusNoContent)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			cli, err := client.New(client.WithHost(server.URL), client.WithAPIVersion("1.54"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = cli.Close() }()

			pool, err := container.NewPool(t.Context(), container.Config{
				Image:        "agent:test",
				DockerClient: cli,
				Sandbox:      noopSandboxNetworks{},
				Instance:     "archie-test",
			}, nil, slog.New(slog.DiscardHandler))
			if err != nil {
				t.Fatal(err)
			}

			workDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(workDir, "change.txt"), []byte("ok"), 0o600); err != nil {
				t.Fatal(err)
			}

			store := &stubStorageBackend{}
			backend, ok := newDockerSandboxBackend(pool, store, slog.New(slog.DiscardHandler)).(*dockerSandboxBackend)
			if !ok {
				t.Fatal("expected *dockerSandboxBackend")
			}

			var (
				mu         sync.Mutex
				reownCalls int
				reownDir   string
				reownUID   int
				reownGID   int
			)
			backend.reown = func(_ context.Context, dir string, uid, gid int) error {
				mu.Lock()
				defer mu.Unlock()
				reownCalls++
				reownDir, reownUID, reownGID = dir, uid, gid
				return nil
			}

			inst, err := backend.Acquire(t.Context(), sandbox.Spec{
				Image: "agent:test",
				Kind:  sandbox.WorkloadAgent,
				Workspace: sandbox.WorkspaceSpec{
					Path:      workDir,
					HostOwner: &sandbox.HostOwner{UID: tc.ownerUID, GID: tc.ownerGID},
					Owner:     "org",
					Repo:      "repo",
				},
				Network: sandbox.NetworkPolicy{
					Services: []sandbox.ServiceEndpoint{{Name: "nats", URL: "nats://nats.internal:4222"}},
				},
			})
			if err != nil {
				t.Fatalf("Acquire: %v", err)
			}

			res, err := backend.Release(t.Context(), inst)
			if err != nil {
				t.Fatalf("Release: %v", err)
			}
			if res.Format != sandbox.WorkspaceFormatHost || res.Dir != workDir {
				t.Fatalf("Release workspace result = %+v, want host %q", res, workDir)
			}
			if len(store.teardownCalls) != 1 {
				t.Fatalf("storage teardown calls = %d, want 1", len(store.teardownCalls))
			}

			mu.Lock()
			defer mu.Unlock()
			if tc.wantReown {
				if reownCalls != 1 || reownDir != workDir || reownUID != tc.ownerUID || reownGID != tc.ownerGID {
					t.Fatalf("reown = (%d, %q, %d, %d), want (1, %q, %d, %d)", reownCalls, reownDir, reownUID, reownGID, workDir, tc.ownerUID, tc.ownerGID)
				}
			} else if reownCalls != 0 {
				t.Fatalf("reown called %d times, want 0", reownCalls)
			}
		})
	}
}

// TestDockerSandboxBackendPropagatesReownError guards that a hand-back
// ownership failure surfaces from Release alongside storage teardown.
func TestDockerSandboxBackendPropagatesReownError(t *testing.T) {
	t.Parallel()

	store := &stubStorageBackend{}
	backend := &dockerSandboxBackend{
		pool:  &container.Pool{},
		store: store,
		reown: func(context.Context, string, int, int) error {
			return errors.New("chown failed")
		},
		held: map[string]dockerHeldSandbox{
			"ctr-1": {
				workspace: sandbox.WorkspaceSpec{
					Path:      t.TempDir(),
					HostOwner: &sandbox.HostOwner{UID: os.Getuid() + 1, GID: os.Getgid() + 1},
				},
			},
		},
	}

	_, err := backend.Release(t.Context(), &dockerSandboxInstance{ctr: &container.Container{ID: "ctr-1"}})
	if err == nil || !strings.Contains(err.Error(), "chown failed") {
		t.Fatalf("Release err = %v, want chown failure", err)
	}
	if len(store.teardownCalls) != 1 {
		t.Fatalf("storage teardown calls = %d, want 1", len(store.teardownCalls))
	}
}

// TestOpenShellSandboxBackendLifecycle guards the domain-to-OpenShell adapter
// against a fake gateway: Acquire, Release, and Sweep operate solely through
// sandbox.Backend without exposing OpenShell types to orchestration.
func TestOpenShellSandboxBackendLifecycle(t *testing.T) {
	t.Parallel()

	fc := fake.NewClient()
	t.Cleanup(func() { _ = fc.Close() })

	rt := openshell.New(fc, openshell.Options{Instance: "archie-test", Poll: 5 * time.Millisecond})
	backend := newOpenShellSandboxBackend(rt, nil, slog.New(slog.DiscardHandler))

	inst, err := backend.Acquire(t.Context(), sandbox.Spec{
		Image: "agent:test",
		Kind:  sandbox.WorkloadAgent,
		Env:   map[string]string{"ARCHIE_TEST": "1"},
		Network: sandbox.NetworkPolicy{
			Services:       []sandbox.ServiceEndpoint{{Name: "nats", URL: "nats://nats.example.internal:4222"}},
			ModelProviders: []sandbox.ModelProvider{{Gateway: "gw-1", Host: "api.anthropic.com", Port: 443}},
			Egress:         []sandbox.EgressRule{{Host: "mcp.example.internal", Port: 8443}},
		},
	})
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if inst.ID() == "" {
		t.Fatal("expected non-empty sandbox ID")
	}

	if _, err := backend.Release(t.Context(), inst); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if err := backend.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
}
