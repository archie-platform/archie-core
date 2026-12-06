package telemetry

import (
	"database/sql"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
)

// registry is what /metrics serves: this process's families, the Go runtime
// collector and the process collector. The counts the middleware writes stay
// atomics, so recording a request takes no lock: each family reads one at
// scrape time.
func (m *Metrics) registry() *prometheus.Registry {
	m.regOnce.Do(func() {
		reg := prometheus.NewRegistry()
		reg.MustRegister(
			collectors.NewGoCollector(),
			collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
			m.requests,
			prometheus.NewGaugeFunc(prometheus.GaugeOpts{
				Name: "archie_uptime_seconds", Help: "Process uptime in seconds.",
			}, func() float64 { return m.uptime() }),
			prometheus.NewGaugeFunc(prometheus.GaugeOpts{
				Name: "archie_http_requests_in_flight", Help: "Current number of in-flight HTTP requests.",
			}, func() float64 { return float64(m.inFlight.Load()) }),
			prometheus.NewCounterFunc(prometheus.CounterOpts{
				Name: "archie_http_request_duration_seconds_sum", Help: "Total HTTP request duration.",
			}, func() float64 { return float64(m.durationNanos.Load()) / 1e9 }),
			prometheus.NewCounterFunc(prometheus.CounterOpts{
				Name: "archie_http_request_duration_seconds_count", Help: "HTTP requests whose duration was recorded.",
			}, func() float64 { return float64(m.durationCount.Load()) }),
		)
		m.queues(reg)
		if m.dbStats != nil {
			pool(reg, m.dbStats)
		}
		m.reg = reg
	})
	return m.reg
}

// pool registers the connection pool's statistics, read at scrape time.
func pool(reg *prometheus.Registry, stats func() sql.DBStats) {
	reg.MustRegister(
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "archie_db_pool_open_connections", Help: "Connections the pool currently holds open.",
		}, func() float64 { return float64(stats().OpenConnections) }),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "archie_db_pool_in_use_connections", Help: "Connections currently serving a query.",
		}, func() float64 { return float64(stats().InUse) }),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "archie_db_pool_idle_connections", Help: "Open connections waiting for a query.",
		}, func() float64 { return float64(stats().Idle) }),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "archie_db_pool_max_open_connections", Help: "Cap on connections the pool may open.",
		}, func() float64 { return float64(stats().MaxOpenConnections) }),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "archie_db_pool_wait_total", Help: "Queries that waited for a free connection.",
		}, func() float64 { return float64(stats().WaitCount) }),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "archie_db_pool_wait_seconds_total", Help: "Time queries waited for a connection.",
		}, func() float64 { return stats().WaitDuration.Seconds() }),
	)
}
