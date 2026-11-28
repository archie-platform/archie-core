package webui

import (
	"net/http"

	"github.com/archie-platform/archie-core/internal/events"
)

// taskTranscriptView is GET /api/tasks/{id}/transcript: one attempt's agent
// transcript entries, oldest first.
type taskTranscriptView struct {
	TaskID  int64          `json:"task_id"`
	Attempt int            `json:"attempt"`
	Entries []events.Event `json:"entries"`
}

func (a *tasksAPI) handleTaskTranscript(w http.ResponseWriter, r *http.Request) {
	t, attempt, ok := a.taskAttemptTarget(w, r)
	if !ok {
		return
	}
	entries, err := a.store.TaskTranscript(r.Context(), t.ID, attempt)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if entries == nil {
		entries = []events.Event{}
	}
	writeJSON(w, taskTranscriptView{TaskID: t.ID, Attempt: attempt, Entries: entries})
}
