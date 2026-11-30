//go:build e2e

// Package e2e runs the scenarios in scenarios/ against a deployed Archie.
// A scenario is a JSON list of steps drawn from a fixed set of kinds, so a new
// scenario is a new file, not new code:
//
//	deliver  POST a fixture to a webhook path with a bearer token, as a source would
//	call     send any API request, such as creating a workflow or answering an approval
//	await    poll a path until it returns an item that matches
//	expect   GET a path once and require that it matches, or with "not", that it doesn't
//
// "where" maps dotted JSON paths to the text their value must equal; "*"
// matches any non-empty value. A path through an array marks the array with
// [] ("stages[].type"), and conditions under the same array must hold for one
// element together. Every string field accepts {{name}} for a value an
// earlier step saved and ${NAME} for an environment variable; fixtures accept
// both too.
// "save" maps a name to a field of the response or the matched item, for
// later steps to use as {{name}}. {{nonce}} is unique to each run, so the
// resources a scenario creates don't collide with an earlier run's.
// "cleanup" steps run after the scenario, even when a step failed.
//
//	ARCHIE_E2E_URL=https://<staging> ARCHIE_E2E_TOKEN=<admin token> go test -tags e2e ./e2e/
//
// A scenario whose own variables, listed in its "env", aren't set is skipped.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

type scenario struct {
	Name    string   `json:"name"`
	Doc     string   `json:"doc"`
	Env     []string `json:"env"`
	Steps   []step   `json:"steps"`
	Cleanup []step   `json:"cleanup"`
}

type step struct {
	Step    string            `json:"step"`
	Method  string            `json:"method,omitzero"`
	Status  int               `json:"status,omitzero"`
	Path    string            `json:"path"`
	Detail  string            `json:"detail,omitzero"`
	Fixture string            `json:"fixture,omitzero"`
	Body    json.RawMessage   `json:"body,omitzero"`
	Token   string            `json:"token,omitzero"`
	Where   map[string]string `json:"where,omitzero"`
	Not     bool              `json:"not,omitzero"`
	Since   string            `json:"since,omitzero"`
	Save    map[string]string `json:"save,omitzero"`
	Timeout string            `json:"timeout,omitzero"`
	Check   string            `json:"check,omitzero"`
}

const (
	defaultTimeout = 5 * time.Minute
	pollInterval   = 2 * time.Second
)

func TestScenarios(t *testing.T) {
	base := strings.TrimRight(os.Getenv("ARCHIE_E2E_URL"), "/")
	token := os.Getenv("ARCHIE_E2E_TOKEN")
	if base == "" || token == "" {
		t.Fatal("set ARCHIE_E2E_URL and ARCHIE_E2E_TOKEN")
	}
	// Make one authenticated read first, so a refused token fails once
	// instead of failing every scenario's first step.
	probe := &runner{base: base, token: token}
	if _, err := probe.call(t.Context(), http.MethodGet, "/api/runs?limit=1", nil, token, http.StatusOK); err != nil {
		t.Fatalf("can't read %s with ARCHIE_E2E_TOKEN: %v", base, err)
	}
	files, err := filepath.Glob("scenarios/*.json")
	if err != nil || len(files) == 0 {
		t.Fatalf("no scenarios: %v", err)
	}
	for _, file := range files {
		var sc scenario
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &sc); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		t.Run(sc.Name, func(t *testing.T) {
			for _, name := range sc.Env {
				if os.Getenv(name) == "" {
					t.Skipf("set %s to run %s", name, sc.Name)
				}
			}
			r := &runner{base: base, token: token, since: time.Now().UTC(), saved: map[string]string{
				"nonce": fmt.Sprintf("%x", time.Now().UnixNano()),
			}}
			t.Cleanup(func() {
				// The test's context is done by now; cleanup gets its own.
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				for _, s := range sc.Cleanup {
					// A resource the scenario never created has nothing to delete.
					if !r.resolved(s.Path) {
						continue
					}
					if err := r.do(ctx, s); err != nil {
						t.Logf("cleanup %s %s: %v", s.Method, r.expand(s.Path), err)
					}
				}
			})
			for i, s := range sc.Steps {
				if err := r.do(t.Context(), s); err != nil {
					t.Fatalf("step %d (%s %s): %v\ncheck: %s", i+1, s.Step, r.expand(s.Path), err, s.Check)
				}
				if s.Check != "" {
					t.Logf("passed: %s", s.Check)
				}
			}
		})
	}
}

type runner struct {
	base, token string
	saved       map[string]string
	// since is when the last delivery was sent; "since" in a step skips items
	// older than it, so an await finds what that delivery caused.
	since time.Time
}

var (
	savedRef = regexp.MustCompile(`\{\{(\w+)\}\}`)
	envRef   = regexp.MustCompile(`\$\{(\w+)\}`)
)

// expand replaces {{name}} with a saved value and ${NAME} with the
// environment's. A bare $word is left alone: missions and queries use them.
func (r *runner) expand(s string) string {
	s = savedRef.ReplaceAllStringFunc(s, func(m string) string { return r.saved[m[2:len(m)-2]] })
	return envRef.ReplaceAllStringFunc(s, func(m string) string { return os.Getenv(m[2 : len(m)-1]) })
}

// expandAll expands every string in a decoded JSON value.
func (r *runner) expandAll(v any) any {
	switch x := v.(type) {
	case string:
		return r.expand(x)
	case []any:
		for i := range x {
			x[i] = r.expandAll(x[i])
		}
	case map[string]any:
		for k := range x {
			x[k] = r.expandAll(x[k])
		}
	}
	return v
}

