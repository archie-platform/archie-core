// Package modelexchange records the HTTP request and response of a model call
// so the call can be stored in an audit record.
package modelexchange

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"sync"
)

// MaxBytes bounds the response body kept in a record.
const MaxBytes = 4 << 20

// Snapshot is the last request and response body that passed through a
// Recorder, with the endpoint path and HTTP status.
type Snapshot struct {
	Request  []byte
	Response []byte
	Path     string
	Status   int
}

// Recorder is an http.RoundTripper that keeps the last request and response
// body. It never reads headers, so a credential is not recorded.
type Recorder struct {
	base http.RoundTripper

	mu   sync.Mutex
	last Snapshot
}

// NewRecorder returns a Recorder that sends requests through base.
func NewRecorder(base http.RoundTripper) *Recorder {
	return &Recorder{base: base}
}

// RoundTrip sends req through the base transport and records both bodies.
func (r *Recorder) RoundTrip(req *http.Request) (*http.Response, error) {
	var sent []byte
	if req.Body != nil {
		body, err := io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("read the model request: %w", err)
		}
		sent = body
		req = req.Clone(req.Context())
		req.Body = io.NopCloser(bytes.NewReader(body))
		req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	}
	r.mu.Lock()
	r.last = Snapshot{Request: sent, Path: req.URL.Path}
	r.mu.Unlock()

	resp, err := r.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, MaxBytes+1))
	_ = resp.Body.Close()
	if readErr == nil && len(body) > MaxBytes {
		readErr = fmt.Errorf("the model response is larger than %d bytes", MaxBytes)
	}
	r.mu.Lock()
	r.last.Response, r.last.Status = body, resp.StatusCode
	r.mu.Unlock()
	if readErr != nil {
		return nil, fmt.Errorf("read the model response: %w", readErr)
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return resp, nil
}

// Last returns the most recent exchange.
func (r *Recorder) Last() Snapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.last
}
