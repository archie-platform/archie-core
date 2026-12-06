// Package telemetry configures OpenTelemetry trace export, trace-correlated
// structured logging, HTTP span middleware, and an internal Prometheus /metrics
// endpoint. The exposition is prometheus/client_golang's: this package owns the
// families and the counts behind them, not the text format.
package telemetry

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"
)

const (
	otlpEndpointEnv = "OTEL_EXPORTER_OTLP_ENDPOINT"
	shutdownTimeout = 5 * time.Second
)

// Setup registers the W3C TraceContext propagator and, when
// OTEL_EXPORTER_OTLP_ENDPOINT is set, installs an OTLP/gRPC TracerProvider.
// The returned shutdown function flushes pending spans on exit.
func Setup(ctx context.Context, serviceName, version string) (func(context.Context) error, error) {
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))
	if strings.TrimSpace(os.Getenv(otlpEndpointEnv)) == "" {
		return func(context.Context) error { return nil }, nil
	}
	res, err := resource.Merge(resource.Default(), resource.NewWithAttributes(
		semconv.SchemaURL,
		semconv.ServiceName(serviceName),
		semconv.ServiceVersion(version),
		semconv.ServiceInstanceID(instanceID()),
	))
	if err != nil {
		return nil, fmt.Errorf("telemetry resource: %w", err)
	}
	exporter, err := otlptracegrpc.New(ctx)
	if err != nil {
		return nil, fmt.Errorf("telemetry exporter: %w", err)
	}
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exporter),
		sdktrace.WithResource(res),
	)
	otel.SetTracerProvider(tp)
	return func(shutdownCtx context.Context) error {
		if _, hasDeadline := shutdownCtx.Deadline(); !hasDeadline {
			var cancel context.CancelFunc
			shutdownCtx, cancel = context.WithTimeout(context.WithoutCancel(shutdownCtx), shutdownTimeout)
			defer cancel()
		}
		return tp.Shutdown(shutdownCtx)
	}, nil
}

func instanceID() string {
	host, _ := os.Hostname()
	return host + "-" + strconv.Itoa(os.Getpid())
}

// stampedKey marks a context whose log record already carries trace_id and
// span_id so nested trace handlers do not emit duplicate attributes.
type stampedKey struct{}

type logHandler struct {
	inner slog.Handler
}

// NewLogHandler wraps base so log records emitted with an active span in ctx
// include trace_id and span_id attributes.
func NewLogHandler(base slog.Handler) slog.Handler {
	return logHandler{inner: base}
}

func (h logHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

func (h logHandler) Handle(ctx context.Context, r slog.Record) error {
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() && ctx.Value(stampedKey{}) == nil {
		r.AddAttrs(
			slog.String("trace_id", sc.TraceID().String()),
			slog.String("span_id", sc.SpanID().String()),
		)
		ctx = context.WithValue(ctx, stampedKey{}, true)
	}
	return h.inner.Handle(ctx, r)
}

func (h logHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return logHandler{inner: h.inner.WithAttrs(attrs)}
}

func (h logHandler) WithGroup(name string) slog.Handler {
	return logHandler{inner: h.inner.WithGroup(name)}
}

// Metrics tracks process-local HTTP request counts, latency sums, the
// connection pool, the queues modules claim work from and the Go runtime for
// Prometheus scraping.
type Metrics struct {
	log           *slog.Logger
	started       time.Time
	inFlight      atomic.Int64
	requests      *prometheus.CounterVec
	durationNanos atomic.Int64
	durationCount atomic.Int64
	dbStats       func() sql.DBStats

	claimAttempts   *prometheus.CounterVec
	claims          *prometheus.CounterVec
	claimWait       *prometheus.HistogramVec
	executing       atomic.Int64
	queueDepthDesc  *prometheus.Desc
	queueOldestDesc *prometheus.Desc

	// mu guards what modules wire and a scrape reads at the same time: their
	// depth readers, the last reading, and the run worker count.
	mu       sync.Mutex
	depths   map[string]depthReader
	readings map[string]queueDepth
	readAt   time.Time
	workers  func() int

	regOnce sync.Once
	reg     *prometheus.Registry
}

// NewMetrics returns a Metrics collector anchored at the current time, logging
// failed queue depth reads through log.
func NewMetrics(log *slog.Logger) *Metrics {
	return &Metrics{
		log:     log,
		started: time.Now(),
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "archie_http_requests_total", Help: "Total number of HTTP requests handled by status class.",
		}, []string{"status"}),
		claimAttempts: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "archie_queue_claim_attempts_total", Help: "Claim queries, whether or not one returned an item.",
		}, []string{"queue"}),
		claims: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "archie_queue_claims_total", Help: "Claim queries that returned an item.",
		}, []string{"queue"}),
		claimWait: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "archie_queue_claim_wait_seconds",
			Help:    "Time from an item becoming claimable to its claim.",
			Buckets: prometheus.ExponentialBuckets(0.1, 6, 6),
		}, []string{"queue"}),
		queueDepthDesc: prometheus.NewDesc("archie_queue_depth", "Items claimable now.", []string{"queue"}, nil),
		queueOldestDesc: prometheus.NewDesc("archie_queue_oldest_claimable_age_seconds",
			"Age of the oldest claimable item, zero when the queue is empty.", []string{"queue"}, nil),
	}
}

// UseDatabase attaches db's connection pool stats to the /metrics output.
func (m *Metrics) UseDatabase(db *sql.DB) {
	if db != nil {
		m.dbStats = db.Stats
	}
}

// Middleware records HTTP request counts, durations, and in-flight requests,
// and wraps next in otelhttp.NewHandler for HTTP span creation.
func (m *Metrics) Middleware(next http.Handler) http.Handler {
	instrumented := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.inFlight.Add(1)
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		defer func() {
			m.inFlight.Add(-1)
			m.recordRequest(sw.status, time.Since(start))
		}()
		next.ServeHTTP(sw, r)
	})
	return otelhttp.NewHandler(instrumented, "http",
		otelhttp.WithFilter(func(r *http.Request) bool {
			return !isProbeOrMetrics(r.URL.Path)
		}),
	)
}

func isProbeOrMetrics(path string) bool {
	return strings.HasPrefix(path, "/health") || path == "/readyz" || path == "/startupz" || path == "/metrics"
}

func (m *Metrics) recordRequest(status int, took time.Duration) {
	m.durationCount.Add(1)
	m.durationNanos.Add(took.Nanoseconds())
	switch status / 100 {
	case 2:
		m.requests.WithLabelValues("2xx").Inc()
	case 3:
		m.requests.WithLabelValues("3xx").Inc()
	case 4:
		m.requests.WithLabelValues("4xx").Inc()
	case 5:
		m.requests.WithLabelValues("5xx").Inc()
	default:
		m.requests.WithLabelValues("other").Inc()
	}
}

type statusWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (w *statusWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.status = code
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.wroteHeader = true
	}
	return w.ResponseWriter.Write(p)
}

func (w *statusWriter) Flush() {
	if !w.wroteHeader {
		w.wroteHeader = true
	}
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *statusWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// MetricsHandler serves the registry on an internal endpoint.
func (m *Metrics) MetricsHandler() http.Handler {
	return promhttp.HandlerFor(m.registry(), promhttp.HandlerOpts{})
}

// uptime is how long the process has run.
func (m *Metrics) uptime() float64 { return time.Since(m.started).Seconds() }
