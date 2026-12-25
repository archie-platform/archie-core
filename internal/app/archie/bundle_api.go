package archie

import (
	"bytes"
	"cmp"
	"context"
	json "encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/jmoiron/sqlx"
	"gopkg.in/yaml.v3"

	"github.com/archie-platform/archie-core/internal/platform/buildinfo"
	"github.com/archie-platform/archie-core/internal/platform/httpapi"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/governance"
)

// UpdateSetExportReply is the JSON response returned by GET /api/update-sets/export.
type UpdateSetExportReply struct {
	SchemaVersion string    `json:"schema_version"`
	ExportedAt    time.Time `json:"exported_at"`
	Digest        string    `json:"digest"`
	UpdateSetYAML string    `json:"update_set_yaml" doc:"Portable update set YAML"`
	// BundleYAML is a deprecated alias for UpdateSetYAML, kept for one release.
	BundleYAML string `json:"bundle_yaml,omitempty" deprecated:"true" doc:"Deprecated alias for update_set_yaml"`
}

// UpdateSetDiffReply is the JSON response returned by POST /api/update-sets/diff.
type UpdateSetDiffReply struct {
	Digest    string        `json:"digest"`
	Empty     bool          `json:"empty"`
	Formatted string        `json:"formatted"`
	Diff      UpdateSetDiff `json:"diff"`
}

// UpdateSetApplyReply is the JSON response returned by POST /api/update-sets/apply.
type UpdateSetApplyReply struct {
	Digest    string        `json:"digest"`
	DryRun    bool          `json:"dry_run"`
	Applied   bool          `json:"applied"`
	Empty     bool          `json:"empty"`
	Formatted string        `json:"formatted"`
	Diff      UpdateSetDiff `json:"diff"`
	// RestartError reports extensions that didn't restart on a version the
	// apply recorded. The apply itself committed.
	RestartError string `json:"restart_error,omitzero"`
}

// Deprecated reply aliases kept while callers migrate from bundle to update set names.
type (
	BundleExportReply = UpdateSetExportReply
	BundleDiffReply   = UpdateSetDiffReply
	BundleApplyReply  = UpdateSetApplyReply
)

type bundleStore interface {
	ReadBundle(ctx context.Context) (Bundle, error)
	ApplyBundle(ctx context.Context, desired Bundle, stage string, dryRun bool) (BundleDiff, error)
}

type pgBundleStore struct {
	db  *sqlx.DB
	log *slog.Logger
}

func (s pgBundleStore) ReadBundle(ctx context.Context) (Bundle, error) {
	return readBundle(ctx, s.db)
}

func (s pgBundleStore) ApplyBundle(ctx context.Context, desired Bundle, stage string, dryRun bool) (BundleDiff, error) {
	return applyBundleDB(ctx, s.db, s.log, desired, stage, dryRun)
}

// policyGuard refuses a change to the access policies a bundle carries. A
// promotion is a policy change like any other, so the caller needs security
// administration activated for its session.
type policyGuard func(context.Context) error

// defaultPromoter restarts the installations that follow a package on the
// version the package now runs by default, and puts them back if one fails.
type defaultPromoter interface {
	PromoteDefaults(ctx context.Context, names []string) error
}

type bundleAPI struct {
	store    bundleStore
	promoter defaultPromoter
	guard    policyGuard
	log      *slog.Logger
}

// RegisterBundleAPI registers Cedar-gated promotion bundle endpoints on api.
// When db is nil (as during OpenAPI generation), routes are registered without
// a backing store. conns restarts the extensions whose default version an apply
// moved, which only the serving process can do.
func RegisterBundleAPI(api huma.API, db *sqlx.DB, conns *connectors.Module, log *slog.Logger, guard policyGuard) {
	var st bundleStore
	var promoter defaultPromoter
	if db != nil {
		st = pgBundleStore{db: db, log: log}
		if conns != nil {
			promoter = conns
		}
	}
	registerBundleRoutes(api, st, promoter, log, guard)
}

