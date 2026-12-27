package events

import (
	"testing"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/events/internal/store"
)

// TestNewRowGrouping guards two rules: an echo of Archie's own delivery never
// carries a group key, so it can't become a proposal, and events differing
// only outside the key fields share one key.
func TestNewRowGrouping(t *testing.T) {
	src := store.Source{ID: hookID, KeyFields: []byte(`["alertname","labels"]`)}
	run := uuid.New()
	ev := func(fields string) connectors.Event {
		return connectors.Event{Type: "alert.firing", SourceEventID: fields, Fields: []byte(fields)}
	}
	disk := newRow("o", src, ev(`{"alertname":"DiskPressure","labels":{"host":"a"},"value":91}`), nil, false, uuid.Nil)
	again := newRow("o", src, ev(`{"alertname":"DiskPressure","labels":{"host":"a"},"value":97}`), nil, false, uuid.Nil)
	other := newRow("o", src, ev(`{"alertname":"DiskPressure","labels":{"host":"b"}}`), nil, false, uuid.Nil)
	own := newRow("o", src, ev(`{"alertname":"DiskPressure","labels":{"host":"a"}}`), nil, true, run)

	if !disk.GroupKey.Valid || disk.GroupKey != again.GroupKey {
		t.Errorf("same key fields gave different keys: %q, %q", disk.GroupKey.String, again.GroupKey.String)
	}
	if disk.GroupKey == other.GroupKey {
		t.Error("different labels shared a key")
	}
	if own.GroupKey.Valid || own.GroupFilter != nil || !own.Own || own.OriginRunID.UUID != run {
		t.Errorf("own delivery was keyed or not linked to its run: %+v", own)
	}
}

// TestSubjectKeyFollowsTheEventType guards what a withdrawal can stop: two
// events about the same subject share the subject key whatever their declared
// event type, an event about another subject doesn't, and a source whose key
// fields pick nothing gives no subject, so no withdrawal acts on a guess.
func TestSubjectKeyFollowsTheEventType(t *testing.T) {
	src := store.Source{ID: hookID, KeyFields: []byte(`["issue.number"]`)}
	event := func(eventType, fields string) store.Event {
		return newRow("o", src, connectors.Event{Type: eventType, SourceEventID: eventType, Fields: []byte(fields)}, nil, false, uuid.Nil)
	}
	opened := event("issue.opened", `{"issue":{"number":12}}`)
	withdrawn := event("issue.withdrawn", `{"issue":{"number":12}}`)
	otherIssue := event("issue.opened", `{"issue":{"number":13}}`)
	if opened.GroupKey == withdrawn.GroupKey {
		t.Fatal("different event types shared a group key")
	}
	if opened.SubjectKey == "" || opened.SubjectKey != withdrawn.SubjectKey {
		t.Fatalf("the same issue gave different subject keys: %q, %q", opened.SubjectKey, withdrawn.SubjectKey)
	}
	if opened.SubjectKey == otherIssue.SubjectKey {
		t.Fatal("two issues shared a subject key")
	}

	blind := store.Source{ID: hookID}
	unkeyed := newRow("o", blind, connectors.Event{Type: "issue.withdrawn", SourceEventID: "w", Fields: []byte(`{"issue":{"number":12}}`)}, nil, false, uuid.Nil)
	if unkeyed.SubjectKey != "" {
		t.Fatalf("a source with no matching key fields gave the subject key %q", unkeyed.SubjectKey)
	}

	// GitHub's declared key_fields isolate issues by repository as well as number.
	gh := store.Source{ID: hookID, KeyFields: []byte(`["owner","repo","number"]`)}
	ghOpened := newRow("o", gh, connectors.Event{Type: "issue.opened", SourceEventID: "o1", Fields: []byte(`{"owner":"acme","repo":"app","number":7}`)}, nil, false, uuid.Nil)
	ghWithdrawn := newRow("o", gh, connectors.Event{Type: "issue.withdrawn", SourceEventID: "w1", Fields: []byte(`{"owner":"acme","repo":"app","number":7,"reason":"closed"}`)}, nil, false, uuid.Nil)
	ghOtherRepo := newRow("o", gh, connectors.Event{Type: "issue.opened", SourceEventID: "o2", Fields: []byte(`{"owner":"acme","repo":"other","number":7}`)}, nil, false, uuid.Nil)
	if ghOpened.SubjectKey == "" || ghOpened.SubjectKey != ghWithdrawn.SubjectKey {
		t.Fatalf("github issue opened and withdrawn gave different subject keys: %q vs %q", ghOpened.SubjectKey, ghWithdrawn.SubjectKey)
	}
	if ghOpened.SubjectKey == ghOtherRepo.SubjectKey {
		t.Fatal("same issue number in different repos shared a subject key")
	}
}
