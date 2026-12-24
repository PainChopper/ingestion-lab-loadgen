package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/PainChopper/ingestion-lab-loadgen/loadgen/internal/config"
	"github.com/PainChopper/ingestion-lab-loadgen/loadgen/internal/pipeline"

	"github.com/prometheus/client_golang/prometheus"
)

// The outcome label is a closed set: error texts, URLs and exact status codes never become labels.
const (
	outcomeAccepted  = "accepted"
	outcomeHTTP4xx   = "http_4xx"
	outcomeHTTP5xx   = "http_5xx"
	outcomeHTTPOther = "http_other"
	outcomeTimeout   = "timeout"
	outcomeCanceled  = "canceled"
	outcomeError     = "error"
)

type prometheusMetrics struct {
	registry *prometheus.Registry

	targetTPS       prometheus.Gauge
	attemptDuration *prometheus.HistogramVec
	retries         prometheus.Counter

	run atomic.Pointer[pipeline.Pipeline]
}

func newPrometheusMetrics(cfg config.Config) *prometheusMetrics {
	metrics := &prometheusMetrics{
		registry: prometheus.NewRegistry(),
		targetTPS: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "loadgen_target_tps",
			Help: "Configured transaction rate.",
		}),
		attemptDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "loadgen_delivery_attempt_duration_seconds",
			Help: "Duration of one batch delivery attempt.",
			// Local deliveries take milliseconds. The buckets above 30 s hold requests
			// that ran into the request timeout of the example config.
			Buckets: []float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 20, 30, 35},
		}, []string{"outcome"}),
		retries: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "loadgen_delivery_retries_total",
			Help: "Finished delivery attempts after the first one for the same batch.",
		}),
	}
	// Publish every outcome from the start, so that rates see the first attempt of each.
	for _, outcome := range []string{
		outcomeAccepted, outcomeHTTP4xx, outcomeHTTP5xx, outcomeHTTPOther,
		outcomeTimeout, outcomeCanceled, outcomeError,
	} {
		metrics.attemptDuration.WithLabelValues(outcome)
	}
	total := prometheus.NewCounterFunc(prometheus.CounterOpts{
		Name: "loadgen_transactions_total",
		Help: "Confirmed transactions.",
	}, func() float64 {
		run := metrics.run.Load()
		if run == nil {
			return 0
		}
		return float64(run.CompletedTotal())
	})
	metrics.registry.MustRegister(metrics.targetTPS, total, metrics.attemptDuration, metrics.retries,
		newPipelineCollector(&metrics.run, cfg))
	return metrics
}

func (m *prometheusMetrics) observeAttempt(number int, duration time.Duration, err error) {
	m.attemptDuration.WithLabelValues(deliveryOutcome(err)).Observe(duration.Seconds())
	if number > 1 {
		m.retries.Inc()
	}
}

func deliveryOutcome(err error) string {
	if err == nil {
		return outcomeAccepted
	}
	if status, ok := errors.AsType[*pipeline.HTTPStatusError](err); ok {
		switch {
		case status.StatusCode >= http.StatusBadRequest && status.StatusCode < http.StatusInternalServerError:
			return outcomeHTTP4xx
		case status.StatusCode >= http.StatusInternalServerError && status.StatusCode < 600:
			return outcomeHTTP5xx
		default:
			return outcomeHTTPOther
		}
	}
	if errors.Is(err, context.Canceled) {
		return outcomeCanceled
	}
	if network, ok := errors.AsType[net.Error](err); ok && network.Timeout() {
		return outcomeTimeout
	}
	return outcomeError
}

// pipelineCollector reads worker and queue state from one pipeline snapshot per scrape.
type pipelineCollector struct {
	run            *atomic.Pointer[pipeline.Pipeline]
	readerCapacity int
	senderCapacity int

	rowsRead         *prometheus.Desc
	readerWorkers    *prometheus.Desc
	senderWorkers    *prometheus.Desc
	queueDepth       *prometheus.Desc
	queueCapacity    *prometheus.Desc
	blockedProducers *prometheus.Desc
	blockedSeconds   *prometheus.Desc
}

func newPipelineCollector(run *atomic.Pointer[pipeline.Pipeline], cfg config.Config) *pipelineCollector {
	desc := func(name, help string, labels ...string) *prometheus.Desc {
		return prometheus.NewDesc(name, help, labels, nil)
	}
	return &pipelineCollector{
		run:            run,
		readerCapacity: cfg.ReaderChannel.Capacity,
		senderCapacity: cfg.SenderChannel.Capacity,

		rowsRead:         desc("loadgen_reader_transactions_total", "Rows read by the Reader."),
		readerWorkers:    desc("loadgen_reader_workers", "Live Reader workers, including draining ones.", "state"),
		senderWorkers:    desc("loadgen_sender_workers", "Live Sender workers, including draining ones.", "state"),
		queueDepth:       desc("loadgen_queue_depth_batches", "Batches in the queue.", "queue"),
		queueCapacity:    desc("loadgen_queue_capacity_batches", "Configured queue capacity.", "queue"),
		blockedProducers: desc("loadgen_queue_blocked_producers", "Producers waiting for queue space.", "queue"),
		blockedSeconds:   desc("loadgen_queue_blocked_seconds_total", "Accumulated time producers have waited for queue space.", "queue"),
	}
}

func (c *pipelineCollector) Describe(descs chan<- *prometheus.Desc) {
	prometheus.DescribeByCollect(c, descs)
}

func (c *pipelineCollector) Collect(out chan<- prometheus.Metric) {
	// Before the pipeline starts, every series is zero.
	var snapshot pipeline.Snapshot
	if run := c.run.Load(); run != nil {
		snapshot = run.Snapshot(time.Now())
	}
	gauge := func(desc *prometheus.Desc, value int, label string) {
		out <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, float64(value), label)
	}

	out <- prometheus.MustNewConstMetric(c.rowsRead, prometheus.CounterValue, float64(snapshot.Reader.RowsRead))

	var idle, reading, blocked int
	for _, worker := range snapshot.Reader.WorkerStates {
		switch worker.Activity {
		case pipeline.ReaderIdle:
			idle++
		case pipeline.ReaderReading:
			reading++
		case pipeline.ReaderBlocked:
			blocked++
		}
	}
	gauge(c.readerWorkers, idle, "idle")
	gauge(c.readerWorkers, reading, "reading")
	gauge(c.readerWorkers, blocked, "blocked")

	var senderIdle, inFlight, backoff int
	for _, worker := range snapshot.Sender.WorkerStates {
		switch worker.Activity {
		case pipeline.SenderIdle:
			senderIdle++
		case pipeline.SenderInFlight:
			inFlight++
		case pipeline.SenderBackoff:
			backoff++
		}
	}
	gauge(c.senderWorkers, senderIdle, "idle")
	gauge(c.senderWorkers, inFlight, "in_flight")
	gauge(c.senderWorkers, backoff, "backoff")

	for _, queue := range []struct {
		name     string
		capacity int
		state    pipeline.QueueSnapshot
	}{
		{"reader", c.readerCapacity, snapshot.ReaderQueue},
		{"sender", c.senderCapacity, snapshot.SenderQueue},
	} {
		gauge(c.queueDepth, queue.state.DepthBatches, queue.name)
		gauge(c.queueCapacity, queue.capacity, queue.name)
		gauge(c.blockedProducers, queue.state.BlockedSenders, queue.name)
		out <- prometheus.MustNewConstMetric(c.blockedSeconds, prometheus.CounterValue,
			(time.Duration(queue.state.BlockedMS) * time.Millisecond).Seconds(), queue.name)
	}
}