func registerBundleRoutes(api huma.API, store bundleStore, promoter defaultPromoter, log *slog.Logger, guard policyGuard) {
	a := &bundleAPI{store: store, promoter: promoter, guard: guard, log: log}
	tags := []string{"Update sets"}
	readExport := httpapi.Authorized(governance.ActionRead, governance.KindSettings).Sensitive()
	readDiff := httpapi.Authorized(governance.ActionRead, governance.KindSettings)
	writeApply := httpapi.Authorized(governance.ActionManagePolicies, governance.KindSettings)

	httpapi.Register(api, readExport, huma.Operation{
		OperationID: "export-update-set", Method: http.MethodGet, Path: "/api/update-sets/export",
		Summary: "Export a deterministic update set", Tags: tags,
	}, a.export)
	httpapi.Register(api, readDiff, huma.Operation{
		OperationID: "diff-update-set", Method: http.MethodPost, Path: "/api/update-sets/diff",
		Summary: "Diff an update set against the active stage", Tags: tags,
	}, a.diff)
	httpapi.Register(api, writeApply, huma.Operation{
		OperationID: "apply-update-set", Method: http.MethodPost, Path: "/api/update-sets/apply",
		Summary: "Apply an update set atomically", Tags: tags,
	}, a.apply)

	// Deprecated aliases kept for one release.
	httpapi.Register(api, readExport, huma.Operation{
		OperationID: "export-bundle", Method: http.MethodGet, Path: "/api/bundles/export",
		Summary: "Export a deterministic update set (deprecated; use GET /api/update-sets/export)", Tags: tags, Deprecated: true,
	}, a.export)
	httpapi.Register(api, readDiff, huma.Operation{
		OperationID: "diff-bundle", Method: http.MethodPost, Path: "/api/bundles/diff",
		Summary: "Diff an update set against the active stage (deprecated; use POST /api/update-sets/diff)", Tags: tags, Deprecated: true,
	}, a.diff)
	httpapi.Register(api, writeApply, huma.Operation{
		OperationID: "apply-bundle", Method: http.MethodPost, Path: "/api/bundles/apply",
		Summary: "Apply an update set atomically (deprecated; use POST /api/update-sets/apply)", Tags: tags, Deprecated: true,
	}, a.apply)
}

type updateSetDiffInput struct {
	Body struct {
		UpdateSetYAML string `json:"update_set_yaml,omitempty" doc:"Portable update set YAML"`
		BundleYAML    string `json:"bundle_yaml,omitempty" deprecated:"true" doc:"Deprecated alias for update_set_yaml"`
	}
}

type updateSetApplyInput struct {
	Body struct {
		UpdateSetYAML string `json:"update_set_yaml,omitempty" doc:"Portable update set YAML"`
		BundleYAML    string `json:"bundle_yaml,omitempty" deprecated:"true" doc:"Deprecated alias for update_set_yaml"`
		BindingsYAML  string `json:"bindings_yaml,omitempty" doc:"Optional stage-local bindings YAML"`
		DryRun        bool   `json:"dry_run,omitempty" doc:"Validate and compute diff without mutating state"`
		ExpectDigest  string `json:"expect_digest,omitempty" doc:"Expected canonical update set SHA-256 digest"`
	}
}

func resolveUpdateSetYAML(updateSetYAML, bundleYAML string) (string, error) {
	switch {
	case updateSetYAML != "" && bundleYAML != "" && updateSetYAML != bundleYAML:
		return "", errors.New("specify either update_set_yaml or bundle_yaml, not conflicting values")
	case updateSetYAML != "":
		return updateSetYAML, nil
	case bundleYAML != "":
		return bundleYAML, nil
	default:
		return "", errors.New("update_set_yaml is required")
	}
}

func (a *bundleAPI) export(ctx context.Context, _ *struct{}) (*httpapi.Reply[UpdateSetExportReply], error) {
	if a.store == nil {
		return nil, huma.Error503ServiceUnavailable("update set store unavailable")
	}
	b, err := a.store.ReadBundle(ctx)
	if err != nil {
		a.log.ErrorContext(ctx, "export update set", "error", err)
		return nil, huma.Error500InternalServerError("couldn't export update set")
	}
	b.ExportedAt = time.Now().UTC()
	canon := b.Canonical()
	digest, err := canon.Digest()
	if err != nil {
		return nil, huma.Error500InternalServerError("couldn't digest update set")
	}
	raw, err := yaml.Marshal(canon)
	if err != nil {
		return nil, huma.Error500InternalServerError("couldn't encode update set")
	}
	body := string(raw)
	return httpapi.OK(UpdateSetExportReply{
		SchemaVersion: canon.SchemaVersion,
		ExportedAt:    canon.ExportedAt,
		Digest:        digest,
		UpdateSetYAML: body,
		BundleYAML:    body,
	}), nil
}

