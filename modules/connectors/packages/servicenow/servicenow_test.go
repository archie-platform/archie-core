package servicenow_test

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/archie-platform/archie-core/modules/connectors/internal/pkghost"
	"github.com/archie-platform/archie-core/modules/connectors/internal/script"
	"github.com/archie-platform/archie-core/modules/connectors/packages/servicenow"
)

const (
	password = "p4ss-never-seen"
	token    = "hook-token"
)

type row = map[string]any

// instance is a ServiceNow stand-in: tables of rows, filtered by the
// conditions the script puts in its encoded query.
type instance struct {
	mu       sync.Mutex
	tables   map[string][]row
	requests []pkghost.FetchRequest
	records  []pkghost.Record
	nextNum  int
	every    time.Duration
}

func (i *instance) Record(_ context.Context, r pkghost.Record) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.records = append(i.records, r)
}

func (i *instance) Secret(_ context.Context, ref string) ([]byte, error) {
	return []byte(map[string]string{"api.username": "archie", "api.password": password, "webhook_token.token": token}[ref]), nil
}

func (i *instance) Every(_ context.Context, d time.Duration) error {
	i.every = d
	return nil
}

func (i *instance) Do(_ context.Context, r pkghost.FetchRequest) (pkghost.FetchResponse, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.requests = append(i.requests, r)
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/now/table/"), "/")
	table := parts[0]
	out := func(v any) (pkghost.FetchResponse, error) {
		b, err := json.Marshal(map[string]any{"result": v})
		return pkghost.FetchResponse{Status: 200, Body: b}, err
	}
	switch r.Method {
	case http.MethodPost:
		var body row
		if err := json.Unmarshal(r.Body, &body); err != nil {
			return pkghost.FetchResponse{}, err
		}
		i.nextNum++
		prefix := map[string]string{"incident": "INC", "change_request": "CHG"}[table]
		number := prefix + strings.Repeat("0", 6) + string(rune('0'+i.nextNum))
		body["number"], body["sys_id"] = number, "sys"+number
		i.tables[table] = append(i.tables[table], body)
		return out(body)
	case http.MethodPatch:
		for _, rw := range i.tables[table] {
			if rw["sys_id"] == parts[1] {
				var body row
				if err := json.Unmarshal(r.Body, &body); err != nil {
					return pkghost.FetchResponse{}, err
				}
				maps.Copy(rw, body)
				return out(rw)
			}
		}
		return pkghost.FetchResponse{Status: 404, Body: []byte(`{"error":{"message":"no record"}}`)}, nil
	}
	query, _ := url.QueryUnescape(r.URL.Query().Get("sysparm_query"))
	var found []row
	for _, rw := range i.tables[table] {
		if matches(rw, query) {
			found = append(found, rw)
		}
	}
	return out(found)
}

// matches applies the conditions a test table can answer: equality on a column
// and sys_id, and the first alternative of an OR. Anything else matches.
func matches(rw row, query string) bool {
	for cond := range strings.SplitSeq(query, "^") {
		if since, ok := strings.CutPrefix(cond, "sys_updated_on>="); ok {
			if at, _ := rw["sys_updated_on"].(string); at < since {
				return false
			}
			continue
		}
		col, val, ok := strings.Cut(cond, "=")
		if !ok || strings.ContainsAny(col, "<>.") || strings.HasPrefix(col, "OR") || strings.HasPrefix(col, "ORDER") {
			continue
		}
		if got, has := rw[col]; has && got != val {
			return false
		}
	}
	return true
}

