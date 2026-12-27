package github_test

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/archie-platform/archie-core/modules/connectors/internal/pkghost"
	"github.com/archie-platform/archie-core/modules/connectors/internal/script"
	"github.com/archie-platform/archie-core/modules/connectors/packages/github"
)

const token = "github-token-never-seen" //nolint:gosec // a plainly fake token the test must keep out of outputs

type row = map[string]any

// server is a GitHub stand-in that keeps the comments and labels it was asked
// to write, so a repeated call shows whether it wrote twice.
type server struct {
	mu       sync.Mutex
	comments []row
	labels   []row
	closed   bool
	requests []pkghost.FetchRequest
}

func (s *server) Record(context.Context, pkghost.Record) {}

func (s *server) Secret(_ context.Context, ref string) ([]byte, error) {
	return []byte(map[string]string{"api.token": token, "webhook.secret": "shared"}[ref]), nil
}

func (s *server) Do(_ context.Context, r pkghost.FetchRequest) (pkghost.FetchResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, r)
	reply := func(status int, v any) (pkghost.FetchResponse, error) {
		b, err := json.Marshal(v)
		return pkghost.FetchResponse{Status: status, Body: b}, err
	}
	path := r.URL.Path
	var body row
	if len(r.Body) > 0 {
		if err := json.Unmarshal(r.Body, &body); err != nil {
			return pkghost.FetchResponse{}, err
		}
	}
	switch {
	case strings.HasSuffix(path, "/comments") && r.Method == http.MethodGet:
		return reply(http.StatusOK, s.comments)
	case strings.HasSuffix(path, "/comments") && r.Method == http.MethodPost:
		c := row{"id": len(s.comments) + 1, "body": body["body"], "html_url": "https://github.test/acme/app/issues/7#c1"}
		s.comments = append(s.comments, c)
		return reply(http.StatusCreated, c)
	case strings.HasSuffix(path, "/labels") && r.Method == http.MethodPost:
		names, _ := body["labels"].([]any)
		for _, n := range names {
			s.labels = append(s.labels, row{"name": n})
		}
		return reply(http.StatusOK, s.labels)
	case r.Method == http.MethodPatch:
		s.closed = true
		return reply(http.StatusOK, row{"state": "closed"})
	}
	return pkghost.FetchResponse{Status: http.StatusNotFound}, nil
}

func load(t *testing.T) (*pkghost.Package, *server) {
	t.Helper()
	s := &server{}
	m, err := pkghost.ParseManifest(github.Manifest())
	if err != nil {
		t.Fatal(err)
	}
	rt, err := script.New(script.DefaultLimits).Load(t.Context(), m.Name, string(github.Script()))
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := pkghost.New(m, rt)
	if err != nil {
		t.Fatal(err)
	}
	hf := pkghost.NewHostFunctions(m, pkghost.Backends{Fetch: s, Secrets: s, Record: s}, pkghost.DefaultHostLimits)
	hf.UseSettings(map[string]string{"api_url": "https://api.github.test"})
	if err := hf.AcceptHosts([]string{"api.github.test"}); err != nil {
		t.Fatal(err)
	}
	if err := hf.Bind(rt); err != nil {
		t.Fatal(err)
	}
	return pkg, s
}