// resolved reports whether every {{name}} in s was saved.
func (r *runner) resolved(s string) bool {
	for _, m := range savedRef.FindAllStringSubmatch(s, -1) {
		if _, ok := r.saved[m[1]]; !ok {
			return false
		}
	}
	return true
}

func (r *runner) do(ctx context.Context, s step) error {
	switch s.Step {
	case "deliver":
		body, err := os.ReadFile(filepath.Join("testdata", s.Fixture))
		if err != nil {
			return err
		}
		r.since = time.Now().UTC()
		_, err = r.call(ctx, http.MethodPost, r.expand(s.Path), []byte(r.expand(string(body))), r.expand(s.Token), http.StatusAccepted)
		return err
	case "call":
		method, status := s.Method, s.Status
		if method == "" {
			method = http.MethodPost
		}
		if status == 0 {
			status = http.StatusOK
		}
		var body []byte
		if len(s.Body) > 0 {
			// Expand inside the decoded strings, so a substituted value
			// holding quotes (JSON input, say) can't break the request.
			var v any
			if err := json.Unmarshal(s.Body, &v); err != nil {
				return err
			}
			var err error
			if body, err = json.Marshal(r.expandAll(v)); err != nil {
				return err
			}
		}
		out, err := r.call(ctx, method, r.expand(s.Path), body, r.token, status)
		if err != nil || len(s.Save) == 0 {
			return err
		}
		var v any
		if err := json.Unmarshal(out, &v); err != nil {
			return err
		}
		return r.save(s, v)
	case "expect":
		found, err := r.find(ctx, s)
		if err != nil {
			return err
		}
		if (found != nil) == s.Not {
			return fmt.Errorf("where %v: matched %t, want %t", s.Where, found != nil, !s.Not)
		}
		return r.save(s, found)
	case "await":
		timeout := defaultTimeout
		if s.Timeout != "" {
			d, err := time.ParseDuration(s.Timeout)
			if err != nil {
				return err
			}
			timeout = d
		}
		deadline := time.Now().Add(timeout)
		for {
			found, err := r.find(ctx, s)
			if err != nil {
				return err
			}
			if found != nil {
				return r.save(s, found)
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("nothing matched %v within %s", s.Where, timeout)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(pollInterval):
			}
		}
	default:
		return fmt.Errorf("unknown step kind %q", s.Step)
	}
}

// find GETs the step's path and returns the first item that matches: the
// object itself, or one element of a list. With "detail", each element's
// detail path is read and matched instead.
func (r *runner) find(ctx context.Context, s step) (any, error) {
	raw, err := r.call(ctx, http.MethodGet, r.expand(s.Path), nil, r.token, http.StatusOK)
	if err != nil {
		return nil, err
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, err
	}
	where := map[string]string{}
	for k, want := range s.Where {
		where[k] = r.expand(want)
	}
	items, isList := v.([]any)
	if !isList {
		items = []any{v}
	}
	for _, item := range items {
		if s.Since != "" && !r.recent(lookup(item, s.Since)) {
			continue
		}
		if s.Detail != "" {
			id := text(lookup(item, "id"))
			raw, err := r.call(ctx, http.MethodGet, strings.ReplaceAll(r.expand(s.Detail), "{id}", id), nil, r.token, http.StatusOK)
			if err != nil {
				return nil, err
			}
			if err := json.Unmarshal(raw, &item); err != nil {
				return nil, err
			}
		}
		if matches(item, where) {
			return item, nil
		}
	}
	return nil, nil
}

func (r *runner) recent(v any) bool {
	at, err := time.Parse(time.RFC3339Nano, text(v))
	return err == nil && !at.Before(r.since)
}

func (r *runner) save(s step, item any) error {
	for name, field := range s.Save {
		value := text(lookup(item, field))
		if value == "" {
			return fmt.Errorf("matched item has no %s to save as %s", field, name)
		}
		r.saved[name] = value
	}
	return nil
}

func (r *runner) call(ctx context.Context, method, path string, body []byte, token string, want int) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, r.base+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != want {
		return nil, fmt.Errorf("%s %s: %d %s", method, path, resp.StatusCode, bytes.TrimSpace(out))
	}
	return out, nil
}

// matches reports whether every condition in where holds for v. Conditions
// under one array ("stages[].type", "stages[].state") must hold for the same
// element.
func matches(v any, where map[string]string) bool {
	arrays := map[string]map[string]string{}
	for path, want := range where {
		if i := strings.Index(path, "[]"); i >= 0 {
			prefix, rest := path[:i], strings.TrimPrefix(path[i+2:], ".")
			if arrays[prefix] == nil {
				arrays[prefix] = map[string]string{}
			}
			arrays[prefix][rest] = want
			continue
		}
		got := text(lookup(v, path))
		if want == "*" && got == "" || want != "*" && got != want {
			return false
		}
	}
	for prefix, sub := range arrays {
		elements, _ := lookup(v, prefix).([]any)
		if !slices.ContainsFunc(elements, func(e any) bool { return matches(e, sub) }) {
			return false
		}
	}
	return true
}

// lookup follows a dotted path through JSON objects; "" is v itself.
func lookup(v any, path string) any {
	if path == "" {
		return v
	}
	for key := range strings.SplitSeq(path, ".") {
		obj, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = obj[key]
	}
	return v
}

// text converts a JSON value to the text that conditions compare.
func text(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64, bool:
		return fmt.Sprint(x)
	default:
		raw, _ := json.Marshal(x)
		return string(raw)
	}
}
