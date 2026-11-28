package archied

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"syscall"

	"github.com/archie-platform/archie-core/internal/container"
	"github.com/archie-platform/archie-core/internal/infrastructure/egress"
	"github.com/archie-platform/archie-core/internal/infrastructure/openshell"
	"github.com/archie-platform/archie-core/internal/storage"
	"github.com/archie-platform/archie-core/modules/connectors/sandbox"
)

type dockerHeldSandbox struct {
	ctr       *container.Container
	ref       storage.TaskRef
	workspace sandbox.WorkspaceSpec
}

type dockerSandboxBackend struct {
	pool  *container.Pool
	store storage.Backend
	log   *slog.Logger

	// reown repairs host workspace ownership on Release hand-back; defaults to
	// pool.Reown and is overridable in tests.
	reown func(ctx context.Context, dir string, uid, gid int) error

	mu   sync.Mutex
	held map[string]dockerHeldSandbox
}

// newDockerSandboxBackend adapts pool and store into a sandbox.Backend.
// A nil pool or store yields nil so the daemon parks tasks rather than running
// with an incomplete Docker backend.
func newDockerSandboxBackend(pool *container.Pool, store storage.Backend, log *slog.Logger) sandbox.Backend {
	if pool == nil || store == nil {
		return nil
	}
	return &dockerSandboxBackend{
		pool:  pool,
		store: store,
		log:   log,
		reown: pool.Reown,
		held:  map[string]dockerHeldSandbox{},
	}
}

type dockerSandboxInstance struct {
	ctr *container.Container
}

func (i *dockerSandboxInstance) ID() string              { return i.ctr.ID }
func (i *dockerSandboxInstance) Exited() <-chan struct{} { return i.ctr.Exited() }
func (i *dockerSandboxInstance) ExitDetail() string      { return i.ctr.ExitDetail() }

func (b *dockerSandboxBackend) Acquire(ctx context.Context, spec sandbox.Spec) (sandbox.Instance, error) {
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	ref := taskRefFromWorkspace(spec.Workspace)
	mounts, err := b.store.Setup(ctx, ref)
	if err != nil {
		return nil, fmt.Errorf("storage setup: %w", err)
	}
	if spec.Network.ProxyCAHostPath != "" {
		mounts = append(mounts, storage.Mount{
			Type:        storage.MountTypeBind,
			Source:      spec.Network.ProxyCAHostPath,
			Destination: spec.Network.ProxyCASandboxPath,
			Shared:      true,
		})
	}
	networkEnv, err := egress.WorkerEnv(workerEndpointsFromPolicy(spec.Network.Services))
	if err != nil {
		b.teardownQuietly(ctx, ref)
		return nil, err
	}
	env := slices.Concat(networkEnv, sandboxEnvList(spec))
	ctr, err := b.pool.Acquire(ctx, spec.Image, mounts, env)
	if err != nil {
		b.teardownQuietly(ctx, ref)
		return nil, err
	}
	b.mu.Lock()
	b.held[ctr.ID] = dockerHeldSandbox{ctr: ctr, ref: ref, workspace: spec.Workspace}
	b.mu.Unlock()
	return &dockerSandboxInstance{ctr: ctr}, nil
}

func (b *dockerSandboxBackend) Release(ctx context.Context, inst sandbox.Instance) (sandbox.WorkspaceResult, error) {
	if inst == nil {
		return sandbox.WorkspaceResult{}, nil
	}
	b.mu.Lock()
	held, ok := b.held[inst.ID()]
	delete(b.held, inst.ID())
	b.mu.Unlock()

	if ok {
		b.pool.Release(ctx, held.ctr)
	} else if di, isDocker := inst.(*dockerSandboxInstance); isDocker {
		b.pool.Release(ctx, di.ctr)
	}

	var errs []error
	ws := held.workspace
	if ok && ws.Path != "" && ws.HostOwner != nil && b.reown != nil {
		if needsReown(ws.Path, ws.HostOwner.UID, ws.HostOwner.GID) {
			if err := b.reown(context.WithoutCancel(ctx), ws.Path, ws.HostOwner.UID, ws.HostOwner.GID); err != nil {
				errs = append(errs, fmt.Errorf("hand back workspace ownership: %w", err))
			}
		}
	}
	if ok {
		if err := b.store.Teardown(context.WithoutCancel(ctx), held.ref); err != nil {
			errs = append(errs, fmt.Errorf("storage teardown: %w", err))
		}
	}
	result := sandbox.WorkspaceResult{}
	if ws.Path != "" {
		result.Format = sandbox.WorkspaceFormatHost
		result.Dir = ws.Path
	}
	return result, errors.Join(errs...)
}

func (b *dockerSandboxBackend) Sweep(context.Context) error {
	return nil
}

func (b *dockerSandboxBackend) teardownQuietly(ctx context.Context, ref storage.TaskRef) {
	if err := b.store.Teardown(context.WithoutCancel(ctx), ref); err != nil && b.log != nil {
		b.log.WarnContext(ctx, "storage teardown after failed acquire", "err", err)
	}
}

// needsReown reports whether dir contains any entry not owned by uid:gid or
// unreadable to the current process, indicating a killed container left root-
// owned files behind.
func needsReown(dir string, uid, gid int) bool {
	if uid < 0 || gid < 0 {
		return false
	}
	var repair bool
	err := filepath.WalkDir(dir, func(path string, _ fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			repair = true
			return filepath.SkipAll
		}
		info, err := os.Lstat(path)
		if err != nil {
			repair = true
			return filepath.SkipAll
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if ok && (int(st.Uid) != uid || int(st.Gid) != gid) {
			repair = true
			return filepath.SkipAll
		}
		return nil
	})
	return repair || err != nil
}

