package pkghost

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"filippo.io/age"
	"filippo.io/age/armor"
)

// Why a host function call was refused.
var (
	// ErrNotGranted means the call reaches outside the manifest's grants. It is
	// recorded as a finding.
	ErrNotGranted = errors.New("call is outside the package's grants")
	// ErrOverCap means a value passed its size cap.
	ErrOverCap = errors.New("value is over its size cap")
	// ErrUnavailable means the host has nothing behind the function.
	ErrUnavailable = errors.New("host function is not available")
)

// Outcomes a record carries.
const (
	OutcomeOK      = "ok"
	OutcomeRefused = "refused"
	OutcomeOverCap = "over_cap"
	OutcomeError   = "error"
)

// HostLimits are the size caps core enforces on what crosses the host
// functions, in bytes.
type HostLimits struct {
	FetchRequest, FetchResponse int
	StateValue, EmitPayload     int
	ModelRequest, Asset         int
	DialRead, DialWrite         int
	LogMessage                  int
	MaxConns                    int
	MinSchedule                 time.Duration
}

// DefaultHostLimits are the caps a package runs under unless the host sets
// others.
var DefaultHostLimits = HostLimits{
	FetchRequest: 1 << 20, FetchResponse: 4 << 20,
	StateValue: 64 << 10, EmitPayload: 256 << 10,
	ModelRequest: 256 << 10, Asset: 1 << 20,
	DialRead: 64 << 10, DialWrite: 64 << 10,
	LogMessage: 4 << 10, MaxConns: 4,
	MinSchedule: 10 * time.Second,
}

// Record is one host function call as core recorded it. Request and Response
// have every secret the package read scrubbed out.
type Record struct {
	Package  string
	Function string
	Outcome  string
	// Finding is set for a call outside the grants, which tightens the action
	// class.
	Finding  bool
	Request  jsontext.Value
	Response jsontext.Value
	Error    string
	At       time.Time
}

// Recorder keeps host function records.
type Recorder interface {
	Record(ctx context.Context, r Record)
}

// FetchRequest is one outbound HTTP request, already checked against the
// grants. Allow decides whether a redirect may be followed.
type FetchRequest struct {
	Method        string
	URL           *url.URL
	Header        map[string]string
	Body          []byte
	ClientCertPEM []byte
	// ServerCertPEM pins the server: the handshake fails unless the server
	// presents exactly this certificate. The host's trust store decides when it
	// is empty, which is what a self-signed server cannot satisfy.
	ServerCertPEM []byte
	Allow         func(*url.URL) bool
	MaxResponse   int
}

// FetchResponse is what came back.
type FetchResponse struct {
	Status int
	Header map[string]string
	Body   []byte
}

// Fetcher performs a checked fetch.
type Fetcher interface {
	Do(ctx context.Context, r FetchRequest) (FetchResponse, error)
}

// Dialer opens a checked connection.
type Dialer interface {
	Dial(ctx context.Context, host string, port int, useTLS bool) (io.ReadWriteCloser, error)
}

// SSHResult is what one command printed and how it ended.
type SSHResult struct {
	Stdout, Stderr string
	Exit           int
}

// SSHSession is a core-run SSH connection. It runs one command at a time, with
// no shell, no port forwarding and no file transfer.
type SSHSession interface {
	Exec(ctx context.Context, command string, maxOutput int) (SSHResult, error)
	Close() error
}

// SSHDialer connects over SSH for a package. It checks the server's host key
// against hostKey and authenticates with privateKey, so neither is the
// script's to hold.
type SSHDialer interface {
	DialSSH(ctx context.Context, host string, port int, user, hostKey string, privateKey []byte) (SSHSession, error)
}

// SecretReader resolves a granted secret reference to its value.
type SecretReader interface {
	Secret(ctx context.Context, ref string) ([]byte, error)
}

// StateStore keeps a package's state for one installation and organisation.
type StateStore interface {
	Get(ctx context.Context, key string) (value []byte, found bool, err error)
	Put(ctx context.Context, key string, value []byte) error
}

// Scheduler sets how often core calls the package's tick.
type Scheduler interface {
	Every(ctx context.Context, d time.Duration) error
}

// Emitter takes the events a package emits, already checked against the
// manifest.
type Emitter interface {
	Emit(ctx context.Context, e Event) error
}

// Modeler runs a model call. Core runs and records it.
type Modeler interface {
	Complete(ctx context.Context, request jsontext.Value) (jsontext.Value, error)
}

// Backends are what stands behind the host functions. A nil one makes its
// function return ErrUnavailable.
type Backends struct {
	Fetch    Fetcher
	Dial     Dialer
	SSH      SSHDialer
	Secrets  SecretReader
	State    StateStore
	Schedule Scheduler
	Emit     Emitter
	Model    Modeler
	// Assets are the read-only files shipped in the package.
	Assets fs.FS
	Record Recorder
	Log    *slog.Logger
	Now    func() time.Time
}

