package connectors

import (
	"encoding/json/jsontext"
	"log/slog"
	"testing"

	"github.com/google/uuid"
)

// TestRunnerRefusesAnActionThatIsNotTheJudgedOne guards the runner's digest
// check: the runner runs an action only when its own digest of the action and
// input equals the judged digest, and loads nothing when it does not. A runner
// that ran whatever it was handed would let a changed job row or request
// bypass judgement.
func TestRunnerRefusesAnActionThatIsNotTheJudgedOne(t *testing.T) {
	input := jsontext.Value(`{"host":"web"}`)
	pkg := RemotePackage{Name: "demo", Version: "1.0.0", Manifest: []byte(scriptedManifest), Script: []byte(scriptedSource)}
	call := func(action string, in jsontext.Value, digest string) RemoteCall {
		return RemoteCall{Installation: uuid.New(), Action: action, Input: in, IdempotencyKey: "k", Digest: digest, Package: pkg}
	}
	for _, tt := range []struct {
		name        string
		call        RemoteCall
		wantFailure Failure
		wantLoaded  int
	}{
		{"the judged action", call("restart", input, Digest("restart", input)), "", 1},
		{"the judged action spelled differently", call("restart", jsontext.Value(`{ "host": "web" }`), Digest("restart", input)), "", 1},
		{"another input", call("restart", jsontext.Value(`{"host":"db"}`), Digest("restart", input)), FailureDigest, 0},
		{"another action", call("echo", input, Digest("restart", input)), FailureDigest, 0},
		{"no digest", call("restart", input, ""), FailureDigest, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := NewLocal(slog.Default())
			t.Cleanup(l.Close)
			got := l.Execute(t.Context(), tt.call, LocalConfig{Secrets: map[string]string{"token": "tok"}}, nil)
			if got.Failure != tt.wantFailure {
				t.Fatalf("failure = %q (%s), want %q", got.Failure, got.Error, tt.wantFailure)
			}
			if tt.wantFailure == "" && got.Output == "" {
				t.Error("the judged action returned no output")
			}
			if len(l.loaded) != tt.wantLoaded {
				t.Errorf("loaded %d packages, want %d", len(l.loaded), tt.wantLoaded)
			}
		})
	}
}