type openShellHeldSandbox struct {
	sb        *openshell.Sandbox
	ref       storage.TaskRef
	workspace sandbox.WorkspaceSpec
	hasStore  bool
}

type openShellSandboxBackend struct {
	rt    *openshell.Runtime
	store storage.Backend
	log   *slog.Logger

	mu   sync.Mutex
	held map[string]openShellHeldSandbox
}

// newOpenShellSandboxBackend adapts rt and optional store into a sandbox.Backend.
func newOpenShellSandboxBackend(rt *openshell.Runtime, store storage.Backend, log *slog.Logger) sandbox.Backend {
	if rt == nil {
		return nil
	}
	return &openShellSandboxBackend{
		rt:    rt,
		store: store,
		log:   log,
		held:  map[string]openShellHeldSandbox{},
	}
}

func (b *openShellSandboxBackend) Acquire(ctx context.Context, spec sandbox.Spec) (sandbox.Instance, error) {
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	ref := taskRefFromWorkspace(spec.Workspace)
	var mounts []storage.Mount
	usedStore := false
	if b.store != nil && spec.Workspace.Path != "" {
		var err error
		mounts, err = b.store.Setup(ctx, ref)
		if err != nil {
			return nil, fmt.Errorf("storage setup: %w", err)
		}
		usedStore = true
	}
	launch := openshell.Launch{
		Image:     spec.Image,
		Mounts:    mounts,
		Env:       sandboxEnvList(spec),
		Worker:    workerEndpointsFromPolicy(spec.Network.Services),
		Providers: openShellProvidersFromPolicy(spec.Network.ModelProviders),
		Hosts:     egressHostsFromPolicy(spec.Network.Egress),
	}
	sb, err := b.rt.Acquire(ctx, launch)
	if err != nil {
		if usedStore {
			if terr := b.store.Teardown(context.WithoutCancel(ctx), ref); terr != nil && b.log != nil {
				b.log.WarnContext(ctx, "storage teardown after failed acquire", "err", terr)
			}
		}
		return nil, err
	}
	b.mu.Lock()
	b.held[sb.ID()] = openShellHeldSandbox{sb: sb, ref: ref, workspace: spec.Workspace, hasStore: usedStore}
	b.mu.Unlock()
	return sb, nil
}

func (b *openShellSandboxBackend) Release(ctx context.Context, inst sandbox.Instance) (sandbox.WorkspaceResult, error) {
	if inst == nil {
		return sandbox.WorkspaceResult{}, nil
	}
	b.mu.Lock()
	held, ok := b.held[inst.ID()]
	delete(b.held, inst.ID())
	b.mu.Unlock()

	if ok {
		b.rt.Release(ctx, held.sb)
	} else if sb, isOS := inst.(*openshell.Sandbox); isOS {
		b.rt.Release(ctx, sb)
	}

	var err error
	if ok && held.hasStore {
		err = b.store.Teardown(context.WithoutCancel(ctx), held.ref)
	}
	result := sandbox.WorkspaceResult{}
	if held.workspace.Path != "" {
		result.Format = sandbox.WorkspaceFormatHost
		result.Dir = held.workspace.Path
	}
	return result, err
}

func (b *openShellSandboxBackend) Sweep(ctx context.Context) error {
	return b.rt.Sweep(ctx)
}

func taskRefFromWorkspace(ws sandbox.WorkspaceSpec) storage.TaskRef {
	return storage.TaskRef{
		Owner:             ws.Owner,
		Repo:              ws.Repo,
		Ecosystem:         ws.Ecosystem,
		WorktreeDir:       ws.Path,
		PersistentStorage: ws.Persistent,
	}
}

func sandboxEnvList(spec sandbox.Spec) []string {
	var env []string
	if spec.Workspace.HostOwner != nil {
		env = append(env,
			fmt.Sprintf("WORKTREE_UID=%d", spec.Workspace.HostOwner.UID),
			fmt.Sprintf("WORKTREE_GID=%d", spec.Workspace.HostOwner.GID),
		)
	}
	for _, k := range slices.Sorted(maps.Keys(spec.Env)) {
		env = append(env, k+"="+spec.Env[k])
	}
	return env
}

func workerEndpointsFromPolicy(services []sandbox.ServiceEndpoint) egress.Endpoints {
	var out egress.Endpoints
	for _, svc := range services {
		switch svc.Name {
		case "nats":
			out.NATS = svc.URL
		case "state-store":
			out.StateStore = svc.URL
			out.StateStoreToken = svc.Token
			out.StateStoreCA = svc.CAPEM
		}
	}
	return out
}

func openShellProvidersFromPolicy(providers []sandbox.ModelProvider) []openshell.Provider {
	if len(providers) == 0 {
		return nil
	}
	out := make([]openshell.Provider, 0, len(providers))
	for _, p := range providers {
		out = append(out, openshell.Provider{Gateway: p.Gateway, Host: p.Host, Port: p.Port})
	}
	return out
}

func egressHostsFromPolicy(rules []sandbox.EgressRule) []string {
	if len(rules) == 0 {
		return nil
	}
	hosts := make([]string, 0, len(rules))
	for _, r := range rules {
		if r.Port > 0 {
			hosts = append(hosts, net.JoinHostPort(r.Host, strconv.Itoa(r.Port)))
		} else {
			hosts = append(hosts, r.Host)
		}
	}
	return hosts
}
