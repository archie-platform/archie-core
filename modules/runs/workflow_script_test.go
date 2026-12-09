package runs

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/judgement"
	"github.com/archie-platform/archie-core/modules/runs/internal/store"
)

// TestParseDocumentJSAndTS guards workflow script parsing and capability
// manifest validation: valid TypeScript compiles to JS and preserves its
// metadata, while malformed scripts or uses entries fail with InvalidError.
func TestParseDocumentJSAndTS(t *testing.T) {
	const validTS = `workflow({
  description: "Check host disk space",
  inputs: { host: { type: "string", required: true } },
  outputs: { summary: { type: "string" } },
  repository: "none",
  uses: {
    agents: ["fast"],
    actions: ["host:df"],
    channels: ["chat"],
    workflows: ["notify"],
    memory: true,
    sandbox: true,
    decide: true,
  },
}, async (inputs: { host: string }) => {
  const out: { summary: string } = await tools.agent({ mission: "Check " + inputs.host, model: "fast", memory: true });
  return out;
});`
	doc, err := ParseDocument(t.Context(), validTS)
	if err != nil {
		t.Fatalf("ParseDocument valid TS: %v", err)
	}
	if doc.Description != "Check host disk space" || doc.Repository != RepositoryNone || !doc.Uses.Memory || !doc.Uses.Sandbox || !doc.Uses.Decide {
		t.Fatalf("parsed doc = %+v", doc)
	}
	if doc.Inputs["host"].Type != "string" || !doc.Inputs["host"].Required || doc.Outputs["summary"].Type != "string" {
		t.Fatalf("parsed interface = %+v", doc.Interface)
	}
	if !slices.Equal(doc.Uses.Actions, []string{"host:df"}) || !slices.Equal(doc.WorkflowTargets(), []string{"notify"}) {
		t.Fatalf("parsed uses = %+v", doc.Uses)
	}

	invalid := []struct {
		name string
		src  string
		want string
	}{
		{name: "empty script", src: "   \n", want: "a workflow needs a script"},
		{name: "syntax error", src: "workflow({, () => {});", want: "line 1"},
		{name: "missing workflow call", src: "const x = 1;", want: "must call workflow"},
		{name: "duplicate workflow call", src: "workflow({}, async () => {}); workflow({}, async () => {});", want: "must be called once"},
		{name: "unknown spec field", src: "workflow({ nope: true }, async () => {});", want: "unknown"},
		{name: "malformed action", src: `workflow({ uses: { actions: ["bad"] } }, async () => {});`, want: "connector:name"},
		{name: "duplicate action", src: `workflow({ uses: { actions: ["a:b", "a:b"] } }, async () => {});`, want: "twice"},
		{name: "duplicate channel", src: `workflow({ uses: { channels: ["slack", "slack"] } }, async () => {});`, want: "twice"},
		{name: "duplicate workflow target", src: `workflow({ uses: { workflows: ["child", "child"] } }, async () => {});`, want: "twice"},
		{name: "empty agent alias", src: `workflow({ uses: { agents: [""] } }, async () => {});`, want: "empty entry"},
	}
	for _, tt := range invalid {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseDocument(t.Context(), tt.src)
			var inv *InvalidError
			if !errors.As(err, &inv) || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("ParseDocument error = %v, want *InvalidError containing %q", err, tt.want)
			}
		})
	}
}

// TestWorkflowEnforcesUsesAtRuntime guards the runtime capability ceiling:
// primitive calls outside uses.* park the run before touching any dependency.
func TestWorkflowEnforcesUsesAtRuntime(t *testing.T) {
	tests := []struct {
		name string
		doc  string
		want string
	}{
		{
			name: "undeclared action",
			doc:  `workflow({}, async () => { await tools.action({ connector: "host", name: "clean" }); });`,
			want: "uses.actions",
		},
		{
			name: "undeclared agent",
			doc:  `workflow({}, async () => { await tools.agent({ mission: "look" }); });`,
			want: "uses",
		},
		{
			name: "writable agent with read-only declaration",
			doc:  `workflow({ uses: { read_only_agents: ["default"] } }, async () => { await tools.agent({ mission: "fix" }); });`,
			want: "uses.read_only_agents",
		},
		{
			name: "agent memory without uses.memory",
			doc:  `workflow({ uses: { agents: ["default"] } }, async () => { await tools.agent({ mission: "look", memory: true }); });`,
			want: "uses.memory",
		},
		{
			name: "undeclared channel",
			doc:  `workflow({}, async () => { await tools.send_message({ channel: "chat", chat_id: "ops", text: "hi" }); });`,
			want: "uses.channels",
		},
		{
			name: "undeclared decide",
			doc:  `workflow({}, async () => { await tools.decide({ question: "go?", routes: { a: "yes", b: "no" } }); });`,
			want: "uses.decide",
		},
		{
			name: "undeclared workflow call",
			doc:  `workflow({}, async () => { await tools.call_workflow({ workflow: "child" }); });`,
			want: "uses.workflows",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			doc, err := ParseDocument(t.Context(), tt.doc)
			if err != nil {
				t.Fatalf("ParseDocument: %v", err)
			}
			judge := &actionJudge{}
			sent := &chats{}
			decider := &scriptedDecider{routes: []string{"a"}}
			work := &callWork{}
			wf := Deps{
				Settings:  investigateSettings{model: &triageFakeModel{}},
				Toolbox:   anyBox{},
				Judge:     judge,
				Approver:  &askCounter{},
				Notifier:  &notices{},
				Messenger: sent,
				Decider:   decider,
			}.Compile(doc)
			rc := newContext(t.Context(), work, store.Run{ID: uuid.New()}, uuid.New(), nil)
			if _, err := wf(rc, jsontext.Value(`{}`)); err != nil {
				t.Fatalf("run error = %v", err)
			}
			if rc.ending == nil || rc.ending.State != store.StateParked || !strings.Contains(rc.ending.Detail, tt.want) {
				t.Fatalf("ending = %+v, want parked with %q", rc.ending, tt.want)
			}
			if len(judge.assessed) != 0 || len(sent.sent) != 0 || len(decider.asked) != 0 || len(work.started) != 0 {
				t.Fatalf("capability denial invoked side effects: judged=%d sent=%d asked=%d started=%d",
					len(judge.assessed), len(sent.sent), len(decider.asked), len(work.started))
			}
		})
	}
}

