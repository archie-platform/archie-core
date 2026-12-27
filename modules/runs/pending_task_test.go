package runs

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/samcharles93/ai-sdk/chat"
	"github.com/samcharles93/ai-sdk/core"

	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/judgement"
	"github.com/archie-platform/archie-core/modules/runs/internal/store"
)

type pendingWork struct {
	fakeWork
	waitingFor string
	signals    map[string]jsontext.Value
}

func newPendingWork() *pendingWork {
	return &pendingWork{signals: map[string]jsontext.Value{}}
}

func (w *pendingWork) Suspend(_ context.Context, _, _ uuid.UUID, wakeAt *time.Time, waitingFor string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.waitingFor = waitingFor
	if wakeAt != nil {
		w.wakes = append(w.wakes, *wakeAt)
	}
	return nil
}

func (w *pendingWork) Signalled(_ context.Context, _ uuid.UUID, key string) (jsontext.Value, bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	p, ok := w.signals[key]
	return p, ok, nil
}

type pendingJudge struct {
	actionJudge
	execErr       error
	execKeys      []string
	failedActions []judgement.ActionType
}

func (j *pendingJudge) Execute(_ context.Context, _ judgement.Decision, _ jsontext.Value, key string) (string, error) {
	j.executed++
	j.execKeys = append(j.execKeys, key)
	if j.execErr != nil {
		return `{"task_id":42,"status":"running"}`, j.execErr
	}
	return `{"task_id":42,"status":"success"}`, nil
}

func (j *pendingJudge) ActionFailed(_ context.Context, d judgement.Decision) error {
	j.failedActions = append(j.failedActions, d.Action.ActionType())
	return nil
}

// TestPendingTaskParksAndResumesOnTaskFinished guards #173: an action returning
// connectors.ErrPending parks the step under the connector-scoped task signal
// key and resumes without re-executing when task.finished arrives (or records
// an unknown outcome if the wait times out).
func TestPendingTaskParksAndResumesOnTaskFinished(t *testing.T) {
	const wf = `workflow({
  description: "Run a long Semaphore template",
  repository: "none",
  uses: { actions: ["semaphore:run_template"] },
}, async () => {
  const res = await tools.action({
    id: "run",
    connector: "semaphore",
    name: "run_template",
    input: { template: "deploy", host: "web-1" },
  });
  return res.result;
});
`
	doc, err := ParseDocument(t.Context(), wf)
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name           string
		payload        jsontext.Value
		expireDeadline bool
		wantUnknown    bool
		wantErr        string
		wantResult     string
		wantFailedNote int
	}{
		{
			name:       "task.finished success resumes with real result",
			payload:    jsontext.Value(`{"task_id":42,"template_id":4,"status":"success","key":"k","output":"deployed ok"}`),
			wantResult: `"output":"deployed ok"`,
		},
		{
			name:           "task.finished error resumes with confirmed failure",
			payload:        jsontext.Value(`{"task_id":42,"template_id":4,"status":"error","key":"k","output":"playbook failed"}`),
			wantErr:        "task 42 ended error: playbook failed",
			wantFailedNote: 1,
		},
		{
			name:           "wait timeout records unknown outcome",
			expireDeadline: true,
			wantUnknown:    true,
			wantErr:        "wait timed out",
			wantFailedNote: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runID := uuid.New()
			work := newPendingWork()
			judge := &pendingJudge{
				levels:  map[string]judgement.Level{"run_template": judgement.ActQuietly},
				execErr: connectors.ErrPending,
			}
			deps := Deps{Judge: judge}
			run := store.Run{ID: runID, OrgID: "default"}
			if tc.expireDeadline {
				run.DeadlineAt = sql.NullTime{Time: time.Now().Add(time.Minute), Valid: true}
			}

			// Attempt 1: Execute returns ErrPending, so the step parks.
			rc := newContext(t.Context(), work, run, uuid.New(), nil)
			if _, err := deps.Compile(doc)(rc, jsontext.Value(`{}`)); !errors.Is(err, errSuspended) {
				t.Fatalf("first attempt err = %v, want errSuspended", err)
			}
			if judge.executed != 1 {
				t.Fatalf("executed = %d on first attempt, want 1", judge.executed)
			}
			wantSignal := taskWaitKey("semaphore", judge.execKeys[0])
			if work.waitingFor != wantSignal {
				t.Fatalf("waiting_for = %q, want %q", work.waitingFor, wantSignal)
			}

			// A signal from another connector must not satisfy the wait.
			work.signals[taskWaitKey("other", judge.execKeys[0])] = jsontext.Value(`{"task_id":42,"status":"success","output":"spoofed"}`)
			if tc.expireDeadline {
				past, _ := json.Marshal(time.Now().Add(-time.Second).UTC())
				for i, s := range work.steps {
					if strings.HasPrefix(s.Name, pendingPrefix) {
						work.steps[i].Output = past
					}
				}
			} else {
				work.signals[wantSignal] = tc.payload
			}

			// Attempt 2: Resume replays from recorded steps and finishes with
			// the task's real result without launching again.
			rc2 := newContext(t.Context(), work, run, uuid.New(), work.steps)
			out, err := deps.Compile(doc)(rc2, jsontext.Value(`{}`))
			if err != nil {
				t.Fatalf("resume err = %v", err)
			}
			if judge.executed != 1 {
				t.Fatalf("executed = %d after resume, want 1 (must not relaunch)", judge.executed)
			}
			var outcomes []approvalOutcome
			if err := json.Unmarshal(out, &outcomes); err != nil || len(outcomes) != 1 {
				t.Fatalf("outcomes = %s, err = %v", out, err)
			}
			got := outcomes[0]
			if got.Unknown != tc.wantUnknown {
				t.Errorf("unknown = %v, want %v (outcome = %+v)", got.Unknown, tc.wantUnknown, got)
			}
			if tc.wantErr != "" && !strings.Contains(got.Error, tc.wantErr) {
				t.Errorf("error = %q, want substring %q", got.Error, tc.wantErr)
			}
			if tc.wantErr == "" && got.Error != "" {
				t.Errorf("unexpected error = %q", got.Error)
			}
			if tc.wantResult != "" && !strings.Contains(got.Result, tc.wantResult) {
				t.Errorf("result = %q, want substring %q", got.Result, tc.wantResult)
			}
			if len(judge.failedActions) != tc.wantFailedNote {
				t.Errorf("ActionFailed calls = %d, want %d", len(judge.failedActions), tc.wantFailedNote)
			}
		})
	}
}