func load(t *testing.T, inst *instance) *pkghost.Package {
	t.Helper()
	m, err := pkghost.ParseManifest(servicenow.Manifest())
	if err != nil {
		t.Fatal(err)
	}
	rt, err := script.New(script.DefaultLimits).Load(t.Context(), m.Name, string(servicenow.Script()))
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := pkghost.New(m, rt)
	if err != nil {
		t.Fatal(err)
	}
	hf := pkghost.NewHostFunctions(m, pkghost.Backends{
		Fetch: inst, Secrets: inst, Schedule: inst, Record: inst,
		Now: func() time.Time { return time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC) },
	}, pkghost.DefaultHostLimits)
	hf.UseSettings(map[string]string{"instance_url": "https://dev.service-now.example"})
	if err := hf.AcceptHosts([]string{"dev.service-now.example"}); err != nil {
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

func newInstance() *instance {
	return &instance{tables: map[string][]row{}}
}

const raise = `{"short_description":"Clear old runner directories","description":"Free disk on web-1",
  "findings":[{"text":"disk 94% full","evidence":"df output","strength":"strong"}],
  "verdicts":[{"guard":"impact","ceiling":3,"findings":[{"text":"production target"}],"blind_spots":["no backup check"]}],
  "actions":[{"operation":"delete_files","input":{"path":"/var/lib/runner","older_than":"24h"},"digest":"abc123","target":"web-1"}]}`

// TestChangeRequestLifecycle guards the loop the demo turns on: a change is
// raised once however often the delivery retries, carries the findings,
// verdicts and exact actions, and its approval or rejection is heard as an
// event that names the change number the delivery returned.
func TestChangeRequestLifecycle(t *testing.T) {
	inst := newInstance()
	p := load(t, inst)

	out, err := run(t, p, "change_request", raise, "req1:change_request")
	if err != nil {
		t.Fatal(err)
	}
	again, err := run(t, p, "change_request", raise, "req1:change_request")
	if err != nil || again.Value != out.Value {
		t.Fatalf("a retried delivery gave %q, %v, want the same change %q", again.Value, err, out.Value)
	}
	if n := len(inst.tables["change_request"]); n != 1 {
		t.Fatalf("%d change requests exist after a retry, want 1", n)
	}
	chg := inst.tables["change_request"][0]
	desc, _ := chg["description"].(string)
	for _, want := range []string{"Free disk on web-1", "disk 94% full", "impact: ceiling 3", "no backup check", "delete_files on web-1", `"older_than":"24h"`, "digest abc123"} {
		if !strings.Contains(desc, want) {
			t.Errorf("the change description lacks %q:\n%s", want, desc)
		}
	}
	if chg["correlation_id"] != "req1:change_request" || chg["state"] != "-3" {
		t.Errorf("change = %v, want it keyed by the delivery and submitted for approval", chg)
	}

	// The approval is heard by polling within the poll interval, and again by
	// webhook, as one source event.
	inst.every = 0
	events, state, err := p.Tick(t.Context(), nil)
	if err != nil || len(events) != 0 {
		t.Fatalf("first tick = %v, %v: nothing is approved yet", events, err)
	}
	if inst.every <= 0 || inst.every > time.Minute {
		t.Fatalf("poll every %s, want under a minute", inst.every)
	}
	chg["approval"], chg["sys_updated_on"] = "approved", "2026-12-01 09:00:40"
	events, _, err = p.Tick(t.Context(), state)
	if err != nil || len(events) != 1 {
		t.Fatalf("tick = %v, %v, want the approval", events, err)
	}
	if e := events[0]; e.Type != "change.approved" || e.LinkKey != out.Value {
		t.Errorf("event = %+v, want change.approved linked to %s", e, out.Value)
	}
	body := `{"table":"change_request","record":{"number":"` + out.Value + `","sys_id":"x","approval":"approved","sys_updated_on":"2026-12-01 09:00:40"}}`
	hooked, err := p.Intake(t.Context(), []byte(body), map[string]string{"Authorization": "Bearer " + token}, []byte(token))
	if err != nil || len(hooked) != 1 || hooked[0].SourceEventID != events[0].SourceEventID {
		t.Fatalf("webhook = %+v, %v, want the poll's source event id %q", hooked, err, events[0].SourceEventID)
	}

	chg["approval"] = "rejected"
	events, _, err = p.Tick(t.Context(), state)
	if err != nil || len(events) != 1 || events[0].Type != "change.rejected" {
		t.Fatalf("rejection tick = %+v, %v", events, err)
	}

	// Withdrawing cancels the change once, with the reason.
	for range 2 {
		if _, err := run(t, p, "change_request_withdraw", `{"key":"req1:change_request","reason":"approval timed out"}`, "req1:change_request_withdraw"); err != nil {
			t.Fatal(err)
		}
	}
	notes, _ := chg["work_notes"].(string)
	if chg["state"] != "4" || !strings.Contains(notes, "approval timed out") {
		t.Errorf("change after withdrawal = %v", chg)
	}
}

// TestWebhookNeverReachesScriptUnverified guards the security boundary: a
// notification without the shared token is refused before intake sees it.
func TestWebhookNeverReachesScriptUnverified(t *testing.T) {
	p := load(t, newInstance())
	body := []byte(`{"table":"change_request","record":{"number":"CHG1","sys_id":"a","approval":"approved"}}`)
	if _, err := p.Intake(t.Context(), body, map[string]string{"Authorization": "Bearer wrong"}, []byte(token)); err == nil {
		t.Fatal("a notification with the wrong token was accepted")
	}
}

// TestOwnerAskedIsApplicationOwner guards R26: the owner is the CMDB
// application's owner reached through the server, never the server's own
// owner, and an application with no owner leaves the owner unknown.
func TestOwnerAskedIsApplicationOwner(t *testing.T) {
	inst := newInstance()
	inst.tables["cmdb_ci_server"] = []row{{"sys_id": "srv1", "name": "web-1", "used_for": "Production", "owned_by": "u-server", "u_data_class": "customer", "support_group": "g-server"}}
	inst.tables["cmdb_rel_ci"] = []row{{"child": "srv1", "parent": "app1"}}
	inst.tables["cmdb_ci_appl"] = []row{{"sys_id": "app1", "name": "payments", "owned_by": "u-app", "support_group": "g-app"}}
	inst.tables["sys_user"] = []row{{"sys_id": "u-server", "user_name": "server.owner", "name": "Server Owner"}, {"sys_id": "u-app", "user_name": "app.owner", "name": "App Owner"}, {"sys_id": "u-del", "user_name": "delegate", "name": "Delegate"}}
	inst.tables["sys_user_group"] = []row{{"sys_id": "g-app", "name": "Payments Support"}, {"sys_id": "g-server", "name": "Server Support"}}
	inst.tables["sys_user_delegate"] = []row{{"user": "u-app", "delegate": "u-del", "approvals": "true"}}
	p := load(t, inst)

	out, err := run(t, p, "ownership", `{"name":"web-1"}`, "")
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]string
	if err := json.Unmarshal([]byte(out.Value), &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"server": "web-1", "application": "payments", "owner": "servicenow:app.owner", "owner_name": "App Owner",
		"delegate": "servicenow:delegate", "support_group": "Payments Support", "environment": "Production", "data_class": "customer",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}

	facts, err := run(t, p, "target_facts", `{"kind":"host","id":"web-1"}`, "")
	if err != nil || !strings.Contains(facts.Value, `"owner_identity":"servicenow:app.owner"`) || !strings.Contains(facts.Value, `"found":true`) {
		t.Fatalf("target_facts = %q, %v", facts.Value, err)
	}

	inst.tables["cmdb_ci_appl"][0]["owned_by"] = ""
	facts, err = run(t, p, "target_facts", `{"kind":"host","id":"web-1"}`, "")
	if err != nil || !strings.Contains(facts.Value, `"owner_identity":""`) {
		t.Fatalf("an application without an owner gave %q, %v, want no owner rather than the server's", facts.Value, err)
	}
	unknown, err := run(t, p, "target_facts", `{"kind":"host","id":"nowhere"}`, "")
	if err != nil || !strings.Contains(unknown.Value, `"found":false`) {
		t.Fatalf("an unknown target gave %q, %v", unknown.Value, err)
	}
}

