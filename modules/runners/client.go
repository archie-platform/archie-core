package runners

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/archie-platform/archie-core/modules/connectors"
)

// ClientConfig configures a runner process.
type ClientConfig struct {
	// Server is the base URL of the archie server. The runner only ever
	// connects out to it.
	Server string
	// Name is what the runner calls itself when it registers.
	Name string
	// RegistrationToken is spent the first time the runner starts, when
	// CredentialFile does not exist yet.
	RegistrationToken string
	// CredentialFile holds the runner credential after registration.
	CredentialFile string
	// Wait is how long one lease request waits for a job.
	Wait time.Duration
	// Installations holds the settings and credentials this host keeps for
	// each installation, by installation ID. They never leave the host.
	Installations map[string]connectors.LocalConfig
	// HTTP is the client used to reach the server. Zero uses a default client.
	HTTP *http.Client
}

// heartbeatEvery is how often a running job reports its logs and extends its
// lease. It must stay well under the server's lease time.
const heartbeatEvery = 15 * time.Second

// Client is a runner: it registers once, then leases and runs judged actions.
type Client struct {
	cfg   ClientConfig
	log   *slog.Logger
	http  *http.Client
	local *connectors.Local
	base  *url.URL

	credential string
}

// NewClient returns a runner for cfg.
func NewClient(cfg ClientConfig, log *slog.Logger) (*Client, error) {
	base, err := url.Parse(cfg.Server)
	if err != nil || (base.Scheme != "https" && base.Scheme != "http") || base.Host == "" {
		return nil, fmt.Errorf("runner server %q must be an http or https URL", cfg.Server)
	}
	if cfg.CredentialFile == "" {
		return nil, errors.New("runner credential_file is required")
	}
	if cfg.Wait <= 0 {
		cfg.Wait = defaultWait
	}
	c := cfg.HTTP
	if c == nil {
		// A lease request outlives the default timeouts of a short call, so
		// the deadline is the request's own context.
		c = &http.Client{}
	}
	return &Client{cfg: cfg, log: log, http: c, local: connectors.NewLocal(log), base: base}, nil
}