// TestAgentCodemodePendingTaskParksAndResumes guards that an unattended action
// called from an in-process agent's codemode sandbox parks the run cleanly
// without recording an incomplete journal entry and resumes with the real
// result once task.finished arrives.
func TestAgentCodemodePendingTaskParksAndResumes(t *testing.T) {
	runID := uuid.New()
	work := newPendingWork()
	judge := &pendingJudge{
		levels:  map[string]judgement.Level{"run_template": judgement.ActQuietly},
		execErr: connectors.ErrPending,
	}
	model := &codemodeScriptModel{
		code: `return await tools.semaphore_run_template({template:'deploy',host:'web-1'});`,
	}
	decls := []connectors.Declaration{{
		Connector: "semaphore",
		Kind:      connectors.KindAction,
		Name:      "run_template",
		Schema:    jsontext.Value(`{"type":"object"}`),
	}}
	box := codemodeFakeBox{decls: decls}

	runAgentOnce := func(steps []store.Step) (AgentResult, error) {
		rc := newContext(t.Context(), work, store.Run{ID: runID, OrgID: "default"}, uuid.New(), steps)
		return rc.Agent(AgentRequest{
			Name:      "investigate",
			Provider:  model,
			Model:     "test-model",
			ModelInfo: chat.ModelInfo{},
			Prompt:    "run deploy",
			Tools:     core.ToolSet{codemodeToolName: newCodemodeTool(rc, box, judge, nil, decls, false)},
			Budget:    investigateBudget,
		})
	}

	if _, err := runAgentOnce(nil); !errors.Is(err, errSuspended) {
		t.Fatalf("first agent attempt err = %v, want errSuspended", err)
	}
	if judge.executed != 1 {
		t.Fatalf("executed = %d, want 1", judge.executed)
	}
	wantSignal := taskWaitKey("semaphore", judge.execKeys[0])
	if work.waitingFor != wantSignal {
		t.Fatalf("waiting_for = %q, want %q", work.waitingFor, wantSignal)
	}

	work.signals[wantSignal] = jsontext.Value(`{"task_id":42,"template_id":4,"status":"success","key":"k","output":"all green"}`)

	res, err := runAgentOnce(work.steps)
	if err != nil {
		t.Fatalf("resumed agent err = %v", err)
	}
	if !res.Completed || !strings.Contains(res.Answer, "all green") {
		t.Fatalf("agent result = %+v, want completed answer with task output", res)
	}
	if judge.executed != 1 {
		t.Fatalf("executed = %d after resume, want 1", judge.executed)
	}
	if len(model.toolReplies) != 1 || !strings.Contains(model.toolReplies[0], "all green") {
		t.Fatalf("model tool replies = %v, want task output", model.toolReplies)
	}
}