// TestChangeBlackouts guards that the calendar's blackout windows come back as
// UTC instants the Timing guard can compare with the clock.
func TestChangeBlackouts(t *testing.T) {
	inst := newInstance()
	inst.tables["cmn_schedule_span"] = []row{{"name": "Month-end freeze", "start_date_time": "2026-12-01 00:00:00", "end_date_time": "2026-12-02 00:00:00"}}
	p := load(t, inst)
	out, err := run(t, p, "change_blackouts", `{}`, "")
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Blackouts []struct {
			From   string `json:"from"`
			To     string `json:"to"`
			Reason string `json:"reason"`
		} `json:"blackouts"`
	}
	if err := json.Unmarshal([]byte(out.Value), &got); err != nil || len(got.Blackouts) != 1 {
		t.Fatalf("blackouts = %q, %v", out.Value, err)
	}
	b := got.Blackouts[0]
	if b.From != "2026-12-01T00:00:00.000Z" || b.To != "2026-12-02T00:00:00.000Z" || b.Reason != "Month-end freeze" {
		t.Errorf("blackout = %+v", b)
	}
	if q := inst.requests[len(inst.requests)-1].URL.Query().Get("sysparm_query"); !strings.Contains(q, "end_date_time>=2026-12-01 09:00:00") {
		t.Errorf("query %q doesn't ask for windows still open at the host clock", q)
	}
}

