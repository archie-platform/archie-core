package connectors

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sync"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/connectors/internal/pkghost"
	"github.com/archie-platform/archie-core/modules/connectors/internal/script"
	"github.com/archie-platform/archie-core/modules/connectors/internal/store"
)

// An installation with a runner label keeps being launched in this process, so
// its declarations, resolution and lookups are served here and judgement is
// unchanged. Only the judged action's invoke is carried out by a remote runner,
// which holds the target credentials and runs the same scripted connector
// through Local.

// ErrFailed means a remote runner could not run the action and reported why.
var ErrFailed = errors.New("remote runner failed the action")

// RemotePackage is the scripted package a runner executes, as accepted for the
// installation. Credentials are not part of it: the runner holds its own.
type RemotePackage struct {
	Name     string `json:"name"`
	Version  string `json:"version"`
	Manifest []byte `json:"manifest"`
	Script   []byte `json:"script"`
	// Egress and Dial are the grants the instance accepted for the installation.
	Egress []string `json:"egress,omitzero"`
	Dial   []byte   `json:"dial,omitzero"`
}

// RemoteCall is one judged action for a runner to run.
type RemoteCall struct {
	Installation   uuid.UUID      `json:"installation"`
	Label          string         `json:"label"`
	Action         string         `json:"action"`
	Input          jsontext.Value `json:"input"`
	IdempotencyKey string         `json:"idempotency_key,omitzero"`
	// Digest is the digest of the action as judged. The runner runs the action
	// only when its own digest of Action and Input matches.
	Digest  string        `json:"digest"`
	Package RemotePackage `json:"package"`
}

// Failure says why a remote action did not return an output.
type Failure string

// Failures a runner reports.
const (
	// FailureDigest is a call whose action and input do not match the judged
	// digest. Nothing ran.
	FailureDigest Failure = "digest_mismatch"
	// FailureOutcomeUnknown is an action the connector could not confirm, or one
	// whose runner stopped answering before it reported.
	FailureOutcomeUnknown Failure = "outcome_unknown"
	// FailurePending is an action the connector started that is still running.
	FailurePending Failure = "pending"
	// FailureRejected is an action the connector refused for good.
	FailureRejected Failure = "rejected"
	// FailureOther is any other failure.
	FailureOther Failure = "failed"
)

// RemoteResult is what a runner reports for one call. Failure is empty when the
// action succeeded.
type RemoteResult struct {
	Output  string  `json:"output,omitzero"`
	Failure Failure `json:"failure,omitzero"`
	Error   string  `json:"error,omitzero"`
}

// Remote carries a judged action to a runner and returns its result. It returns
// an error only when the call could not be handed over or its result could not
// be read; a failure on the runner is a RemoteResult.
type Remote interface {
	Run(ctx context.Context, call RemoteCall) (RemoteResult, error)
}

// err gives a runner's failure the sentinel an in-process invoke would return.
func (r RemoteResult) err(connector, action string) error {
	switch r.Failure {
	case "":
		return nil
	case FailureDigest:
		return fmt.Errorf("connector %q: action %q: %w", connector, action, ErrDigestMismatch)
	case FailureOutcomeUnknown:
		return fmt.Errorf("connector %q: action %q: %w: %s", connector, action, ErrOutcomeUnknown, r.Error)
	case FailurePending:
		return fmt.Errorf("connector %q: action %q: %w: %s", connector, action, ErrPending, r.Error)
	case FailureRejected:
		return fmt.Errorf("connector %q: action %q: %w: %s", connector, action, ErrRejected, r.Error)
	}
	return fmt.Errorf("connector %q: action %q: %w: %s", connector, action, ErrFailed, r.Error)
}

// UseRemote sets where installations with a runner label send their judged
// actions.
func (m *Module) UseRemote(r Remote) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.remote = r
}