func (a *bundleAPI) diff(ctx context.Context, in *updateSetDiffInput) (*httpapi.Reply[UpdateSetDiffReply], error) {
	if a.store == nil {
		return nil, huma.Error503ServiceUnavailable("update set store unavailable")
	}
	rawYAML, err := resolveUpdateSetYAML(in.Body.UpdateSetYAML, in.Body.BundleYAML)
	if err != nil {
		return nil, huma.Error400BadRequest(err.Error())
	}
	desired, err := ParseBundle(ctx, []byte(rawYAML))
	if err != nil {
		return nil, huma.Error400BadRequest(err.Error())
	}
	digest, err := desired.Digest()
	if err != nil {
		return nil, huma.Error400BadRequest(err.Error())
	}
	current, err := a.store.ReadBundle(ctx)
	if err != nil {
		a.log.ErrorContext(ctx, "diff update set read", "error", err)
		return nil, huma.Error500InternalServerError("couldn't read current update set state")
	}
	d := DiffBundle(current, desired)
	return httpapi.OK(UpdateSetDiffReply{
		Digest:    digest,
		Empty:     d.Empty(),
		Formatted: d.Format(),
		Diff:      d,
	}), nil
}

func (a *bundleAPI) apply(ctx context.Context, in *updateSetApplyInput) (*httpapi.Reply[UpdateSetApplyReply], error) {
	if a.store == nil {
		return nil, huma.Error503ServiceUnavailable("update set store unavailable")
	}
	if a.guard != nil {
		if err := a.guard(ctx); err != nil {
			return nil, err
		}
	}
	rawYAML, err := resolveUpdateSetYAML(in.Body.UpdateSetYAML, in.Body.BundleYAML)
	if err != nil {
		return nil, huma.Error400BadRequest(err.Error())
	}
	desired, stage, err := validateApplyInput(ctx, rawYAML, in.Body.BindingsYAML)
	if err != nil {
		return nil, huma.Error400BadRequest(err.Error())
	}
	if err := verifyBundleDigest(desired, in.Body.ExpectDigest); err != nil {
		return nil, huma.Error409Conflict(err.Error())
	}
	digest, err := desired.Digest()
	if err != nil {
		return nil, huma.Error400BadRequest(err.Error())
	}
	d, err := a.store.ApplyBundle(ctx, desired, stage, in.Body.DryRun)
	if err != nil {
		switch {
		case errors.Is(err, governance.ErrPolicyLockout):
			return nil, huma.Error409Conflict(err.Error())
		case errors.Is(err, errExtensionsRefused):
			return nil, huma.Error422UnprocessableEntity(err.Error())
		}
		a.log.ErrorContext(ctx, "apply update set", "error", err)
		return nil, huma.Error500InternalServerError("couldn't apply update set")
	}
	reply := UpdateSetApplyReply{
		Digest:    digest,
		DryRun:    in.Body.DryRun,
		Applied:   !in.Body.DryRun && !d.Empty(),
		Empty:     d.Empty(),
		Formatted: d.Format(),
		Diff:      d,
	}
	if reply.Applied {
		reply.RestartError = a.restartExtensions(ctx, movedPackages(d))
	}
	return httpapi.OK(reply), nil
}

// restartExtensions points the running extensions at the versions the apply just
// committed. The apply succeeded whatever happens here, so a failure is logged
// and reported rather than undone.
func (a *bundleAPI) restartExtensions(ctx context.Context, names []string) string {
	if len(names) == 0 || a.promoter == nil {
		return ""
	}
	// The apply already committed: a caller hanging up must not leave half the
	// extensions on their old version.
	if err := a.promoter.PromoteDefaults(context.WithoutCancel(ctx), names); err != nil {
		a.log.ErrorContext(ctx, "restart extensions on the version the update set recorded", "error", err)
		return err.Error()
	}
	return ""
}

func validateApplyInput(ctx context.Context, bundleYAML, bindingsYAML string) (Bundle, string, error) {
	desired, err := ParseBundle(ctx, []byte(bundleYAML))
	if err != nil {
		return Bundle{}, "", err
	}
	if strings.TrimSpace(bindingsYAML) == "" {
		return desired, "", nil
	}
	bindings, err := ParseBindings([]byte(bindingsYAML))
	if err != nil {
		return Bundle{}, "", err
	}
	if err := ValidateBundleBindings(ctx, desired, bindings); err != nil {
		return Bundle{}, "", err
	}
	return desired, bindings.Stage, nil
}

// BundleClient calls Archie's HTTPS control-plane bundle endpoints using a
// bearer token, for CI runners without direct Postgres access.
type BundleClient struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
}