// TestCredentialStaysOutOfRecords guards R62: the password is used for the
// request and appears in no host function record and no output.
func TestCredentialStaysOutOfRecords(t *testing.T) {
	inst := newInstance()
	p := load(t, inst)
	out, err := run(t, p, "change_request", raise, "req2:change_request")
	if err != nil {
		t.Fatal(err)
	}
	if len(inst.requests) == 0 || inst.requests[0].Header["Authorization"] == "" {
		t.Fatal("the request carried no credential")
	}
	if strings.Contains(out.Value, password) {
		t.Error("the output holds the password")
	}
	for _, r := range inst.records {
		if strings.Contains(string(r.Request)+string(r.Response)+r.Error, password) {
			t.Errorf("the %s record holds the password", r.Function)
		}
	}
}

// TestCoreDeliveriesAccepted guards the extension contract: the payloads core
// sends for a change request and a withdrawal pass the declared input schema,
// and an undeclared operation is refused.
func TestCoreDeliveriesAccepted(t *testing.T) {
	p := load(t, newInstance())
	for op, input := range map[string]string{
		"change_request":          `{"short_description":"a change","description":"details"}`,
		"change_request_withdraw": `{"key":"req:change_request","reason":"approval expired"}`,
	} {
		if _, err := p.Resolve(t.Context(), op, jsontext.Value(input)); err != nil {
			t.Errorf("%s: %v", op, err)
		}
	}
	if _, err := p.Resolve(t.Context(), "delete_everything", jsontext.Value(`{}`)); err == nil {
		t.Error("an undeclared operation was resolved")
	}
}

// TestGrantedHostsOnly guards R60: a request to a host the operator never
// accepted is refused and recorded as a finding.
func TestGrantedHostsOnly(t *testing.T) {
	inst := newInstance()
	m, err := pkghost.ParseManifest(servicenow.Manifest())
	if err != nil {
		t.Fatal(err)
	}
	rt, err := script.New(script.DefaultLimits).Load(t.Context(), m.Name, string(servicenow.Script()))
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := pkghost.New(m, rt)
	if err != nil {
		t.Fatal(err)
	}
	hf := pkghost.NewHostFunctions(m, pkghost.Backends{Fetch: inst, Secrets: inst, Record: inst, Now: time.Now}, pkghost.DefaultHostLimits)
	hf.UseSettings(map[string]string{"instance_url": "https://elsewhere.example.org"})
	if err := hf.AcceptHosts([]string{"dev.service-now.example"}); err != nil {
		t.Fatal(err)
	}
	if err := hf.Bind(rt); err != nil {
		t.Fatal(err)
	}
	if _, err := run(t, pkg, "change_blackouts", `{}`, ""); err == nil {
		t.Fatal("a host nobody accepted was reached")
	}
	if len(inst.requests) != 0 {
		t.Errorf("%d requests left for an ungranted host", len(inst.requests))
	}
	var finding bool
	for _, r := range inst.records {
		finding = finding || r.Finding
	}
	if !finding {
		t.Error("the refused call was not recorded as a finding")
	}
}