// routeToRunner sends c's judged actions to the runners an installation's label
// names. An installation without a label keeps running them here.
func (m *Module) routeToRunner(c *Connector, a store.Installed) {
	if a.RunnerLabel == "" {
		return
	}
	c.runner = a.RunnerLabel
	c.remoteInvoke = func(ctx context.Context, inv Invocation, digest string) (RemoteResult, error) {
		return m.runOnRunner(ctx, a, inv, digest)
	}
}

// runOnRunner is the invoke of an installation that runs on a runner. The
// caller has checked the action against its declaration.
func (m *Module) runOnRunner(ctx context.Context, a store.Installed, inv Invocation, digest string) (RemoteResult, error) {
	m.mu.RLock()
	remote := m.remote
	m.mu.RUnlock()
	if remote == nil {
		return RemoteResult{}, fmt.Errorf("installation %q runs on runner %q and no runner service is configured", a.Name, a.RunnerLabel)
	}
	source, err := m.packages.Script(ctx, a.VersionID)
	if err != nil {
		return RemoteResult{}, fmt.Errorf("read the package script: %w", err)
	}
	return remote.Run(ctx, RemoteCall{
		Installation: a.ID, Label: a.RunnerLabel, Action: inv.Action, Input: inv.Input,
		IdempotencyKey: inv.IdempotencyKey, Digest: digest,
		Package: RemotePackage{
			Name: a.PackageName, Version: a.Version, Manifest: a.Manifest, Script: source,
			Egress: []string(a.Egress), Dial: a.Dial,
		},
	})
}

// invokeRemote runs a judged action on the runner and records the call the way
// an in-process invoke records it.
func (c *Connector) invokeRemote(ctx context.Context, inv Invocation, digest string) (string, error) {
	req := invokeRequest{Action: inv.Action, Input: inv.Input, IdempotencyKey: inv.IdempotencyKey, Digest: digest}
	res, err := c.remoteInvoke(ctx, inv, digest)
	if err != nil {
		recordCall(ctx, c.name, "invoke", req, nil, err)
		return "", fmt.Errorf("connector %q: invoke %q on runner %q: %w", c.name, inv.Action, c.runner, err)
	}
	if res.Failure != "" {
		recordCall(ctx, c.name, "invoke", req, invokeResponse{
			Output:         res.Output,
			OutcomeUnknown: res.Failure == FailureOutcomeUnknown,
			Pending:        res.Failure == FailurePending,
		}, nil)
		if res.Failure == FailurePending {
			return res.Output, res.err(c.name, inv.Action)
		}
		return "", res.err(c.name, inv.Action)
	}
	recordCall(ctx, c.name, "invoke", req, invokeResponse{Output: res.Output}, nil)
	return res.Output, nil
}

// LocalConfig is what a runner's host holds for one installation: its
// settings and credentials. They never travel from the server.
type LocalConfig struct {
	Settings map[string]string
	Secrets  map[string]string
}

// Local runs judged actions on the host it is started on. The runner uses it
// to run the same scripted connector the server would run in process, with the
// credentials configured on this host.
type Local struct {
	scripts *script.Engine
	log     *slog.Logger

	// mu serialises Execute: a package's runtime runs one call at a time.
	mu     sync.Mutex
	loaded map[uuid.UUID]loadedPackage
}

type loadedPackage struct {
	sum    string
	conn   *Connector
	client *scriptedClient
}

// NewLocal returns a Local that logs through log.
func NewLocal(log *slog.Logger) *Local {
	return &Local{scripts: script.New(script.DefaultLimits), log: log, loaded: map[uuid.UUID]loadedPackage{}}
}

// Close releases the connections the loaded packages hold.
func (l *Local) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for id, p := range l.loaded {
		p.client.close()
		delete(l.loaded, id)
	}
}

