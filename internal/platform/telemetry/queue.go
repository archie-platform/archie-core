package telemetry

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

const (
	// queueDepthEvery is how long a depth reading serves scrapes. Depth reads
	// happen at scrape time, so a scrape interval shorter than this does not
	// multiply the queries.
	queueDepthEvery = 10 * time.Second
	// queueReadTimeout bounds one pass of depth reads, so a database that stops
	// answering cannot hold a scrape open.
	queueReadTimeout = 5 * time.Second
)

// depthReader answers how backed up one queue is: how many items are claimable
// now, and how long the oldest has been claimable.
type depthReader func(context.Context) (claimable int, oldest time.Duration, err error)

// queueDepth is one queue's last good reading.
type queueDepth struct {
	claimable int
	oldest    time.Duration
}

// ClaimAttempt records a claim query on queue, whether or not it returned an
// item. An idle process shows attempts without claims.
func (m *Metrics) ClaimAttempt(queue string) {
	m.claimAttempts.WithLabelValues(queue).Inc()
}

// Claimed records a claim on queue that returned an item, and how long the item
// waited to be claimed.
func (m *Metrics) Claimed(queue string, waited time.Duration) {
	m.claims.WithLabelValues(queue).Inc()
	m.claimWait.WithLabelValues(queue).Observe(waited.Seconds())
}

// UseQueueDepth adds queue's depth gauges, read by read at scrape time. A read
// that fails leaves the queue out of that scrape and is logged.
func (m *Metrics) UseQueueDepth(queue string, read func(context.Context) (claimable int, oldest time.Duration, err error)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.depths == nil {
		m.depths = map[string]depthReader{}
	}
	m.depths[queue] = read
}

// RunStarted records a run this process has claimed and begun executing.
func (m *Metrics) RunStarted() { m.executing.Add(1) }

// RunFinished records that a run this process executed has ended.
func (m *Metrics) RunFinished() { m.executing.Add(-1) }

// UseRunsWorkers makes the number of workers that claim runs, read by read, a
// gauge at scrape time.
func (m *Metrics) UseRunsWorkers(read func() int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.workers = read
}

// queues registers the queue families: the counts modules report as they claim,
// and the depth gauges read at scrape time.
func (m *Metrics) queues(reg *prometheus.Registry) {
	reg.MustRegister(
		m.claimAttempts,
		m.claims,
		m.claimWait,
		queueCollector{m: m},
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "archie_runs_executing", Help: "Runs this process has claimed and not yet finished.",
		}, func() float64 { return float64(m.executing.Load()) }),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "archie_runs_workers", Help: "Workers that claim runs.",
		}, func() float64 { return float64(m.workerCount()) }),
	)
}

// queueCollector exports each queue's depth, so a queue whose read failed is
// left out of the scrape rather than reported as zero.
type queueCollector struct {
	m *Metrics
}

func (queueCollector) Describe(chan<- *prometheus.Desc) {}

func (c queueCollector) Collect(ch chan<- prometheus.Metric) {
	for queue, d := range c.m.queueDepths() {
		ch <- prometheus.MustNewConstMetric(c.m.queueDepthDesc, prometheus.GaugeValue, float64(d.claimable), queue)
		ch <- prometheus.MustNewConstMetric(c.m.queueOldestDesc, prometheus.GaugeValue, d.oldest.Seconds(), queue)
	}
}

// queueDepths returns each queue's depth, re-reading every queue the last
// reading no longer covers.
func (m *Metrics) queueDepths() map[string]queueDepth {
	m.mu.Lock()
	defer m.mu.Unlock()
	if time.Since(m.readAt) < queueDepthEvery {
		return m.readings
	}
	ctx, cancel := context.WithTimeout(context.Background(), queueReadTimeout)
	defer cancel()
	read := make(map[string]queueDepth, len(m.depths))
	for queue, reader := range m.depths {
		claimable, oldest, err := reader(ctx)
		if err != nil {
			m.log.WarnContext(ctx, "read queue depth", "queue", queue, "error", err)
			continue
		}
		read[queue] = queueDepth{claimable: claimable, oldest: oldest}
	}
	m.readings, m.readAt = read, time.Now()
	return read
}

// workerCount is how many workers claim runs, or zero when nothing reports them.
func (m *Metrics) workerCount() int {
	m.mu.Lock()
	read := m.workers
	m.mu.Unlock()
	if read == nil {
		return 0
	}
	return read()
}