// Binder places a host function in a script's runtime. script.Runtime is the
// one implementation.
type Binder interface {
	Bind(name string, fn func(ctx context.Context, args []any) (any, error)) error
}

// HostFunctions are the only way a package reaches outside. Each call is
// checked against the manifest's grants and size caps and recorded.
type HostFunctions struct {
	m      *Manifest
	b      Backends
	limits HostLimits

	mu      sync.Mutex
	secrets [][]byte
	conns   map[int]handle
	nextID  int
	// accepted are the ssh targets the operator accepted for this
	// installation, each with its pinned host key.
	accepted []DialTarget
	// hosts are the fetch hosts the operator accepted, used when the manifest
	// grants "*".
	hosts []string
	// settings are the installation's non-secret setting values.
	settings map[string]string
}

// AcceptHosts sets the fetch hosts the operator accepted. The manifest must
// grant "*" or cover each one.
func (h *HostFunctions) AcceptHosts(hosts []string) error {
	for _, host := range hosts {
		host = strings.ToLower(host)
		if !hostRE.MatchString(host) || strings.HasPrefix(host, "*") {
			return fmt.Errorf("accepted host %q must be a host name", host)
		}
		if !h.manifestCovers(host) {
			return fmt.Errorf("accepted host %q is outside the manifest's host grants: %w", host, ErrNotGranted)
		}
	}
	h.mu.Lock()
	h.hosts = slices.Clone(hosts)
	h.mu.Unlock()
	return nil
}

// UseSettings gives the script the installation's setting values: only keys the
// manifest declares, and never a secret one, which the script reads with
// secret().
func (h *HostFunctions) UseSettings(values map[string]string) {
	out := map[string]string{}
	for _, s := range h.m.Settings {
		if v, ok := values[s.Key]; ok && !s.Secret {
			out[s.Key] = v
		}
	}
	h.mu.Lock()
	h.settings = out
	h.mu.Unlock()
}

// handle is one open connection: a raw socket or an ssh session.
type handle struct {
	raw io.ReadWriteCloser
	ssh SSHSession
}

func (h handle) close() error {
	if h.ssh != nil {
		return h.ssh.Close()
	}
	return h.raw.Close()
}

// Accept sets the ssh targets the operator accepted. Each pins its host key
// and must fall within what the manifest declared.
func (h *HostFunctions) Accept(targets []DialTarget) error {
	for _, t := range targets {
		if err := t.validate(true); err != nil {
			return err
		}
		if t.Protocol != ProtocolSSH || !slices.ContainsFunc(h.m.Grants.Dial, func(d DialTarget) bool {
			return d.Covers(t)
		}) {
			return fmt.Errorf("accepted target %s:%d is outside the manifest's dial grants: %w", t.Host, t.Port, ErrNotGranted)
		}
	}
	h.mu.Lock()
	h.accepted = slices.Clone(targets)
	h.mu.Unlock()
	return nil
}

// NewHostFunctions returns the host functions of a package.
func NewHostFunctions(m *Manifest, b Backends, l HostLimits) *HostFunctions {
	if b.Now == nil {
		b.Now = time.Now
	}
	return &HostFunctions{m: m, b: b, limits: l, conns: map[int]handle{}}
}

// result is what one host function produced: the value the script gets and
// what is recorded. A nil resp records no response.
type result struct {
	value any
	req   any
	resp  any
}

type hostFunc func(ctx context.Context, args []any) (result, error)

// Bind places every host function in rt.
func (h *HostFunctions) Bind(rt Binder) error {
	funcs := map[string]hostFunc{
		"fetch": h.fetch, "dial": h.dial, "conn.read": h.connRead, "conn.exec": h.connExec, "conn.write": h.connWrite, "conn.close": h.connClose,
		"secret": h.secret, "state.get": h.stateGet, "state.put": h.statePut,
		"schedule": h.schedule, "emit": h.emit, "model": h.model, "asset": h.asset,
		"crypto.hmac": h.hmac, "crypto.sign": h.sign, "crypto.decrypt": h.decrypt,
		"log": h.log, "now": h.now, "setting": h.setting,
	}
	for name, fn := range funcs {
		if err := rt.Bind(name, h.wrap(name, fn)); err != nil {
			return fmt.Errorf("bind %s: %w", name, err)
		}
	}
	return nil
}

// CloseConns closes every connection a call left open. The caller runs it
// after each entry-point call, so a connection never outlives its call.
func (h *HostFunctions) CloseConns() {
	h.mu.Lock()
	conns := h.conns
	h.conns = map[int]handle{}
	h.mu.Unlock()
	for _, c := range conns {
		_ = c.close()
	}
}

