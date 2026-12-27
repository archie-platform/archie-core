package semaphore_test

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/archie-platform/archie-core/modules/connectors/internal/pkghost"
	"github.com/archie-platform/archie-core/modules/connectors/internal/script"
	"github.com/archie-platform/archie-core/modules/connectors/packages/semaphore"
)

const token = "semaphore-token-never-seen" //nolint:gosec // a plainly fake token the test must keep out of records

type row = map[string]any

// server is a Semaphore stand-in that keeps the tasks it was asked to launch.
type server struct {
	mu            sync.Mutex
	allowOverride bool
	// finishAfter is how many status reads a task takes to end; a negative
	// value leaves it running.
	finishAfter int
	endStatus   string
	tasks       []row
	reads       map[int]int
	launches    []row
	failLaunch  bool
	requests    []pkghost.FetchRequest
	records     []pkghost.Record
}

func (s *server) Record(_ context.Context, r pkghost.Record) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, r)
}

func (s *server) Secret(_ context.Context, ref string) ([]byte, error) {
	return []byte(map[string]string{"api.token": token}[ref]), nil
}

func (s *server) Every(context.Context, time.Duration) error { return nil }

func (s *server) Do(_ context.Context, r pkghost.FetchRequest) (pkghost.FetchResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, r)
	out := func(v any) (pkghost.FetchResponse, error) {
		b, err := json.Marshal(v)
		return pkghost.FetchResponse{Status: 200, Body: b}, err
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/project/1/")
	switch {
	case strings.HasPrefix(path, "templates/"):
		return out(row{"task_params": row{"allow_override_limit": s.allowOverride}})
	case path == "tasks/last":
		return out(s.tasks)
	case path == "tasks" && r.Method == http.MethodPost:
		if s.failLaunch {
			return pkghost.FetchResponse{Status: 502}, nil
		}
		var body row
		if err := json.Unmarshal(r.Body, &body); err != nil {
			return pkghost.FetchResponse{}, err
		}
		s.launches = append(s.launches, body)
		tk := row{"id": float64(len(s.tasks) + 10), "template_id": body["template_id"], "message": body["message"], "status": "waiting"}
		s.tasks = append(s.tasks, tk)
		return out(tk)
	case strings.HasSuffix(path, "/output"):
		return out([]row{{"output": "line one"}, {"output": "line two"}})
	case strings.HasPrefix(path, "tasks/"):
		var id int
		_, _ = fmt.Sscanf(path, "tasks/%d", &id)
		for _, tk := range s.tasks {
			if got, _ := tk["id"].(float64); int(got) != id {
				continue
			}
			s.reads[id]++
			if s.finishAfter >= 0 && s.reads[id] > s.finishAfter {
				tk["status"] = s.endStatus
			} else {
				tk["status"] = "running"
			}
			return out(tk)
		}
	}
	return pkghost.FetchResponse{Status: 404}, nil
}

func newServer() *server {
	return &server{allowOverride: true, endStatus: "success", reads: map[int]int{}}
}

const templates = `[
 {"action":"clean_dir","template_id":4,"description":"Delete old files",
  "effect":{"reversibility":"irreversible","summary":"deletes files older than {age} under {path} on {host}","privilege_change":false,"secret_access":false},
  "target":{"kind":"host","environment":"production","disposable":false},
  "vars":{"path":"directory","age":"age cutoff"}},
 {"action":"undeclared","template_id":5,"effect":{"reversibility":"recoverable","summary":"does something"}},
 {"action":"by_var","template_id":6,"host_var":"target","effect":{"reversibility":"recoverable","privilege_change":false,"secret_access":false}}
]`

func load(t *testing.T, s *server) *pkghost.Package {
	t.Helper()
	m, err := pkghost.ParseManifest(semaphore.Manifest())
	if err != nil {
		t.Fatal(err)
	}
	rt, err := script.New(script.DefaultLimits).Load(t.Context(), m.Name, string(semaphore.Script()))
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := pkghost.New(m, rt)
	if err != nil {
		t.Fatal(err)
	}
	hf := pkghost.NewHostFunctions(m, pkghost.Backends{
		Fetch: s, Secrets: s, Schedule: s, Record: s, Now: time.Now,
	}, pkghost.DefaultHostLimits)
	hf.UseSettings(map[string]string{"base_url": "https://semaphore.example.test", "project_id": "1", "templates": templates})
	if err := hf.AcceptHosts([]string{"semaphore.example.test"}); err != nil {
		t.Fatal(err)
	}
	if err := hf.Bind(rt); err != nil {
		t.Fatal(err)
	}
	return pkg
}