// TestWorkflowSleepSuspendsThroughTryCatchAndResumes guards durable sleep:
// catching an error in JS cannot swallow errSuspended, and resuming after wake
// replays sleep cleanly and runs the next stage once.
func TestWorkflowSleepSuspendsThroughTryCatchAndResumes(t *testing.T) {
	doc, err := ParseDocument(t.Context(), `workflow({ repository: "none" }, async () => {
  try {
    await tools.sleep({ id: "nap", for: "5m" });
  } catch (e) {}
  await tools.notify({ id: "after", title: "awake" });
});`)
	if err != nil {
		t.Fatalf("ParseDocument: %v", err)
	}
	told := &notices{}
	wf := Deps{Settings: onePersonPath{}, Notifier: told}.Compile(doc)
	work := &fakeWork{}
	run := store.Run{ID: uuid.New()}
	rc := newContext(t.Context(), work, run, uuid.New(), nil)
	if _, err := wf(rc, jsontext.Value(`null`)); !errors.Is(err, errSuspended) {
		t.Fatalf("first run err = %v, want errSuspended", err)
	}
	if len(told.sent) != 0 {
		t.Fatalf("suspended run sent %d notices", len(told.sent))
	}
	past, err := json.Marshal(time.Now().Add(-time.Minute).UTC())
	if err != nil {
		t.Fatal(err)
	}
	for i, s := range work.steps {
		if s.Name == "sleep" {
			work.steps[i].Output = past
		}
	}
	resumed := newContext(t.Context(), work, run, uuid.New(), slices.Clone(work.steps))
	if _, err := wf(resumed, jsontext.Value(`null`)); err != nil {
		t.Fatalf("resume err = %v", err)
	}
	if resumed.ending == nil || resumed.ending.State != store.StateSucceeded {
		t.Fatalf("resumed ending = %+v, want succeeded", resumed.ending)
	}
	if len(told.sent) != 1 || told.sent[0].Title != "awake" {
		t.Fatalf("notices = %+v, want one titled awake", told.sent)
	}
}

// TestWorkflowRetryFromStepPreservesIntMarker guards Postgres store.Retry
// marker compatibility: EnterStage keeps at:<name> as an integer while adding
// kind:<name>, and retrying from a failed second stage does not re-run first.
func TestWorkflowRetryFromStepPreservesIntMarker(t *testing.T) {
	doc, err := ParseDocument(t.Context(), `workflow({ uses: { actions: ["host:clean", "host:restart"] } }, async () => {
  await tools.action({ id: "first", connector: "host", name: "clean" });
  await tools.action({ id: "second", connector: "host", name: "restart" });
});`)
	if err != nil {
		t.Fatalf("ParseDocument: %v", err)
	}
	judge := &actionJudge{
		levels:     map[string]judgement.Level{"clean": judgement.ActQuietly, "restart": judgement.ActQuietly},
		fail:       errors.New("temporary outage"),
		failAction: "restart",
	}
	wf := Deps{Settings: onePersonPath{}, Toolbox: anyBox{}, Judge: judge, Approver: &askCounter{}, Notifier: &notices{}}.Compile(doc)
	work := &fakeWork{}
	run := store.Run{ID: uuid.New()}
	rc := newContext(t.Context(), work, run, uuid.New(), nil)
	if _, err := wf(rc, jsontext.Value(`{}`)); err != nil {
		t.Fatalf("first run err = %v", err)
	}
	if rc.ending == nil || rc.ending.State != store.StateParked {
		t.Fatalf("ending = %+v, want parked", rc.ending)
	}
	var gotSeq int
	var gotKind string
	for _, s := range work.steps {
		switch s.Name {
		case enteredPrefix + "second":
			if err := json.Unmarshal(s.Output, &gotSeq); err != nil {
				t.Fatalf("decode at:second as int: %v (%s)", err, s.Output)
			}
		case kindPrefix + "second":
			if err := json.Unmarshal(s.Output, &gotKind); err != nil {
				t.Fatalf("decode kind:second: %v", err)
			}
		}
	}
	if gotKind != primAction || gotSeq < 1 {
		t.Fatalf("markers: at:second=%d, kind:second=%q", gotSeq, gotKind)
	}
	judge.fail = nil
	kept := stepsBeforeRetry(t, work.steps, "second")
	work.steps = kept
	resumed := newContext(t.Context(), work, run, uuid.New(), kept)
	if _, err := wf(resumed, jsontext.Value(`{}`)); err != nil {
		t.Fatalf("retry err = %v", err)
	}
	if resumed.ending == nil || resumed.ending.State != store.StateSucceeded {
		t.Fatalf("resumed ending = %+v, want succeeded", resumed.ending)
	}
	if judge.executed != 2 {
		t.Fatalf("executed %d times across attempt+retry, want 2 (first replayed, second ran once)", judge.executed)
	}
}
