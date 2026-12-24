package main

import (
	"context"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/PainChopper/ingestion-lab-loadgen/loadgen/internal/control"
	"github.com/PainChopper/ingestion-lab-loadgen/loadgen/internal/pipeline"

	"github.com/parquet-go/parquet-go"
	"go.uber.org/zap"
)

func TestMetricsScrapeBeforePipelineStart(t *testing.T) {
	cfg := testConfig()
	cfg.ReaderChannel.Capacity = 3
	cfg.SenderChannel.Capacity = 4
	handler := newServiceHandler(control.New(cfg, pipelineOptions(cfg, zap.NewNop()), zap.NewNop()),
		newPrometheusMetrics(cfg), cfg, zap.NewNop())
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("GET /metrics = %d, body %q", response.Code, response.Body.String())
	}
	lines := strings.Split(response.Body.String(), "\n")
	got := make(map[string]bool, len(lines))
	for _, line := range lines {
		got[line] = true
	}
	want := []string{
		"# TYPE loadgen_target_tps gauge",
		"# TYPE loadgen_transactions_total counter",
		"loadgen_transactions_total 0",
		"# TYPE loadgen_delivery_attempt_duration_seconds histogram",
		"# TYPE loadgen_delivery_retries_total counter",
		"loadgen_delivery_retries_total 0",
		"# TYPE loadgen_reader_transactions_total counter",
		"loadgen_reader_transactions_total 0",
		"# TYPE loadgen_reader_workers gauge",
		"# TYPE loadgen_sender_workers gauge",
		"# TYPE loadgen_queue_depth_batches gauge",
		"# TYPE loadgen_queue_capacity_batches gauge",
		"# TYPE loadgen_queue_blocked_producers gauge",
		"# TYPE loadgen_queue_blocked_seconds_total counter",
		`loadgen_queue_capacity_batches{queue="reader"} 3`,
		`loadgen_queue_capacity_batches{queue="sender"} 4`,
	}
	for _, outcome := range []string{"accepted", "http_4xx", "http_5xx", "http_other", "timeout", "canceled", "error"} {
		want = append(want, `loadgen_delivery_attempt_duration_seconds_count{outcome="`+outcome+`"} 0`)
	}
	for _, state := range []string{"idle", "reading", "blocked"} {
		want = append(want, `loadgen_reader_workers{state="`+state+`"} 0`)
	}
	for _, state := range []string{"idle", "in_flight", "backoff"} {
		want = append(want, `loadgen_sender_workers{state="`+state+`"} 0`)
	}
	for _, queue := range []string{"reader", "sender"} {
		want = append(want,
			`loadgen_queue_depth_batches{queue="`+queue+`"} 0`,
			`loadgen_queue_blocked_producers{queue="`+queue+`"} 0`,
			`loadgen_queue_blocked_seconds_total{queue="`+queue+`"} 0`)
	}
	for _, line := range want {
		if !got[line] {
			t.Errorf("scrape before start misses %q", line)
		}
	}
}

func TestDeliveryMetricsClassifyOutcomesAndCountRetries(t *testing.T) {
	cfg := testConfig()
	cfg.Reader.ReadBatchSize = 1
	cfg.Throttler.Installed = false
	cfg.Sender.Retry.DelaysMS = []int{1}
	cfg.Source.Path = filepath.Join(t.TempDir(), "data.parquet")
	if err := parquet.WriteFile(cfg.Source.Path, make([]pipeline.Transaction, 1)); err != nil {
		t.Fatal(err)
	}
	source, err := pipeline.DiscoverSource(cfg.Source.Path)
	if err != nil {
		t.Fatal(err)
	}

	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		lastAttempt := make(chan struct{})
		var requests atomic.Int64
		receiver := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Reading the body lets the server notice a client that gave up.
			_, _ = io.Copy(io.Discard, r.Body)
			hang := func() {
				select {
				case <-r.Context().Done():
				case <-release:
				}
			}
			switch requests.Add(1) {
			case 1:
				w.WriteHeader(http.StatusBadRequest)
			case 2:
				w.WriteHeader(http.StatusServiceUnavailable)
			case 3:
				w.WriteHeader(http.StatusOK)
			case 4:
				hang() // Longer than the request timeout.
			case 5:
				panic(http.ErrAbortHandler) // Drops the connection without a response.
			case 6:
				w.WriteHeader(http.StatusNoContent)
			case 7:
				close(lastAttempt)
				hang()
			}
		}))
		defer close(release)
		// The in-memory server has its URL only after the client is requested.
		dialer := receiver.Client().Transport.(*http.Transport).DialContext
		cfg.Sender.API.URL = receiver.URL

		metrics := newPrometheusMetrics(cfg)
		options := pipelineOptions(cfg, zap.NewNop())
		options.Source = source
		options.OnAttempt = metrics.observeAttempt
		ctx, cancel := context.WithCancel(t.Context())
		// The real Sender clones the default transport at startup: give it the in-memory dialer.
		original := http.DefaultTransport
		transport := original.(*http.Transport).Clone()
		transport.Proxy = nil
		transport.DialContext = dialer
		http.DefaultTransport = transport
		run := pipeline.Start(ctx, options)
		http.DefaultTransport = original
		metrics.run.Store(run)
		defer func() {
			cancel()
			<-run.Done()
		}()

		// The clock is virtual: only the hanging request can reach its timeout.
		select {
		case <-lastAttempt:
		case <-time.After(time.Minute):
			t.Fatalf("receiver got %d requests, want 7", requests.Load())
		}
		cancel()
		<-run.Done()

		got := gatherSamples(t, metrics)
		for _, outcome := range []string{"accepted", "http_4xx", "http_5xx", "http_other", "timeout", "canceled", "error"} {
			name := "loadgen_delivery_attempt_duration_seconds{outcome=" + outcome + "}"
			if got[name] != 1 {
				t.Errorf("%s count = %v, want 1", name, got[name])
			}
		}
		// The first batch took six attempts. The canceled one was the first of the next batch.
		if retries := got["loadgen_delivery_retries_total"]; retries != 5 {
			t.Errorf("retries = %v, want 5", retries)
		}
	})
}