func run(t *testing.T, p *pkghost.Package, op, input, key string) (pkghost.Output, error) {
	t.Helper()
	in := jsontext.Value(input)
	return p.Run(t.Context(), pkghost.Call{Operation: op, Input: in, IdempotencyKey: key, Digest: pkghost.Digest(op, in)})
}

const clean = `{"template":"clean_dir","host":"web-1","vars":{"path":"/var/lib/runner","age":"24h"}}`

// TestLaunchHappensOncePerKey guards idempotent dispatch: however often a call
// repeats, across a restart included, the key starts one task. A task still
// running is reported as pending so the run can park until task.finished
// arrives, while an unconfirmed launch stays an unknown outcome.
func TestLaunchHappensOncePerKey(t *testing.T) {
	tests := []struct {
		name        string
		finishAfter int
		endStatus   string
		failLaunch  bool
		wantUnknown bool
		wantPending bool
		wantErr     string
		wantLaunch  int
	}{
		{name: "success", wantLaunch: 1},
		{name: "ends in error", endStatus: "error", wantErr: "ended error", wantLaunch: 1},
		{name: "still running", finishAfter: -1, wantPending: true, wantLaunch: 1},
		{name: "launch not confirmed", failLaunch: true, wantUnknown: true, wantLaunch: 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := newServer()
			s.finishAfter, s.failLaunch = tc.finishAfter, tc.failLaunch
			if tc.endStatus != "" {
				s.endStatus = tc.endStatus
			}
			p := load(t, s)
			var out pkghost.Output
			var err error
			for range 2 {
				out, err = run(t, p, "run_template", clean, "req1:run")
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || !strings.Contains(err.Error(), "line two") {
					t.Fatalf("err = %v, want it to hold %q and the log tail", err, tc.wantErr)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if out.OutcomeUnknown != tc.wantUnknown {
				t.Errorf("outcome unknown = %v, want %v (%s)", out.OutcomeUnknown, tc.wantUnknown, out.Value)
			}
			if out.Pending != tc.wantPending {
				t.Errorf("pending = %v, want %v (%s)", out.Pending, tc.wantPending, out.Value)
			}
			if len(s.launches) != tc.wantLaunch {
				t.Errorf("%d launches, want %d", len(s.launches), tc.wantLaunch)
			}
			if tc.name == "success" && !strings.Contains(out.Value, `"status":"success"`) {
				t.Errorf("output = %s", out.Value)
			}
		})
	}
}

// TestLaunchConfinedToItsHost guards that a launch runs on the one host it was
// judged for: the task carries the host as its limit and only declared
// variables, and a template that would ignore the limit is refused.
func TestLaunchConfinedToItsHost(t *testing.T) {
	s := newServer()
	p := load(t, s)
	if _, err := run(t, p, "run_template", clean, "k1"); err != nil {
		t.Fatal(err)
	}
	launch := s.launches[0]
	params, _ := launch["params"].(row)
	if limit, _ := params["limit"].([]any); len(limit) != 1 || limit[0] != "web-1" {
		t.Errorf("params = %v, want a limit of web-1", params)
	}
	var env map[string]string
	envJSON, _ := launch["environment"].(string)
	if err := json.Unmarshal([]byte(envJSON), &env); err != nil || len(env) != 2 || env["age"] != "24h" {
		t.Errorf("environment = %v, %v, want the two declared variables", launch["environment"], err)
	}

	bad := map[string]string{
		"undeclared variable": `{"template":"clean_dir","host":"web-1","vars":{"path":"/","age":"1h","extra":"x"}}`,
		"missing variable":    `{"template":"clean_dir","host":"web-1","vars":{"path":"/"}}`,
		"unknown template":    `{"template":"nope","host":"web-1"}`,
		"host pattern":        `{"template":"clean_dir","host":"all","vars":{"path":"/","age":"1h"}}`,
	}
	for name, input := range bad {
		if _, err := p.Resolve(t.Context(), "run_template", jsontext.Value(input)); err == nil {
			t.Errorf("%s: resolved", name)
		}
	}

	s.allowOverride = false
	if _, err := p.Resolve(t.Context(), "run_template", jsontext.Value(clean)); err == nil || !strings.Contains(err.Error(), "ignores a task's limit") {
		t.Errorf("a template that ignores the limit resolved: %v", err)
	}
	byVar, err := p.Resolve(t.Context(), "run_template", jsontext.Value(`{"template":"by_var","host":"web-2"}`))
	if err != nil {
		t.Fatalf("host_var template refused: %v", err)
	}
	if byVar.Target.ID != "web-2" {
		t.Errorf("target = %+v", byVar.Target)
	}
	if _, err := run(t, p, "run_template", `{"template":"by_var","host":"web-2"}`, "k2"); err != nil {
		t.Fatal(err)
	}
	last := s.launches[len(s.launches)-1]
	if env, _ := last["environment"].(string); !strings.Contains(env, `"target":"web-2"`) {
		t.Errorf("environment %s doesn't carry the host in host_var", env)
	}
}

// TestResolveDeclaresTheEffectBeingJudged guards that judgement sees this
// action's values in the summary and its target, and that a template which
// doesn't say it is harmless is judged as privileged and secret-reading.
func TestResolveDeclaresTheEffectBeingJudged(t *testing.T) {
	p := load(t, newServer())
	res, err := p.Resolve(t.Context(), "run_template", jsontext.Value(clean))
	if err != nil {
		t.Fatal(err)
	}
	if res.Target.Kind != "host" || res.Target.ID != "web-1" || res.Target.Environment != "production" {
		t.Errorf("target = %+v", res.Target)
	}
	if want := "deletes files older than 24h under /var/lib/runner on web-1"; res.Effect.Summary != want {
		t.Errorf("summary = %q, want %q", res.Effect.Summary, want)
	}
	if res.Effect.Reversibility != pkghost.Irreversible || res.Effect.PrivilegeChange || res.Effect.SecretAccess {
		t.Errorf("effect = %+v", res.Effect)
	}
	open, err := p.Resolve(t.Context(), "run_template", jsontext.Value(`{"template":"undeclared","host":"web-1"}`))
	if err != nil || !open.Effect.PrivilegeChange || !open.Effect.SecretAccess {
		t.Errorf("an undeclared template resolved to %+v, %v, want privileged", open.Effect, err)
	}
}

// TestTickReportsFinishedTasks guards that a task that outlived its run call is
// heard once it ends, and that tasks Archie did not launch are not.
func TestTickReportsFinishedTasks(t *testing.T) {
	s := newServer()
	s.finishAfter = -1
	p := load(t, s)
	_, state, err := p.Tick(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := run(t, p, "run_template", clean, "req9:run"); err != nil {
		t.Fatal(err)
	}
	s.tasks = append(s.tasks, row{"id": float64(99), "template_id": float64(4), "message": "someone else", "status": "success"})
	events, state, err := p.Tick(t.Context(), state)
	if err != nil || len(events) != 0 {
		t.Fatalf("a running task was reported: %v, %v", events, err)
	}
	s.tasks[0]["status"] = "success"
	events, _, err = p.Tick(t.Context(), state)
	if err != nil || len(events) != 1 || events[0].Type != "task.finished" || events[0].LinkKey != "req9:run" {
		t.Fatalf("events = %+v, %v", events, err)
	}
	if !strings.Contains(string(events[0].Fields), `"output":"line one\nline two"`) {
		t.Errorf("task.finished fields = %s, want log tail in output", events[0].Fields)
	}
}

// TestTokenStaysOutOfRecords guards the credential: the token goes only into
// the request header, never a record or an output.
func TestTokenStaysOutOfRecords(t *testing.T) {
	s := newServer()
	p := load(t, s)
	out, err := run(t, p, "run_template", clean, "k3")
	if err != nil {
		t.Fatal(err)
	}
	if got := s.requests[0].Header["Authorization"]; got != "Bearer "+token {
		t.Fatalf("authorization = %q", got)
	}
	if strings.Contains(out.Value, token) {
		t.Error("the output holds the token")
	}
	for _, r := range s.records {
		if strings.Contains(string(r.Request)+string(r.Response)+r.Error, token) {
			t.Errorf("the %s record holds the token", r.Function)
		}
	}
}