func (h *HostFunctions) wrap(name string, fn hostFunc) func(context.Context, []any) (any, error) {
	return func(ctx context.Context, args []any) (any, error) {
		res, err := fn(ctx, args)
		rec := Record{Package: h.m.Name, Function: name, Outcome: OutcomeOK, At: h.b.Now(), Request: h.scrub(res.req), Response: h.scrub(res.resp)}
		if err != nil {
			rec.Error = h.scrubText(err.Error())
			switch {
			case errors.Is(err, ErrNotGranted):
				rec.Outcome, rec.Finding = OutcomeRefused, true
			case errors.Is(err, ErrOverCap):
				rec.Outcome = OutcomeOverCap
			default:
				rec.Outcome = OutcomeError
			}
		}
		if h.b.Record != nil {
			h.b.Record.Record(ctx, rec)
		}
		return res.value, err
	}
}

// remember keeps a secret value so no record can carry it.
func (h *HostFunctions) remember(v []byte) {
	if len(v) == 0 {
		return
	}
	h.mu.Lock()
	h.secrets = append(h.secrets, slices.Clone(v))
	h.mu.Unlock()
}

func (h *HostFunctions) scrub(v any) jsontext.Value {
	if v == nil {
		return nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return jsontext.Value(`"unrecordable"`)
	}
	return jsontext.Value(h.scrubText(string(raw)))
}

func (h *HostFunctions) scrubText(s string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, secret := range h.secrets {
		for _, form := range []string{string(secret), jsonEscaped(secret), base64.StdEncoding.EncodeToString(secret), hex.EncodeToString(secret)} {
			if form != "" {
				s = strings.ReplaceAll(s, form, "[secret]")
			}
		}
	}
	return s
}

func jsonEscaped(v []byte) string {
	raw, err := json.Marshal(string(v))
	if err != nil || len(raw) < 2 {
		return ""
	}
	return string(raw[1 : len(raw)-1])
}

// granted reports whether host is covered by the fetch grants: an exact name,
// or a subdomain of a "*.domain" grant.
func (h *HostFunctions) granted(host string) bool {
	host = strings.ToLower(host)
	h.mu.Lock()
	accepted := h.hosts
	h.mu.Unlock()
	return slices.Contains(accepted, host) && h.manifestCovers(host)
}

// manifestCovers reports whether the manifest's own host grants include host.
func (h *HostFunctions) manifestCovers(host string) bool {
	return CoversHost(h.m.Grants.Hosts, host)
}