func TestPipelineMetricsShowWorkersQueuesAndBlockedTime(t *testing.T) {
	cfg := testConfig()
	cfg.Reader.ReadBatchSize = 1
	// One file allows one reading worker, so the second one stays idle.
	cfg.Reader.Workers.Initial = 2
	cfg.Sender.Workers.Initial = 2
	cfg.ReaderChannel.Capacity = 2
	cfg.SenderChannel.Capacity = 1
	cfg.Throttler.Installed = false
	cfg.Sender.Retry.DelaysMS = []int{3_600_000}
	cfg.Source.Path = filepath.Join(t.TempDir(), "data.parquet")
	if err := parquet.WriteFile(cfg.Source.Path, make([]pipeline.Transaction, 10)); err != nil {
		t.Fatal(err)
	}
	source, err := pipeline.DiscoverSource(cfg.Source.Path)
	if err != nil {
		t.Fatal(err)
	}

	synctest.Test(t, func(t *testing.T) {
		var deliveries atomic.Int64
		options := pipelineOptions(cfg, zap.NewNop())
		options.Source = source
		options.Deliver = func(ctx context.Context, _ []pipeline.Transaction, _ int) error {
			if deliveries.Add(1) == 1 {
				return io.ErrUnexpectedEOF
			}
			<-ctx.Done()
			return ctx.Err()
		}
		metrics := newPrometheusMetrics(cfg)
		ctx, cancel := context.WithCancel(t.Context())
		run := pipeline.Start(ctx, options)
		metrics.run.Store(run)
		defer func() {
			cancel()
			<-run.Done()
		}()
		synctest.Wait()
		time.Sleep(3 * time.Second)

		want := map[string]float64{
			// Two batches with senders, one queued, one in the Throttler,
			// two queued before it and one held by the blocked Reader.
			"loadgen_reader_transactions_total":                 7,
			"loadgen_reader_workers{state=idle}":                1,
			"loadgen_reader_workers{state=reading}":             0,
			"loadgen_reader_workers{state=blocked}":             1,
			"loadgen_sender_workers{state=idle}":                0,
			"loadgen_sender_workers{state=in_flight}":           1,
			"loadgen_sender_workers{state=backoff}":             1,
			"loadgen_queue_depth_batches{queue=reader}":         2,
			"loadgen_queue_depth_batches{queue=sender}":         1,
			"loadgen_queue_blocked_producers{queue=reader}":     1,
			"loadgen_queue_blocked_producers{queue=sender}":     1,
			"loadgen_queue_blocked_seconds_total{queue=reader}": 3,
			"loadgen_queue_blocked_seconds_total{queue=sender}": 3,
		}
		got := gatherSamples(t, metrics)
		maps.DeleteFunc(got, func(name string, _ float64) bool { _, ok := want[name]; return !ok })
		if !maps.Equal(got, want) {
			t.Errorf("blocked pipeline metrics = %v, want %v", got, want)
		}

		cancel()
		<-run.Done()
		stopped := gatherSamples(t, metrics)
		for name := range want {
			if strings.Contains(name, "_workers{") || strings.Contains(name, "_producers{") {
				if stopped[name] != 0 {
					t.Errorf("%s = %v after stop, want 0", name, stopped[name])
				}
			} else if strings.Contains(name, "_total") && stopped[name] < want[name] {
				t.Errorf("counter %s fell to %v after stop", name, stopped[name])
			}
		}
	})
}

// gatherSamples keys values by metric name and label. A histogram reports its sample count.
func gatherSamples(t *testing.T, metrics *prometheusMetrics) map[string]float64 {
	t.Helper()
	families, err := metrics.registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	samples := make(map[string]float64)
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			name := family.GetName()
			for _, label := range metric.GetLabel() {
				name += "{" + label.GetName() + "=" + label.GetValue() + "}"
			}
			samples[name] = metric.GetCounter().GetValue() + metric.GetGauge().GetValue() +
				float64(metric.GetHistogram().GetSampleCount())
		}
	}
	return samples
}