// delivery is one issue payload as GitHub posts it.
func delivery(action string, issue row) string {
	body := row{
		"action":     action,
		"issue":      issue,
		"repository": row{"name": "app", "owner": row{"login": "acme"}},
	}
	b, err := json.Marshal(body)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func issue(number int) row {
	return row{
		"number":     number,
		"title":      "checkout drops the cart",
		"body":       "Steps to reproduce in the checkout page.",
		"user":       row{"login": "sam"},
		"labels":     []row{{"name": "question"}},
		"html_url":   "https://github.test/acme/app/issues/7",
		"updated_at": "2024-05-01T10:00:00Z",
	}
}

// TestIssueDeliveriesBecomeEvents guards what an issue webhook means to a
// trigger: the issue actions carry the fields a workflow maps, closing or
// unassigning an issue also emits issue.withdrawn so open runs are cancelled,
// and unrelated deliveries carry none.
func TestIssueDeliveriesBecomeEvents(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		wantTypes []string
		fields    row
	}{
		{name: "opened", body: delivery("opened", issue(7)), wantTypes: []string{"issue.opened"}, fields: row{
			"owner": "acme", "repo": "app", "number": 7.0, "title": "checkout drops the cart",
			"author": "sam", "url": "https://github.test/acme/app/issues/7",
		}},
		{name: "reopened", body: delivery("reopened", issue(7)), wantTypes: []string{"issue.reopened"}},
		{name: "closed emits closed and withdrawn", body: delivery("closed", issue(7)), wantTypes: []string{"issue.closed", "issue.withdrawn"}},
		{name: "unassigned emits withdrawn", body: delivery("unassigned", issue(7)), wantTypes: []string{"issue.withdrawn"}, fields: row{
			"owner": "acme", "repo": "app", "number": 7.0, "reason": "unassigned",
		}},
		{name: "an edited issue", body: delivery("edited", issue(7))},
		{name: "a pull request", body: `{"action":"opened","pull_request":{"number":3},"repository":{"name":"app","owner":{"login":"acme"}}}`},
		{name: "a comment", body: `{"action":"created","issue":{"number":7},"comment":{"id":1},"repository":{"name":"app","owner":{"login":"acme"}}}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pkg, _ := load(t)
			got, err := pkg.IntakeVerified(t.Context(), []byte(tc.body), nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(tc.wantTypes) {
				t.Fatalf("got %d events (%+v), want %v", len(got), got, tc.wantTypes)
			}
			for i, wantType := range tc.wantTypes {
				if got[i].Type != wantType {
					t.Fatalf("event[%d].Type = %q, want %q", i, got[i].Type, wantType)
				}
			}
			if tc.fields == nil {
				return
			}
			var fields row
			if err := json.Unmarshal(got[0].Fields, &fields); err != nil {
				t.Fatal(err)
			}
			for k, want := range tc.fields {
				if fields[k] != want {
					t.Errorf("field %s = %v, want %v", k, fields[k], want)
				}
			}
			if labels, _ := fields["labels"].([]any); len(labels) != 1 || labels[0] != "question" {
				t.Errorf("labels = %v, want the issue's own", fields["labels"])
			}
		})
	}

	t.Run("manifest declares issue key_fields for subject withdrawal", func(t *testing.T) {
		m, err := pkghost.ParseManifest(github.Manifest())
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"owner", "repo", "number"}
		if len(m.KeyFields) != len(want) || m.KeyFields[0] != want[0] || m.KeyFields[1] != want[1] || m.KeyFields[2] != want[2] {
			t.Fatalf("manifest key_fields = %v, want %v", m.KeyFields, want)
		}
	})
}

// TestACommentIsPostedOncePerKey guards idempotent dispatch: core may repeat a
// judged action under one key, and the issue must not carry the comment twice.
// The key rides in a hidden marker rather than in a caller-supplied id.
func TestACommentIsPostedOncePerKey(t *testing.T) {
	pkg, s := load(t)
	in := jsontext.Value(`{"owner":"acme","repo":"app","number":7,"body":"Triaged: no code change needed."}`)
	var out pkghost.Output
	var err error
	for range 2 {
		out, err = pkg.Run(t.Context(), pkghost.Call{
			Operation: "comment_issue", Input: in, IdempotencyKey: "run-1:3", Digest: pkghost.Digest("comment_issue", in),
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(s.comments) != 1 {
		t.Fatalf("%d comments, want one", len(s.comments))
	}
	if !strings.Contains(out.Value, `"commented":false`) {
		t.Errorf("the repeat reported %s, want it to report it posted nothing", out.Value)
	}
	if strings.Contains(out.Value, token) {
		t.Error("the output carries the token")
	}
	body, _ := s.comments[0]["body"].(string)
	if !strings.Contains(body, "Triaged: no code change needed.") || !strings.Contains(body, "run-1:3") {
		t.Errorf("comment body = %q, want the report and the key's marker", body)
	}
}

// TestActionsReachTheIssueTheyName guards that each action is judged against
// the issue it acts on and calls that issue's endpoint, so a label or a close
// never lands on another issue.
func TestActionsReachTheIssueTheyName(t *testing.T) {
	tests := []struct {
		name, operation, input, wantTarget, wantMethod, wantPath string
	}{
		{
			name: "comment", operation: "comment_issue",
			input:      `{"owner":"acme","repo":"app","number":7,"body":"a report"}`,
			wantTarget: "acme/app#7", wantMethod: http.MethodPost, wantPath: "/repos/acme/app/issues/7/comments",
		},
		{
			name: "labels", operation: "add_labels",
			input:      `{"owner":"acme","repo":"app","number":12,"labels":["triage","bug"]}`,
			wantTarget: "acme/app#12", wantMethod: http.MethodPost, wantPath: "/repos/acme/app/issues/12/labels",
		},
		{
			name: "close", operation: "close_issue",
			input:      `{"owner":"acme","repo":"app","number":12}`,
			wantTarget: "acme/app#12", wantMethod: http.MethodPatch, wantPath: "/repos/acme/app/issues/12",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pkg, s := load(t)
			in := jsontext.Value(tc.input)
			res, err := pkg.Resolve(t.Context(), tc.operation, in)
			if err != nil {
				t.Fatal(err)
			}
			if res.Target.ID != tc.wantTarget {
				t.Errorf("target = %q, want %q", res.Target.ID, tc.wantTarget)
			}
			if _, err := pkg.Run(t.Context(), pkghost.Call{
				Operation: tc.operation, Input: in, IdempotencyKey: "run-2:1", Digest: pkghost.Digest(tc.operation, in),
			}); err != nil {
				t.Fatal(err)
			}
			last := s.requests[len(s.requests)-1]
			if last.Method != tc.wantMethod || last.URL.Path != tc.wantPath {
				t.Errorf("called %s %s, want %s %s", last.Method, last.URL.Path, tc.wantMethod, tc.wantPath)
			}
			if got := last.Header["Authorization"]; !strings.Contains(got, token) {
				t.Errorf("request carried %q, want the installation's token", got)
			}
			if last.URL.Host != "api.github.test" {
				t.Errorf("host = %q, want the configured API URL", last.URL.Host)
			}
		})
	}
}

// TestAnIssueActionWithoutANumberWritesNothing guards the boundary: an input
// that names no issue, or a comment with no body, is refused before a request
// leaves, so a malformed run can't act on whatever the API turns the path into.
func TestAnIssueActionWithoutANumberWritesNothing(t *testing.T) {
	pkg, s := load(t)
	for _, input := range []string{
		`{"owner":"acme","repo":"app","number":0,"body":"x"}`,
		`{"owner":"acme/../other","repo":"app","number":7,"body":"x"}`,
	} {
		if _, err := pkg.Resolve(t.Context(), "comment_issue", jsontext.Value(input)); err == nil {
			t.Errorf("Resolve(%s) = nil error, want it refused", input)
		}
	}
	empty := jsontext.Value(`{"owner":"acme","repo":"app","number":7,"body":"  "}`)
	if _, err := pkg.Run(t.Context(), pkghost.Call{
		Operation: "comment_issue", Input: empty, IdempotencyKey: "run-3:1", Digest: pkghost.Digest("comment_issue", empty),
	}); err == nil {
		t.Error("a comment with no body posted, want it refused")
	}
	if len(s.requests) != 0 {
		t.Errorf("%d requests, want none", len(s.requests))
	}
}
