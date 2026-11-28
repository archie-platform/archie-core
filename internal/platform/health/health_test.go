package health

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestProbesSeparateStartupFromReadiness guards /startupz returning 200 once
// core boot checks pass even while /readyz waits on owner setup or drains.
func TestProbesSeparateStartupFromReadiness(t *testing.T) {
	reg := NewRegistry()
	reg.RegisterStartup("database", func(context.Context) error { return nil })
	reg.Register("database", func(context.Context) error { return nil })
	reg.Register("setup", func(context.Context) error { return errors.New("owner setup is incomplete") })

	mux := http.NewServeMux()
	reg.Routes(mux)

	for _, tc := range []struct {
		path   string
		status int
		ready  bool
	}{
		{path: "/healthz", status: http.StatusOK},
		{path: "/startupz", status: http.StatusOK, ready: true},
		{path: "/readyz", status: http.StatusServiceUnavailable, ready: false},
	} {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, tc.path, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != tc.status {
			t.Fatalf("%s: status = %d, want %d", tc.path, rec.Code, tc.status)
		}
		if tc.path == "/healthz" {
			continue
		}
		var body struct {
			Ready bool `json:"ready"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: decode body: %v", tc.path, err)
		}
		if body.Ready != tc.ready {
			t.Fatalf("%s: ready = %v, want %v", tc.path, body.Ready, tc.ready)
		}
	}
}