// CoversHost reports whether a host is covered by an exact or wildcard grant.
func CoversHost(grants []string, host string) bool {
	if slices.Contains(grants, "*") {
		return true
	}
	for _, g := range grants {
		if g == host {
			return true
		}
		if suffix, ok := strings.CutPrefix(g, "*"); ok && strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

func (h *HostFunctions) fetch(ctx context.Context, args []any) (result, error) {
	if h.b.Fetch == nil {
		return result{}, fmt.Errorf("fetch: %w", ErrUnavailable)
	}
	in, err := objectArg(args, "fetch")
	if err != nil {
		return result{}, err
	}
	rawURL, _ := in["url"].(string)
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" {
		return result{req: in}, fmt.Errorf("fetch: %q is not an http or https URL", rawURL)
	}
	if u.User != nil {
		return result{req: in}, errors.New("fetch: a URL carries no credentials; use a header")
	}
	method := strings.ToUpper(stringOr(in["method"], "GET"))
	rec := map[string]any{"method": method, "url": u.Redacted(), "headers": redactHeaders(stringMap(in["headers"])), "body": in["body"]}
	if !h.granted(u.Hostname()) {
		return result{req: rec}, fmt.Errorf("fetch %s: %w", u.Hostname(), ErrNotGranted)
	}
	body := []byte(stringOr(in["body"], ""))
	if len(body) > h.limits.FetchRequest {
		return result{req: rec}, fmt.Errorf("fetch: request body is %d bytes, the cap is %d: %w", len(body), h.limits.FetchRequest, ErrOverCap)
	}
	req := FetchRequest{
		Method: method, URL: u, Header: stringMap(in["headers"]), Body: body,
		Allow:       func(next *url.URL) bool { return h.granted(next.Hostname()) },
		MaxResponse: h.limits.FetchResponse,
	}
	if ref, _ := in["client_cert"].(string); ref != "" {
		pem, err := h.read(ctx, ref)
		if err != nil {
			return result{req: rec}, err
		}
		req.ClientCertPEM = pem
	}
	if err := h.pinServerCert(in, rec, &req); err != nil {
		return result{req: rec}, err
	}
	resp, err := h.b.Fetch.Do(ctx, req)
	if err != nil {
		return result{req: rec}, fmt.Errorf("fetch %s: %w", u.Hostname(), err)
	}
	if len(resp.Body) > h.limits.FetchResponse {
		return result{req: rec}, fmt.Errorf("fetch: response is over %d bytes: %w", h.limits.FetchResponse, ErrOverCap)
	}
	h.rememberResponseToken(resp.Body)
	out := map[string]any{"status": resp.Status, "headers": resp.Header, "body": string(resp.Body)}
	return result{value: out, req: rec, resp: out}, nil
}

func (h *HostFunctions) rememberResponseToken(body []byte) {
	if !bytes.Contains(body, []byte(`"access_token"`)) {
		return
	}
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	if json.Unmarshal(body, &tok) == nil && tok.AccessToken != "" {
		h.remember([]byte(tok.AccessToken))
	}
}

// pinServerCert sets the certificate a fetch pins its server to, and names it
// in the record by fingerprint rather than carrying the whole PEM on every
// call. A server certificate is public, so it is a value on the call, not a
// secret to resolve.
func (h *HostFunctions) pinServerCert(in, rec map[string]any, req *FetchRequest) error {
	pem, _ := in["server_cert"].(string)
	if pem == "" {
		return nil
	}
	sum, err := certFingerprint([]byte(pem))
	if err != nil {
		return fmt.Errorf("fetch: server_cert: %w", err)
	}
	req.ServerCertPEM = []byte(pem)
	rec["server_cert"] = sum
	return nil
}

func (h *HostFunctions) dial(ctx context.Context, args []any) (result, error) {
	if len(args) < 2 {
		return result{}, errors.New("dial: host and port are required")
	}
	host, _ := args[0].(string)
	host = strings.ToLower(host)
	port, _ := toInt(args[1])
	var opts map[string]any
	if len(args) > 2 {
		opts, _ = args[2].(map[string]any)
	}
	useTLS, _ := opts["tls"].(bool)
	protocol, _ := opts["protocol"].(string)
	user, _ := opts["user"].(string)
	auth, _ := opts["auth"].(string)
	rec := map[string]any{"host": host, "port": port, "tls": useTLS, "protocol": protocol, "user": user, "auth": auth}
	h.mu.Lock()
	open := len(h.conns)
	accepted := slices.Clone(h.accepted)
	h.mu.Unlock()
	var opened handle
	var err error
	switch protocol {
	case "":
		opened, err = h.dialRaw(ctx, host, port, useTLS)
	case ProtocolSSH:
		opened, err = h.dialSSH(ctx, accepted, host, port, user, auth)
	default:
		err = fmt.Errorf("dial: protocol %q is ssh or empty", protocol)
	}
	if err != nil {
		return result{req: rec}, err
	}
	if open >= h.limits.MaxConns {
		_ = opened.close()
		return result{req: rec}, fmt.Errorf("dial: %d connections are open, the cap is %d: %w", open, h.limits.MaxConns, ErrOverCap)
	}
	h.mu.Lock()
	h.nextID++
	id := h.nextID
	h.conns[id] = opened
	h.mu.Unlock()
	return result{value: id, req: rec, resp: map[string]any{"conn": id}}, nil
}

func (h *HostFunctions) dialRaw(ctx context.Context, host string, port int, useTLS bool) (handle, error) {
	if h.b.Dial == nil {
		return handle{}, fmt.Errorf("dial: %w", ErrUnavailable)
	}
	if !slices.ContainsFunc(h.m.Grants.Dial, func(d DialTarget) bool { return d.Protocol == "" && d.Host == host && d.Port == port }) {
		return handle{}, fmt.Errorf("dial %s:%d: %w", host, port, ErrNotGranted)
	}
	c, err := h.b.Dial.Dial(ctx, host, port, useTLS)
	if err != nil {
		return handle{}, fmt.Errorf("dial %s:%d: %w", host, port, err)
	}
	return handle{raw: c}, nil
}

// dialSSH has core run the handshake: it checks the pinned host key the
// operator accepted and authenticates with the granted secret, so the script
// gets a session and never the key.
func (h *HostFunctions) dialSSH(ctx context.Context, accepted []DialTarget, host string, port int, user, auth string) (handle, error) {
	if h.b.SSH == nil {
		return handle{}, fmt.Errorf("dial: ssh: %w", ErrUnavailable)
	}
	i := slices.IndexFunc(accepted, func(d DialTarget) bool { return d.Host == host && d.Port == port })
	if i < 0 {
		return handle{}, fmt.Errorf("dial ssh %s:%d: %w", host, port, ErrNotGranted)
	}
	if user == "" || auth == "" {
		return handle{}, errors.New("dial: ssh needs a user and an auth secret")
	}
	key, err := h.read(ctx, auth)
	if err != nil {
		return handle{}, err
	}
	sess, err := h.b.SSH.DialSSH(ctx, host, port, user, accepted[i].HostKey, key)
	if err != nil {
		return handle{}, fmt.Errorf("dial ssh %s:%d: %w", host, port, err)
	}
	return handle{ssh: sess}, nil
}

func (h *HostFunctions) conn(args []any) (int, handle, error) {
	if len(args) < 1 {
		return 0, handle{}, errors.New("conn: a handle is required")
	}
	id, _ := toInt(args[0])
	h.mu.Lock()
	c, ok := h.conns[id]
	h.mu.Unlock()
	if !ok {
		return id, handle{}, fmt.Errorf("conn %d is not open: %w", id, ErrNotGranted)
	}
	return id, c, nil
}

func (h *HostFunctions) connRead(_ context.Context, args []any) (result, error) {
	id, c, err := h.conn(args)
	if err != nil {
		return result{}, err
	}
	n := h.limits.DialRead
	if len(args) > 1 {
		if want, ok := toInt(args[1]); ok && want > 0 && want < n {
			n = want
		}
	}
	if c.raw == nil {
		return result{req: map[string]any{"conn": id}}, errors.New("conn.read: an ssh session takes conn.exec")
	}
	buf := make([]byte, n)
	got, err := c.raw.Read(buf)
	if err != nil && !errors.Is(err, io.EOF) {
		return result{req: map[string]any{"conn": id}}, err
	}
	data := base64.StdEncoding.EncodeToString(buf[:got])
	return result{value: map[string]any{"data": data, "eof": errors.Is(err, io.EOF)}, req: map[string]any{"conn": id, "max": n}, resp: map[string]any{"bytes": got}}, nil
}

func (h *HostFunctions) connWrite(_ context.Context, args []any) (result, error) {
	id, c, err := h.conn(args)
	if err != nil {
		return result{}, err
	}
	encoded := ""
	if len(args) > 1 {
		encoded, _ = args[1].(string)
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return result{req: map[string]any{"conn": id}}, errors.New("conn.write: data is base64")
	}
	if len(data) > h.limits.DialWrite {
		return result{req: map[string]any{"conn": id}}, fmt.Errorf("conn.write: %d bytes, the cap is %d: %w", len(data), h.limits.DialWrite, ErrOverCap)
	}
	if c.raw == nil {
		return result{req: map[string]any{"conn": id}}, errors.New("conn.write: an ssh session takes conn.exec")
	}
	n, err := c.raw.Write(data)
	return result{value: n, req: map[string]any{"conn": id, "bytes": len(data)}}, err
}

func (h *HostFunctions) connClose(_ context.Context, args []any) (result, error) {
	id, c, err := h.conn(args)
	if err != nil {
		return result{}, err
	}
	h.mu.Lock()
	delete(h.conns, id)
	h.mu.Unlock()
	return result{req: map[string]any{"conn": id}}, c.close()
}

// connExec runs one command on an ssh session under the call's deadline and
// the output cap. Each command is recorded.
func (h *HostFunctions) connExec(ctx context.Context, args []any) (result, error) {
	id, c, err := h.conn(args)
	if err != nil {
		return result{}, err
	}
	command := ""
	if len(args) > 1 {
		command, _ = args[1].(string)
	}
	rec := map[string]any{"conn": id, "command": command}
	if c.ssh == nil {
		return result{req: rec}, errors.New("conn.exec: only an ssh session runs commands")
	}
	if command == "" || len(command) > h.limits.DialWrite {
		return result{req: rec}, fmt.Errorf("conn.exec: a command of 1 to %d bytes is required: %w", h.limits.DialWrite, ErrOverCap)
	}
	out, err := c.ssh.Exec(ctx, command, h.limits.DialRead)
	if err != nil {
		return result{req: rec}, fmt.Errorf("conn.exec: %w", err)
	}
	if len(out.Stdout) > h.limits.DialRead || len(out.Stderr) > h.limits.DialRead {
		return result{req: rec}, fmt.Errorf("conn.exec: output is over %d bytes: %w", h.limits.DialRead, ErrOverCap)
	}
	res := map[string]any{"stdout": out.Stdout, "stderr": out.Stderr, "exit": out.Exit}
	return result{value: res, req: rec, resp: res}, nil
}

// read returns the value of a granted secret reference and remembers it so no
// record carries it.
func (h *HostFunctions) read(ctx context.Context, ref string) ([]byte, error) {
	if h.b.Secrets == nil {
		return nil, fmt.Errorf("secret: %w", ErrUnavailable)
	}
	if !slices.Contains(h.m.Grants.Secrets, ref) {
		return nil, fmt.Errorf("secret %q: %w", ref, ErrNotGranted)
	}
	v, err := h.b.Secrets.Secret(ctx, ref)
	if err != nil {
		return nil, fmt.Errorf("secret %q: %w", ref, err)
	}
	h.remember(v)
	for _, frag := range bitwardenTokenFragments(v) {
		h.remember(frag)
	}
	return v, nil
}

func (h *HostFunctions) secret(ctx context.Context, args []any) (result, error) {
	ref := stringArg(args, 0)
	v, err := h.read(ctx, ref)
	if err != nil {
		return result{req: map[string]any{"ref": ref}}, err
	}
	return result{value: string(v), req: map[string]any{"ref": ref}}, nil
}

var stateKeyRE = identRE

func (h *HostFunctions) stateGet(ctx context.Context, args []any) (result, error) {
	key := stringArg(args, 0)
	if h.b.State == nil {
		return result{}, fmt.Errorf("state.get: %w", ErrUnavailable)
	}
	if !stateKeyRE.MatchString(key) {
		return result{req: map[string]any{"key": key}}, fmt.Errorf("state.get: key %q must be a lowercase identifier", key)
	}
	v, found, err := h.b.State.Get(ctx, key)
	if err != nil {
		return result{req: map[string]any{"key": key}}, fmt.Errorf("state.get: %w", err)
	}
	if !found {
		return result{value: nil, req: map[string]any{"key": key}}, nil
	}
	var parsed any
	if err := json.Unmarshal(v, &parsed); err != nil {
		return result{req: map[string]any{"key": key}}, fmt.Errorf("state.get: stored value: %w", err)
	}
	return result{value: parsed, req: map[string]any{"key": key}, resp: jsontext.Value(v)}, nil
}

func (h *HostFunctions) statePut(ctx context.Context, args []any) (result, error) {
	key := stringArg(args, 0)
	if h.b.State == nil {
		return result{}, fmt.Errorf("state.put: %w", ErrUnavailable)
	}
	if !stateKeyRE.MatchString(key) {
		return result{req: map[string]any{"key": key}}, fmt.Errorf("state.put: key %q must be a lowercase identifier", key)
	}
	if len(args) < 2 {
		return result{}, errors.New("state.put: a value is required")
	}
	raw, err := json.Marshal(args[1])
	if err != nil {
		return result{req: map[string]any{"key": key}}, fmt.Errorf("state.put: %w", err)
	}
	if len(raw) > h.limits.StateValue {
		return result{req: map[string]any{"key": key}}, fmt.Errorf("state.put: value is %d bytes, the cap is %d: %w", len(raw), h.limits.StateValue, ErrOverCap)
	}
	if err := h.b.State.Put(ctx, key, raw); err != nil {
		return result{req: map[string]any{"key": key}}, fmt.Errorf("state.put: %w", err)
	}
	return result{req: map[string]any{"key": key, "value": jsontext.Value(raw)}}, nil
}

func (h *HostFunctions) schedule(ctx context.Context, args []any) (result, error) {
	if h.b.Schedule == nil {
		return result{}, fmt.Errorf("schedule: %w", ErrUnavailable)
	}
	every := stringArg(args, 0)
	d, err := time.ParseDuration(every)
	if err != nil {
		return result{req: map[string]any{"every": every}}, fmt.Errorf("schedule: %q is not a duration such as 5m", every)
	}
	if d < h.limits.MinSchedule {
		return result{req: map[string]any{"every": every}}, fmt.Errorf("schedule: %s is under the minimum %s: %w", d, h.limits.MinSchedule, ErrOverCap)
	}
	if !h.m.Capabilities.Tick {
		return result{req: map[string]any{"every": every}}, fmt.Errorf("schedule: the manifest declares no tick: %w", ErrNotGranted)
	}
	return result{req: map[string]any{"every": every}}, h.b.Schedule.Every(ctx, d)
}

func (h *HostFunctions) emit(ctx context.Context, args []any) (result, error) {
	if h.b.Emit == nil {
		return result{}, fmt.Errorf("emit: %w", ErrUnavailable)
	}
	in, err := objectArg(args, "emit")
	if err != nil {
		return result{}, err
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return result{req: in}, fmt.Errorf("emit: %w", err)
	}
	if len(raw) > h.limits.EmitPayload {
		return result{req: map[string]any{"type": in["type"]}}, fmt.Errorf("emit: payload is %d bytes, the cap is %d: %w", len(raw), h.limits.EmitPayload, ErrOverCap)
	}
	var e Event
	if err := json.Unmarshal(raw, &e, json.RejectUnknownMembers(true)); err != nil {
		return result{req: in}, fmt.Errorf("emit: %w", err)
	}
	p := &Package{manifest: h.m}
	if _, err := p.checkEvents([]Event{e}); err != nil {
		if errors.Is(err, ErrUndeclared) {
			err = fmt.Errorf("%w: %w", ErrNotGranted, err)
		}
		return result{req: in}, fmt.Errorf("emit: %w", err)
	}
	return result{req: in}, h.b.Emit.Emit(ctx, e)
}

func (h *HostFunctions) model(ctx context.Context, args []any) (result, error) {
	if h.b.Model == nil {
		return result{}, fmt.Errorf("model: %w", ErrUnavailable)
	}
	in, err := objectArg(args, "model")
	if err != nil {
		return result{}, err
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return result{req: in}, fmt.Errorf("model: %w", err)
	}
	if len(raw) > h.limits.ModelRequest {
		return result{}, fmt.Errorf("model: request is %d bytes, the cap is %d: %w", len(raw), h.limits.ModelRequest, ErrOverCap)
	}
	out, err := h.b.Model.Complete(ctx, raw)
	if err != nil {
		return result{req: in}, fmt.Errorf("model: %w", err)
	}
	var v any
	if err := json.Unmarshal(out, &v); err != nil {
		return result{req: in}, fmt.Errorf("model: %w: %w", ErrBadOutput, err)
	}
	return result{value: v, req: in, resp: v}, nil
}

// asset reads a file shipped in the package. fs.ValidPath refuses an absolute
// path and any "..", so a package can't read outside its own files.
func (h *HostFunctions) asset(_ context.Context, args []any) (result, error) {
	path := stringArg(args, 0)
	if h.b.Assets == nil {
		return result{}, fmt.Errorf("asset: %w", ErrUnavailable)
	}
	if !fs.ValidPath(path) {
		return result{req: map[string]any{"path": path}}, fmt.Errorf("asset %q: %w", path, ErrNotGranted)
	}
	f, err := h.b.Assets.Open(path)
	if err != nil {
		return result{req: map[string]any{"path": path}}, fmt.Errorf("asset %q: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, int64(h.limits.Asset)+1))
	if err != nil {
		return result{req: map[string]any{"path": path}}, fmt.Errorf("asset %q: %w", path, err)
	}
	if len(data) > h.limits.Asset {
		return result{req: map[string]any{"path": path}}, fmt.Errorf("asset %q is over %d bytes: %w", path, h.limits.Asset, ErrOverCap)
	}
	return result{value: string(data), req: map[string]any{"path": path}, resp: map[string]any{"bytes": len(data)}}, nil
}

// hmac returns the hex HMAC-SHA256 of data under a granted key, so the key
// never enters the script.
func (h *HostFunctions) hmac(ctx context.Context, args []any) (result, error) {
	ref, data := stringArg(args, 0), stringArg(args, 1)
	req := map[string]any{"key": ref, "bytes": len(data)}
	key, err := h.read(ctx, ref)
	if err != nil {
		return result{req: req}, err
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(data))
	return result{value: hex.EncodeToString(mac.Sum(nil)), req: req}, nil
}

// sign returns the base64 Ed25519 signature of data under a granted key: the
// base64 of a 32-byte seed or a 64-byte private key.
func (h *HostFunctions) sign(ctx context.Context, args []any) (result, error) {
	ref, data := stringArg(args, 0), stringArg(args, 1)
	req := map[string]any{"key": ref, "bytes": len(data)}
	raw, err := h.read(ctx, ref)
	if err != nil {
		return result{req: req}, err
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil {
		return result{req: req}, fmt.Errorf("crypto.sign: key %q is not base64", ref)
	}
	var priv ed25519.PrivateKey
	switch len(key) {
	case ed25519.SeedSize:
		priv = ed25519.NewKeyFromSeed(key)
	case ed25519.PrivateKeySize:
		priv = ed25519.PrivateKey(key)
	default:
		return result{req: req}, fmt.Errorf("crypto.sign: key %q is not an Ed25519 seed or private key", ref)
	}
	h.remember(key)
	return result{value: base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(data))), req: req}, nil
}

// decrypt opens age ciphertext (armored or base64) or Bitwarden EncString type
// 2 ciphertext with a key from a granted credential slot. When an optional
// third argument (envelope) is given, the slot's Bitwarden access token opens
// the envelope to obtain the organization symmetric key inside the host and
// uses it to decrypt text. Plaintext is remembered as secret.
func (h *HostFunctions) decrypt(ctx context.Context, args []any) (result, error) {
	ref, text, envelope := stringArg(args, 0), stringArg(args, 1), stringArg(args, 2)
	req := map[string]any{"key": ref, "bytes": len(text)}
	raw, err := h.read(ctx, ref)
	if err != nil {
		return result{req: req}, err
	}
	if envelope != "" || strings.HasPrefix(strings.TrimSpace(text), "2.") {
		return h.decryptEncString(raw, text, envelope, req)
	}
	return h.decryptAge(raw, ref, text, req)
}

func (h *HostFunctions) decryptEncString(raw []byte, text, envelope string, req map[string]any) (result, error) {
	key, secrets, err := deriveBitwardenAccessTokenKey(raw)
	if err != nil {
		return result{req: req}, fmt.Errorf("crypto.decrypt: %w", err)
	}
	for _, s := range secrets {
		h.remember(s)
	}
	if envelope != "" {
		orgKey, err := decryptBitwardenEnvelopeKey(key, envelope, h.limits.StateValue)
		if err != nil {
			return result{req: req}, fmt.Errorf("crypto.decrypt: %w", err)
		}
		h.remember(orgKey)
		key = orgKey
	}
	out, err := decryptEncString(key, text, h.limits.StateValue)
	if err != nil {
		return result{req: req}, fmt.Errorf("crypto.decrypt: %w", err)
	}
	h.remember(out)
	return result{value: string(out), req: req}, nil
}

func (h *HostFunctions) decryptAge(raw []byte, ref, text string, req map[string]any) (result, error) {
	ids, err := age.ParseIdentities(bytes.NewReader(raw))
	if err != nil {
		return result{req: req}, fmt.Errorf("crypto.decrypt: key %q is not an age identity", ref)
	}
	var in io.Reader = strings.NewReader(text)
	if strings.HasPrefix(strings.TrimSpace(text), "-----BEGIN AGE") {
		in = armor.NewReader(in)
	} else if bin, err := base64.StdEncoding.DecodeString(text); err == nil {
		in = bytes.NewReader(bin)
	}
	r, err := age.Decrypt(in, ids...)
	if err != nil {
		return result{req: req}, fmt.Errorf("crypto.decrypt: %w", err)
	}
	out, err := io.ReadAll(io.LimitReader(r, int64(h.limits.StateValue)+1))
	if err != nil {
		return result{req: req}, fmt.Errorf("crypto.decrypt: %w", err)
	}
	if len(out) > h.limits.StateValue {
		return result{req: req}, fmt.Errorf("crypto.decrypt: plaintext is over %d bytes: %w", h.limits.StateValue, ErrOverCap)
	}
	h.remember(out)
	return result{value: string(out), req: req}, nil
}

func (h *HostFunctions) log(ctx context.Context, args []any) (result, error) {
	level, msg := stringArg(args, 0), stringArg(args, 1)
	var l slog.Level
	if err := l.UnmarshalText([]byte(level)); err != nil {
		return result{}, fmt.Errorf("log: level %q is debug, info, warn or error", level)
	}
	if len(msg) > h.limits.LogMessage {
		msg = msg[:h.limits.LogMessage]
	}
	msg = h.scrubText(msg)
	if h.b.Log != nil {
		h.b.Log.Log(ctx, l, msg, "package", h.m.Name)
	}
	return result{req: map[string]any{"level": level, "message": msg}}, nil
}

// setting returns one of the installation's non-secret setting values.
func (h *HostFunctions) setting(_ context.Context, args []any) (result, error) {
	key := stringArg(args, 0)
	h.mu.Lock()
	v, ok := h.settings[key]
	h.mu.Unlock()
	if !ok {
		return result{req: map[string]any{"key": key}}, nil
	}
	return result{value: v, req: map[string]any{"key": key}, resp: v}, nil
}

// now is the host's clock, recorded so a replay reads the same time.
func (h *HostFunctions) now(context.Context, []any) (result, error) {
	t := h.b.Now().UTC().Format(time.RFC3339Nano)
	return result{value: t, resp: t}, nil
}

func objectArg(args []any, fn string) (map[string]any, error) {
	if len(args) < 1 {
		return nil, fmt.Errorf("%s: a request object is required", fn)
	}
	o, ok := args[0].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s: the request is an object", fn)
	}
	return o, nil
}

func stringArg(args []any, i int) string {
	if i < len(args) {
		s, _ := args[i].(string)
		return s
	}
	return ""
}

var sensitiveHeader = regexp.MustCompile(`(?i)authorization|cookie|token|key|secret`)

// redactHeaders hides the value of a header that carries a credential, so a
// record never holds one the package got from somewhere core didn't see.
func redactHeaders(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		if sensitiveHeader.MatchString(k) {
			v = "[redacted]"
		}
		out[k] = v
	}
	return out
}

func stringOr(v any, def string) string {
	if s, ok := v.(string); ok && s != "" {
		return s
	}
	return def
}

func stringMap(v any) map[string]string {
	in, _ := v.(map[string]any)
	out := make(map[string]string, len(in))
	for k, val := range in {
		if s, ok := val.(string); ok {
			out[k] = s
		}
	}
	return out
}

func toInt(v any) (int, bool) {
	switch n := v.(type) {
	case int64:
		return int(n), true
	case int:
		return n, true
	case float64:
		return int(n), n == float64(int(n))
	}
	return 0, false
}