// LoadBundleClient resolves API transport credentials from ARCHIE_URL and
// ARCHIE_TOKEN / ARCHIE_TOKEN_FILE. ok is false when baseURL is unset.
func LoadBundleClient(baseURLOverride string) (BundleClient, bool, error) {
	baseURL := strings.TrimSpace(baseURLOverride)
	if baseURL == "" {
		baseURL = strings.TrimSpace(os.Getenv("ARCHIE_URL"))
	}
	if baseURL == "" {
		return BundleClient{}, false, nil
	}
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return BundleClient{}, false, fmt.Errorf("invalid ARCHIE_URL %q", baseURL)
	}
	token, hasToken, err := envOrFile("ARCHIE_TOKEN", "ARCHIE_TOKEN_FILE")
	if err != nil {
		return BundleClient{}, false, err
	}
	if !hasToken {
		return BundleClient{}, false, errors.New("ARCHIE_TOKEN or ARCHIE_TOKEN_FILE is required when ARCHIE_URL is set")
	}
	return BundleClient{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Token:   token,
		HTTP:    &http.Client{Timeout: 30 * time.Second},
	}, true, nil
}

// Export fetches the stage's update set YAML from GET /api/update-sets/export.
func (c BundleClient) Export(ctx context.Context) (UpdateSetExportReply, error) {
	var out UpdateSetExportReply
	if err := c.doJSON(ctx, http.MethodGet, "/api/update-sets/export", nil, &out); err != nil {
		return UpdateSetExportReply{}, err
	}
	return out, nil
}

// Diff posts updateSetYAML to POST /api/update-sets/diff.
func (c BundleClient) Diff(ctx context.Context, updateSetYAML string) (UpdateSetDiffReply, error) {
	reqBody := map[string]any{"update_set_yaml": updateSetYAML}
	var out UpdateSetDiffReply
	if err := c.doJSON(ctx, http.MethodPost, "/api/update-sets/diff", reqBody, &out); err != nil {
		return UpdateSetDiffReply{}, err
	}
	return out, nil
}

// Apply posts an update set apply request to POST /api/update-sets/apply.
func (c BundleClient) Apply(ctx context.Context, updateSetYAML, bindingsYAML, expectDigest string, dryRun bool) (UpdateSetApplyReply, error) {
	reqBody := map[string]any{
		"update_set_yaml": updateSetYAML,
		"bindings_yaml":   bindingsYAML,
		"dry_run":         dryRun,
		"expect_digest":   expectDigest,
	}
	var out UpdateSetApplyReply
	if err := c.doJSON(ctx, http.MethodPost, "/api/update-sets/apply", reqBody, &out); err != nil {
		return UpdateSetApplyReply{}, err
	}
	return out, nil
}

