package telemetry

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	json "encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// TestLogHandlerInjectsTraceAndSpanIDs guards that NewLogHandler attaches
// trace_id and span_id once when a valid span exists in ctx, and omits them
// when no span is active.
func TestLogHandlerInjectsTraceAndSpanIDs(t *testing.T) {
	var buf bytes.Buffer
	handler := NewLogHandler(NewLogHandler(slog.NewJSONHandler(&buf, nil)))
	logger := slog.New(handler)

	logger.InfoContext(t.Context(), "without span")
	if strings.Contains(buf.String(), "trace_id") || strings.Contains(buf.String(), "span_id") {
		t.Fatalf("unexpected trace fields without span: %s", buf.String())
	}
	buf.Reset()

	tp := sdktrace.NewTracerProvider()
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	ctx, span := tp.Tracer("telemetry-test").Start(t.Context(), "op")
	defer span.End()

	logger.InfoContext(ctx, "with span")
	line := buf.String()
	if strings.Count(line, `"trace_id"`) != 1 || strings.Count(line, `"span_id"`) != 1 {
		t.Fatalf("expected single trace_id and span_id fields, got: %s", line)
	}

	var parsed map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &parsed); err != nil {
		t.Fatalf("unmarshal log line: %v (%s)", err, line)
	}
	if parsed["trace_id"] != span.SpanContext().TraceID().String() {
		t.Fatalf("trace_id = %v, want %s", parsed["trace_id"], span.SpanContext().TraceID().String())
	}
	if parsed["span_id"] != span.SpanContext().SpanID().String() {
		t.Fatalf("span_id = %v, want %s", parsed["span_id"], span.SpanContext().SpanID().String())
	}
}

// TestMetricsMiddlewareAndPrometheusOutput guards HTTP span creation, request
// status counting, and Prometheus text exposition formatting.
func TestMetricsMiddlewareAndPrometheusOutput(t *testing.T) {
	prevTP := otel.GetTracerProvider()
	tp := sdktrace.NewTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		_ = tp.Shutdown(context.Background())
	})

	m := NewMetrics(slog.New(slog.DiscardHandler))
	var sawValidSpan bool
	var probeHadSpan bool
	mux := http.NewServeMux()
	mux.HandleFunc("/api/ok", func(w http.ResponseWriter, r *http.Request) {
		sawValidSpan = trace.SpanContextFromContext(r.Context()).IsValid()
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/api/missing", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/api/fail", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		probeHadSpan = trace.SpanContextFromContext(r.Context()).IsValid()
		w.WriteHeader(http.StatusOK)
	})

	wrapped := m.Middleware(mux)
	for _, path := range []string{"/api/ok", "/api/missing", "/api/fail", "/healthz"} {
		rec := httptest.NewRecorder()
		wrapped.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
	}
	if !sawValidSpan {
		t.Fatal("expected otelhttp middleware to create a valid span for /api/ok")
	}
	if probeHadSpan {
		t.Fatal("expected /healthz probe to be excluded from otelhttp span creation")
	}

	metricsRec := httptest.NewRecorder()
	m.MetricsHandler().ServeHTTP(metricsRec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	if metricsRec.Code != http.StatusOK {
		t.Fatalf("/metrics status = %d, want 200", metricsRec.Code)
	}
	if gotCT := metricsRec.Header().Get("Content-Type"); !strings.HasPrefix(gotCT, "text/plain; version=0.0.4") {
		t.Fatalf("/metrics Content-Type = %q, want Prometheus text format", gotCT)
	}

	body := metricsRec.Body.String()
	for _, want := range []string{
		"archie_uptime_seconds ",
		"archie_http_requests_in_flight 0",
		`archie_http_requests_total{status="2xx"} 2`,
		`archie_http_requests_total{status="4xx"} 1`,
		`archie_http_requests_total{status="5xx"} 1`,
		"archie_http_request_duration_seconds_count 4",
		"archie_http_request_duration_seconds_sum ",
		"go_goroutines ",
		"go_memstats_alloc_bytes ",
		"go_gc_duration_seconds_count ",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("/metrics output missing %q:\n%s", want, body)
		}
	}
}

// fakeDriver is a database/sql driver with no server behind it, so pool stats
// can be exercised without opening a real database.
type fakeDriver struct{}

func (fakeDriver) Open(string) (driver.Conn, error) { return fakeConn{}, nil }

type fakeConn struct{}

func (fakeConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("no queries") }
func (fakeConn) Close() error                        { return nil }
func (fakeConn) Begin() (driver.Tx, error)           { return nil, errors.New("no transactions") }

// TestMetricsHandlerExposesPoolStats guards that the database pool stats a
// Metrics was given with UseDatabase appear in the /metrics output.
func TestMetricsHandlerExposesPoolStats(t *testing.T) {
	sql.Register("telemetry-fake", fakeDriver{})
	db, err := sql.Open("telemetry-fake", "")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(25)
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatalf("db.Conn: %v", err)
	}
	defer func() { _ = conn.Close() }()

	m := NewMetrics(slog.New(slog.DiscardHandler))
	m.UseDatabase(db)
	rec := httptest.NewRecorder()
	m.MetricsHandler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/metrics status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"archie_db_pool_open_connections 1",
		"archie_db_pool_in_use_connections 1",
		"archie_db_pool_idle_connections 0",
		"archie_db_pool_max_open_connections 25",
		"archie_db_pool_wait_total ",
		"archie_db_pool_wait_seconds_total ",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("/metrics output missing %q:\n%s", want, body)
		}
	}
}

// TestSetupWithoutEndpoint guards that Setup succeeds as a no-op when
// OTEL_EXPORTER_OTLP_ENDPOINT is unset.
func TestSetupWithoutEndpoint(t *testing.T) {
	t.Setenv(otlpEndpointEnv, "")
	shutdown, err := Setup(t.Context(), "archie", "test")
	if err != nil {
		t.Fatalf("Setup() error = %v", err)
	}
	if err := shutdown(t.Context()); err != nil {
		t.Fatalf("shutdown() error = %v", err)
	}
}

// TestMetricsMiddlewarePreservesFlusher guards that Metrics.Middleware
// preserves http.Flusher so SSE handlers type-asserting w.(http.Flusher) do
// not fail with 500.
func TestMetricsMiddlewarePreservesFlusher(t *testing.T) {
	m := NewMetrics(slog.New(slog.DiscardHandler))
	handler := m.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
		flusher.Flush()
	}))

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/stream", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !rec.Flushed {
		t.Fatal("expected response to be flushed")
	}
}
