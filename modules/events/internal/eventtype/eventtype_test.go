package eventtype

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestSignatureInferenceAndExactNumbers(t *testing.T) {
	s := Sample{
		Headers: map[string]string{
			"content-type":   "application/json; charset=utf-8",
			"x-github-event": "push",
			"x-request-id":   "req-123",
		},
		Body: []byte(`{"id":9007199254740993,"items":[{"name":"a","ok":true},{"name":"b","ok":false}]}`),
	}
	sig := Sign(s)
	if sig.Headers["x-github-event"] != "push" {
		t.Fatalf("discriminator header missing: %+v", sig.Headers)
	}
	if _, ok := sig.Headers["x-request-id"]; ok {
		t.Fatalf("non-discriminator header included: %+v", sig.Headers)
	}
	if sig.Paths["id"] != TypeNumber || sig.Paths["items[].name"] != TypeString || sig.Paths["items[].ok"] != TypeBool {
		t.Fatalf("unexpected inferred paths: %+v", sig.Paths)
	}

	evType := EventType{
		ID:       "1",
		SourceID: "src-1",
		Name:     "push",
		Rule: Rule{
			Headers: []HeaderCondition{{Name: "X-GitHub-Event", Value: "push"}},
			Payload: []PayloadCondition{{Path: "id", Op: OpEquals, Value: "9007199254740993"}},
		},
	}
	if !evType.Rule.Matches(s) {
		t.Fatal("expected exact large integer payload condition to match")
	}
}

func TestFromExampleAndOverlapCheck(t *testing.T) {
	withHeaders := FromExample("src-1", "issue.opened", Sample{
		Headers: map[string]string{"x-gitea-event-type": "issues"},
		Body:    []byte(`{"action":"opened","issue":{"id":1}}`),
	})
	if len(withHeaders.Rule.Headers) != 1 || withHeaders.Rule.Headers[0].Name != "x-gitea-event-type" {
		t.Fatalf("unexpected header rule from example: %+v", withHeaders.Rule)
	}

	noHeaders := FromExample("src-1", "alert", Sample{
		Body: []byte(`{"alertname":"DiskFull","labels":{"host":"web-1"}}`),
	})
	if len(noHeaders.Rule.Headers) != 0 || len(noHeaders.Rule.Payload) != 2 {
		t.Fatalf("unexpected top-level payload rule from example: %+v", noHeaders.Rule)
	}

	existing := []EventType{
		{ID: "t1", SourceID: "src-1", Name: "push", Rule: Rule{Headers: []HeaderCondition{{Name: "x-github-event", Value: "push"}}}},
	}
	overlap := EventType{ID: "t2", SourceID: "src-1", Name: "push-main", Rule: Rule{Headers: []HeaderCondition{{Name: "x-github-event", Value: "push"}}}}
	if err := CheckOverlap(existing, overlap); !errors.Is(err, ErrOverlap) {
		t.Fatalf("CheckOverlap err = %v, want ErrOverlap", err)
	}
	disjoint := EventType{ID: "t3", SourceID: "src-1", Name: "issues", Rule: Rule{Headers: []HeaderCondition{{Name: "x-github-event", Value: "issues"}}}}
	if err := CheckOverlap(existing, disjoint); err != nil {
		t.Fatalf("CheckOverlap disjoint err = %v", err)
	}
	sameID := EventType{ID: "t1", SourceID: "src-1", Name: "push", Rule: existing[0].Rule}
	if err := CheckOverlap(existing, sameID); err != nil {
		t.Fatalf("CheckOverlap self-update err = %v", err)
	}
}

func TestProposeSeparatesSiblingGroups(t *testing.T) {
	now := time.Now().UTC()
	captures := []Capture{
		{ID: "c1", SourceID: "src-1", ReceivedAt: now, Sample: Sample{Body: []byte(`{"alertname":"DiskFull","extra":1}`)}},
		{ID: "c2", SourceID: "src-1", ReceivedAt: now, Sample: Sample{Body: []byte(`{"alertname":"DiskFull","extra":2}`)}},
		{ID: "c3", SourceID: "src-1", ReceivedAt: now, Sample: Sample{Body: []byte(`{"alertname":"HighCPU"}`)}},
	}
	proposals := Propose(captures)
	if len(proposals) != 2 {
		t.Fatalf("proposals count = %d, want 2", len(proposals))
	}
	if proposals[0].Count != 2 || proposals[0].SampleID != "c1" {
		t.Fatalf("largest group first = %+v", proposals[0])
	}
	wantPayload := []PayloadCondition{{Path: "extra", Op: OpPresent}}
	if !reflect.DeepEqual(proposals[0].Rule.Payload, wantPayload) {
		t.Fatalf("separating rule = %+v, want %+v", proposals[0].Rule.Payload, wantPayload)
	}
}