func (c BundleClient) doJSON(ctx context.Context, method, path string, in, out any) error {
	var bodyReader io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, bodyReader)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := c.HTTP
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := client.Do(req) //nolint:gosec // operator-configured ARCHIE_URL endpoint
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("read %s %s response: %w", method, path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("%s %s: HTTP %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}
	if err := json.Unmarshal(respBytes, out); err != nil {
		return fmt.Errorf("decode %s %s response: %w", method, path, err)
	}
	return nil
}

// RunBundleCLI executes `archie bundle <subcommand>` (`export`, `validate`,
// `diff`, `apply`) supporting both direct DB mode and ARCHIE_URL API mode.
// It returns an exit code (0 = success/no-changes, 2 = drift/changes with
// --detailed-exitcode, 1 = error) alongside any error.
func RunBundleCLI(ctx context.Context, configPath string, args []string, stdout io.Writer) (int, error) {
	if stdout == nil {
		stdout = os.Stdout
	}
	if len(args) == 0 {
		return 1, errors.New("usage: archie bundle <export|validate|diff|apply> [flags]")
	}
	switch args[0] {
	case "export":
		return runBundleExportCLI(ctx, configPath, args[1:], stdout)
	case "validate":
		return runBundleValidateCLI(ctx, args[1:], stdout)
	case "diff":
		return runBundleDiffCLI(ctx, configPath, args[1:], stdout)
	case "apply":
		return runBundleApplyCLI(ctx, configPath, args[1:], stdout)
	default:
		return 1, fmt.Errorf("unknown bundle subcommand %q", args[0])
	}
}

func runBundleExportCLI(ctx context.Context, configPath string, args []string, stdout io.Writer) (int, error) {
	fs := flag.NewFlagSet("bundle export", flag.ContinueOnError)
	outPath := fs.String("out", "", "output file path (stdout when omitted or -)")
	apiURL := fs.String("url", "", "control-plane base URL (overrides ARCHIE_URL)")
	if err := fs.Parse(args); err != nil {
		return 1, err
	}
	client, useAPI, err := LoadBundleClient(*apiURL)
	if err != nil {
		return 1, err
	}
	if !useAPI {
		if err := ExportBundle(ctx, configPath, *outPath); err != nil {
			return 1, err
		}
		return 0, nil
	}
	reply, err := client.Export(ctx)
	if err != nil {
		return 1, err
	}
	exportedYAML := cmp.Or(reply.UpdateSetYAML, reply.BundleYAML)
	if *outPath == "" || *outPath == "-" {
		_, err := io.WriteString(stdout, exportedYAML)
		if err != nil {
			return 1, err
		}
		return 0, nil
	}
	if err := writeFileAtomic(*outPath, []byte(exportedYAML)); err != nil {
		return 1, err
	}
	return 0, nil
}

func runBundleValidateCLI(ctx context.Context, args []string, stdout io.Writer) (int, error) {
	fs := flag.NewFlagSet("bundle validate", flag.ContinueOnError)
	bundlePath := fs.String("bundle", "", "path to bundle YAML")
	bindingsPath := fs.String("bindings", "", "optional path to stage bindings YAML")
	format := fs.String("format", "text", "output format: text or json")
	if err := fs.Parse(args); err != nil {
		return 1, err
	}
	if strings.TrimSpace(*bundlePath) == "" {
		return 1, errors.New("-bundle is required")
	}
	b, err := ValidateBundleFile(ctx, *bundlePath, *bindingsPath)
	if err != nil {
		return 1, err
	}
	digest, err := b.Digest()
	if err != nil {
		return 1, err
	}
	if err := writeValidateOutput(stdout, *format, digest); err != nil {
		return 1, err
	}
	return 0, nil
}

func writeValidateOutput(w io.Writer, format, digest string) error {
	switch format {
	case "text":
		_, err := fmt.Fprintf(w, "valid (%s)\n", digest)
		return err
	case "json":
		return writeJSONLine(w, map[string]any{"valid": true, "digest": digest})
	default:
		return fmt.Errorf("unsupported -format %q (want text or json)", format)
	}
}

func runBundleDiffCLI(ctx context.Context, configPath string, args []string, stdout io.Writer) (int, error) {
	fs := flag.NewFlagSet("bundle diff", flag.ContinueOnError)
	bundlePath := fs.String("bundle", "", "path to bundle YAML")
	format := fs.String("format", "text", "output format: text or json")
	detailedExit := fs.Bool("detailed-exitcode", false, "return exit code 2 when drift is detected")
	apiURL := fs.String("url", "", "control-plane base URL (overrides ARCHIE_URL)")
	if err := fs.Parse(args); err != nil {
		return 1, err
	}
	if strings.TrimSpace(*bundlePath) == "" {
		return 1, errors.New("-bundle is required")
	}
	diff, digest, err := runDiffTransport(ctx, configPath, *bundlePath, *apiURL)
	if err != nil {
		return 1, err
	}
	if err := writeDiffOutput(stdout, *format, digest, diff, false); err != nil {
		return 1, err
	}
	if *detailedExit && !diff.Empty() {
		return 2, nil
	}
	return 0, nil
}

func runDiffTransport(ctx context.Context, configPath, bundlePath, apiURL string) (BundleDiff, string, error) {
	client, useAPI, err := LoadBundleClient(apiURL)
	if err != nil {
		return BundleDiff{}, "", err
	}
	if useAPI {
		raw, err := os.ReadFile(bundlePath) //nolint:gosec // operator-supplied bundle path
		if err != nil {
			return BundleDiff{}, "", fmt.Errorf("read bundle %s: %w", bundlePath, err)
		}
		reply, err := client.Diff(ctx, string(raw))
		if err != nil {
			return BundleDiff{}, "", err
		}
		return reply.Diff, reply.Digest, nil
	}
	b, err := loadBundleFile(ctx, bundlePath)
	if err != nil {
		return BundleDiff{}, "", err
	}
	digest, err := b.Digest()
	if err != nil {
		return BundleDiff{}, "", err
	}
	diff, err := DiffBundleFile(ctx, configPath, bundlePath)
	if err != nil {
		return BundleDiff{}, "", err
	}
	return diff, digest, nil
}

func runBundleApplyCLI(ctx context.Context, configPath string, args []string, stdout io.Writer) (int, error) {
	fs := flag.NewFlagSet("bundle apply", flag.ContinueOnError)
	bundlePath := fs.String("bundle", "", "path to bundle YAML")
	bindingsPath := fs.String("bindings", "", "optional path to stage bindings YAML")
	dryRun := fs.Bool("dry-run", false, "validate and diff without writing")
	expectDigest := fs.String("expect-digest", "", "fail closed unless bundle digest matches")
	format := fs.String("format", "text", "output format: text or json")
	detailedExit := fs.Bool("detailed-exitcode", false, "return exit code 2 when changes exist")
	apiURL := fs.String("url", "", "control-plane base URL (overrides ARCHIE_URL)")
	if err := fs.Parse(args); err != nil {
		return 1, err
	}
	if strings.TrimSpace(*bundlePath) == "" {
		return 1, errors.New("-bundle is required")
	}
	diff, digest, viaAPI, err := runApplyTransport(ctx, configPath, *bundlePath, *bindingsPath, *expectDigest, *apiURL, *dryRun)
	if err != nil {
		return 1, err
	}
	if err := writeDiffOutput(stdout, *format, digest, diff, *dryRun); err != nil {
		return 1, err
	}
	if !viaAPI && !*dryRun && *format == "text" {
		if err := writeRestartNotice(stdout, diff); err != nil {
			return 1, err
		}
	}
	if *detailedExit && !diff.Empty() {
		return 2, nil
	}
	return 0, nil
}

// writeRestartNotice tells an operator applying straight to the database that
// the defaults moved without the extensions that follow them being restarted,
// which only the serving process can do.
func writeRestartNotice(w io.Writer, diff BundleDiff) error {
	names := movedPackages(diff)
	if len(names) == 0 {
		return nil
	}
	_, err := fmt.Fprintf(w, "package defaults moved for %s\nrunning extensions pick these up when the server restarts them, or straight away when the bundle is applied through the API\n",
		strings.Join(names, ", "))
	return err
}

func runApplyTransport(ctx context.Context, configPath, bundlePath, bindingsPath, expectDigest, apiURL string, dryRun bool) (BundleDiff, string, bool, error) {
	client, useAPI, err := LoadBundleClient(apiURL)
	if err != nil {
		return BundleDiff{}, "", false, err
	}
	if !useAPI {
		b, err := ValidateBundleFile(ctx, bundlePath, bindingsPath)
		if err != nil {
			return BundleDiff{}, "", false, err
		}
		digest, err := b.Digest()
		if err != nil {
			return BundleDiff{}, "", false, err
		}
		diff, err := ApplyBundlePinned(ctx, configPath, bundlePath, bindingsPath, expectDigest, dryRun)
		if err != nil {
			return BundleDiff{}, "", false, err
		}
		return diff, digest, false, nil
	}
	rawBundle, err := os.ReadFile(bundlePath) //nolint:gosec // operator-supplied bundle path
	if err != nil {
		return BundleDiff{}, "", false, fmt.Errorf("read bundle %s: %w", bundlePath, err)
	}
	rawBindings, err := readOptionalFile(bindingsPath)
	if err != nil {
		return BundleDiff{}, "", false, err
	}
	reply, err := client.Apply(ctx, string(rawBundle), rawBindings, expectDigest, dryRun)
	if err != nil {
		return BundleDiff{}, "", false, err
	}
	return reply.Diff, reply.Digest, true, nil
}

func readOptionalFile(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	b, err := os.ReadFile(path) //nolint:gosec // operator-supplied bindings path
	if err != nil {
		return "", fmt.Errorf("read bindings %s: %w", path, err)
	}
	return string(b), nil
}

func writeDiffOutput(w io.Writer, format, digest string, diff BundleDiff, dryRun bool) error {
	switch format {
	case "text":
		_, err := io.WriteString(w, diff.Format())
		return err
	case "json":
		return writeJSONLine(w, map[string]any{
			"service": "archie",
			"version": buildinfo.Version,
			"digest":  digest,
			"dry_run": dryRun,
			"empty":   diff.Empty(),
			"diff":    diff,
		})
	default:
		return fmt.Errorf("unsupported -format %q (want text or json)", format)
	}
}

func writeJSONLine(w io.Writer, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "%s\n", raw)
	return err
}