// Run registers when the runner has no credential, then leases and runs jobs
// until ctx ends. It returns an error only when the server stops accepting
// the runner's credential; other failures are retried.
func (c *Client) Run(ctx context.Context) error {
	defer c.local.Close()
	if err := c.ensureCredential(ctx); err != nil {
		return err
	}
	backoff := time.Second
	for ctx.Err() == nil {
		lease, err := c.lease(ctx)
		switch {
		case errors.Is(err, ErrUnauthenticated):
			return err
		case err != nil:
			if ctx.Err() != nil {
				return nil
			}
			c.log.WarnContext(ctx, "lease failed", "error", err, "retry_in", backoff)
			sleep(ctx, backoff)
			backoff = min(backoff*2, time.Minute)
			continue
		}
		backoff = time.Second
		if lease != nil {
			c.execute(ctx, *lease)
		}
	}
	return nil
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// ensureCredential loads the runner credential, or registers and stores it.
func (c *Client) ensureCredential(ctx context.Context) error {
	raw, err := os.ReadFile(c.cfg.CredentialFile)
	if err == nil {
		c.credential = strings.TrimSpace(string(raw))
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read credential file: %w", err)
	}
	if c.cfg.RegistrationToken == "" {
		return errors.New("the runner has no credential and no registration_token")
	}
	var reg Registration
	body := map[string]string{"token": c.cfg.RegistrationToken, "name": c.cfg.Name}
	if _, err := c.post(ctx, "/api/runner/register", false, body, &reg); err != nil {
		return fmt.Errorf("register: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(c.cfg.CredentialFile), 0o700); err != nil {
		return fmt.Errorf("create credential directory: %w", err)
	}
	if err := os.WriteFile(c.cfg.CredentialFile, []byte(reg.Credential+"\n"), 0o600); err != nil {
		return fmt.Errorf("store credential: %w", err)
	}
	c.credential = reg.Credential
	c.log.InfoContext(ctx, "registered", "runner", reg.Runner.ID, "labels", reg.Runner.Labels)
	return nil
}

func (c *Client) lease(ctx context.Context) (*Lease, error) {
	var reply LeaseReply
	body := map[string]int{"wait_seconds": int(c.cfg.Wait / time.Second)}
	if _, err := c.post(ctx, "/api/runner/lease", true, body, &reply); err != nil {
		return nil, err
	}
	return reply.Lease, nil
}

// execute runs a leased job and reports it. While the job runs, a heartbeat
// sends its log lines and keeps the lease.
func (c *Client) execute(ctx context.Context, l Lease) {
	logs := &lines{}
	logs.add("leased " + l.Call.Action)
	done := make(chan connectors.RemoteResult, 1)
	// A job in progress finishes even when the runner is asked to stop, so the
	// action is not left with an unknown outcome.
	run := context.WithoutCancel(ctx)
	go func() {
		cfg := c.cfg.Installations[l.Call.Installation.String()]
		done <- c.local.Execute(run, l.Call, cfg, logs.add)
	}()
	tick := time.NewTicker(heartbeatEvery)
	defer tick.Stop()
	for {
		select {
		case res := <-done:
			if res.Failure != "" {
				logs.add("failed: " + string(res.Failure) + ": " + res.Error)
			}
			c.report(run, l, logs.take(), res)
			return
		case <-tick.C:
			c.heartbeat(run, l, logs.take())
		}
	}
}

func (c *Client) heartbeat(ctx context.Context, l Lease, lines []string) {
	path := "/api/runner/jobs/" + l.JobID.String() + "/logs"
	body := map[string]any{"token": l.Token, "lines": lines}
	if status, err := c.post(ctx, path, true, body, nil); err != nil {
		c.log.WarnContext(ctx, "heartbeat failed", "job", l.JobID, "status", status, "error", err)
	}
}

// report sends the job's last log lines and its result, retrying while the
// server is unreachable. A refusal means the lease was lost, and another
// runner will carry the job out.
func (c *Client) report(ctx context.Context, l Lease, lines []string, res connectors.RemoteResult) {
	logPath := "/api/runner/jobs/" + l.JobID.String() + "/logs"
	resultPath := "/api/runner/jobs/" + l.JobID.String() + "/result"
	delay := time.Second
	for range 8 {
		if len(lines) > 0 {
			status, err := c.post(ctx, logPath, true, map[string]any{"token": l.Token, "lines": lines}, nil)
			if status == http.StatusConflict {
				c.log.WarnContext(ctx, "lease lost before the logs were sent", "job", l.JobID)
				return
			}
			if err != nil {
				sleep(ctx, delay)
				delay = min(delay*2, 30*time.Second)
				continue
			}
			lines = nil
		}
		status, err := c.post(ctx, resultPath, true, map[string]any{"token": l.Token, "result": res}, nil)
		if status == http.StatusConflict {
			c.log.WarnContext(ctx, "lease lost before the result was sent", "job", l.JobID)
			return
		}
		if err == nil {
			return
		}
		c.log.WarnContext(ctx, "result not delivered", "job", l.JobID, "error", err)
		sleep(ctx, delay)
		delay = min(delay*2, 30*time.Second)
	}
	c.log.ErrorContext(ctx, "result abandoned", "job", l.JobID)
}

// post sends a JSON request and decodes the JSON response into out, when out
// is set. It returns the response status.
func (c *Client) post(ctx context.Context, path string, authed bool, body, out any) (int, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base.JoinPath(path).String(), bytes.NewReader(raw))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if authed {
		req.Header.Set("Authorization", "Bearer "+c.credential)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return resp.StatusCode, err
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized && authed:
		return resp.StatusCode, ErrUnauthenticated
	case resp.StatusCode >= http.StatusBadRequest:
		return resp.StatusCode, fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(payload)))
	}
	if out != nil {
		if err := json.Unmarshal(payload, out); err != nil {
			return resp.StatusCode, fmt.Errorf("decode response: %w", err)
		}
	}
	return resp.StatusCode, nil
}

// lines collects a job's log lines between heartbeats.
type lines struct {
	mu  sync.Mutex
	buf []string
}

func (l *lines) add(line string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buf = append(l.buf, line)
}

func (l *lines) take() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := l.buf
	l.buf = nil
	return out
}