// Execute runs one call. The call's digest is checked against its action and
// input before anything is loaded, so an action that differs from the judged
// one never runs. Calls the connector makes are reported to report as JSON
// lines, with credentials removed.
func (l *Local) Execute(ctx context.Context, call RemoteCall, cfg LocalConfig, report func(line string)) RemoteResult {
	if Digest(call.Action, call.Input) != call.Digest {
		return RemoteResult{Failure: FailureDigest, Error: "the action differs from the one judged"}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	conn, err := l.connector(ctx, call, cfg)
	if err != nil {
		return RemoteResult{Failure: FailureOther, Error: err.Error()}
	}
	if report != nil {
		ctx = WithRecorder(ctx, lineRecorder(report))
	}
	out, err := conn.Invoke(ctx, Invocation{Action: call.Action, Input: call.Input, IdempotencyKey: call.IdempotencyKey})
	return resultOf(out, err)
}

// resultOf reports an invoke's outcome the way the server reads it.
func resultOf(out string, err error) RemoteResult {
	switch {
	case err == nil:
		return RemoteResult{Output: out}
	case errors.Is(err, ErrDigestMismatch):
		return RemoteResult{Failure: FailureDigest, Error: err.Error()}
	case errors.Is(err, ErrOutcomeUnknown):
		return RemoteResult{Failure: FailureOutcomeUnknown, Error: err.Error()}
	case errors.Is(err, ErrPending):
		return RemoteResult{Output: out, Failure: FailurePending, Error: err.Error()}
	case rejectedForGood(err), errors.Is(err, ErrNotIdempotent), errors.Is(err, ErrUnknownName):
		return RemoteResult{Failure: FailureRejected, Error: err.Error()}
	}
	return RemoteResult{Failure: FailureOther, Error: err.Error()}
}

// connector returns the package loaded for the call's installation, loading it
// again when the package or its grants changed.
func (l *Local) connector(ctx context.Context, call RemoteCall, cfg LocalConfig) (*Connector, error) {
	p := call.Package
	sum, err := packageSum(p)
	if err != nil {
		return nil, err
	}
	if have, ok := l.loaded[call.Installation]; ok {
		if have.sum == sum {
			return have.conn, nil
		}
		have.client.close()
		delete(l.loaded, call.Installation)
	}
	man, err := pkghost.ParseManifest(p.Manifest)
	if err != nil {
		return nil, err
	}
	a := store.Installed{
		ID: call.Installation, PackageName: p.Name, Version: p.Version, Manifest: p.Manifest,
		Egress: p.Egress, Dial: p.Dial,
	}
	spec := Spec(cfg)
	client, err := buildScriptedClient(ctx, scriptDeps{scripts: l.scripts, log: l.log}, a, man, p.Script, spec, nil)
	if err != nil {
		return nil, err
	}
	conn, err := open(p.Name, client)
	if err != nil {
		client.close()
		return nil, err
	}
	conn.installation = Installation{ID: call.Installation, Scope: store.ScopeInstance}
	l.loaded[call.Installation] = loadedPackage{sum: sum, conn: conn, client: client}
	return conn, nil
}

// packageSum identifies a package and its grants, so a changed package is
// loaded again.
func packageSum(p RemotePackage) (string, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return "", fmt.Errorf("encode the package: %w", err)
	}
	return pkghost.Digest("package", raw), nil
}

// validRunnerLabel is the shape of a runner label.
var validRunnerLabel = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

// ValidRunnerLabel reports whether label can name a group of runners.
func ValidRunnerLabel(label string) bool { return validRunnerLabel.MatchString(label) }

// checkRunnerLabel refuses a label that can't route an installation's actions:
// only a connector delivered as a scripted package runs on a runner, because
// the runner executes the package script and a binary stays on this host.
func checkRunnerLabel(a store.Installed, label string) error {
	if label == "" {
		return nil
	}
	if !ValidRunnerLabel(label) {
		return fmt.Errorf("runner label %q must be lowercase letters, digits, dots, hyphens and underscores", label)
	}
	if a.Contract != store.ContractConnector || len(a.Manifest) == 0 {
		return errors.New("only a scripted connector package can run on a runner")
	}
	return nil
}

type lineRecorder func(line string)

// RecordConnectorCall reports the call as one JSON line.
func (r lineRecorder) RecordConnectorCall(_ context.Context, call Call) {
	raw, err := json.Marshal(call)
	if err != nil {
		r("connector call: " + err.Error())
		return
	}
	r(string(raw))
}
