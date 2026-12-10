// Copyright (C) 2026 Homer Server Contributors
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package input

import (
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
)

// testIngestMetrics returns metrics that write to counters of their own.
func testIngestMetrics(maxDelay time.Duration) (m *ingestReceiveMetrics, pkts, bytes prometheus.Counter, sizes prometheus.Histogram) {
	pkts = prometheus.NewCounter(prometheus.CounterOpts{Name: "test_pkts"})
	bytes = prometheus.NewCounter(prometheus.CounterOpts{Name: "test_bytes"})
	sizes = prometheus.NewHistogram(prometheus.HistogramOpts{Name: "test_sizes"})
	m = &ingestReceiveMetrics{pktsCounter: pkts, bytesCounter: bytes, sizeHist: sizes, maxDelay: maxDelay}
	return m, pkts, bytes, sizes
}

func observed(t *testing.T, h prometheus.Histogram) uint64 {
	t.Helper()
	var out dto.Metric
	if err := h.Write(&out); err != nil {
		t.Fatal(err)
	}
	return out.GetHistogram().GetSampleCount()
}

func TestIngestReceiveMetrics_flush(t *testing.T) {
	m, pkts, _, _ := testIngestMetrics(time.Hour)
	s := &m.shards[0]
	for i := 0; i < ingestMetricsFlushInterval-1; i++ {
		m.record(100)
	}
	if s.pending != ingestMetricsFlushInterval-1 {
		t.Fatalf("pending = %d, want %d", s.pending, ingestMetricsFlushInterval-1)
	}
	if got := testutil.ToFloat64(pkts); got != 0 {
		t.Fatalf("counted %v packets before the batch is full", got)
	}
	m.record(200) // triggers auto-flush at 128
	if s.pending != 0 {
		t.Fatalf("pending after auto-flush = %d, want 0", s.pending)
	}
	if len(s.sizeBatch) != 0 {
		t.Fatalf("sizeBatch len = %d after flush, want 0", len(s.sizeBatch))
	}
	if got := testutil.ToFloat64(pkts); got != ingestMetricsFlushInterval {
		t.Fatalf("counted %v packets after auto-flush, want %d", got, ingestMetricsFlushInterval)
	}

	m.record(50)
	m.recordFrom(7, 50)
	m.flush()
	if s.pending != 0 || m.shards[7].pending != 0 {
		t.Fatalf("pending after manual flush = %d and %d, want 0", s.pending, m.shards[7].pending)
	}
	if got := testutil.ToFloat64(pkts); got != ingestMetricsFlushInterval+2 {
		t.Fatalf("counted %v packets after manual flush, want %d", got, ingestMetricsFlushInterval+2)
	}
}

// One ingestReceiveMetrics is shared by every event loop of a listener and by
// every HTTP connection. Recording from many goroutines must lose nothing and
// must pass the race detector, also when the goroutines meet in one batch.
func TestIngestReceiveMetricsConcurrentRecord(t *testing.T) {
	const goroutines, perGoroutine, size = 16, 5000, 100

	for name, source := range map[string]func(g int) int{
		"one batch":           func(int) int { return 0 },
		"a batch each":        func(g int) int { return g },
		"descriptors collide": func(g int) int { return g%2*ingestMetricsShards + 3 },
		"negative source":     func(g int) int { return -g },
	} {
		t.Run(name, func(t *testing.T) {
			m, pkts, bytes, sizes := testIngestMetrics(time.Millisecond)

			var wg sync.WaitGroup
			for g := 0; g < goroutines; g++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for i := 0; i < perGoroutine; i++ {
						m.recordFrom(source(g), size)
						if i%1000 == 999 {
							m.flush()
						}
					}
				}()
			}
			wg.Wait()
			m.flush()

			want := float64(goroutines * perGoroutine)
			if got := testutil.ToFloat64(pkts); got != want {
				t.Errorf("packets counted: %v, want %v", got, want)
			}
			if got := testutil.ToFloat64(bytes); got != want*size {
				t.Errorf("bytes counted: %v, want %v", got, want*size)
			}
			if got := observed(t, sizes); got != uint64(want) {
				t.Errorf("sizes observed: %d, want %d", got, uint64(want))
			}
			for i := range m.shards {
				s := &m.shards[i]
				s.mu.Lock()
				if len(s.sizeBatch) != 0 || cap(s.sizeBatch) > ingestMetricsFlushInterval {
					t.Errorf("batch %d after flush: len %d cap %d", i, len(s.sizeBatch), cap(s.sizeBatch))
				}
				s.mu.Unlock()
			}
		})
	}
}

// A listener with little traffic never fills a batch. Its packets must reach
// the counters anyway.
func TestIngestReceiveMetricsCountsFewPackets(t *testing.T) {
	m, pkts, bytes, sizes := testIngestMetrics(20 * time.Millisecond)
	m.recordFrom(5, 300)
	m.recordFrom(5, 200)
	m.recordFrom(9, 100)

	deadline := time.Now().Add(5 * time.Second)
	for testutil.ToFloat64(pkts) != 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := testutil.ToFloat64(pkts); got != 3 {
		t.Fatalf("packets counted: %v, want 3", got)
	}
	if got := testutil.ToFloat64(bytes); got != 600 {
		t.Errorf("bytes counted: %v, want 600", got)
	}
	if got := observed(t, sizes); got != 3 {
		t.Errorf("sizes observed: %d, want 3", got)
	}

	// The next packet schedules a flush of its own.
	m.recordFrom(5, 50)
	deadline = time.Now().Add(5 * time.Second)
	for testutil.ToFloat64(pkts) != 4 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := testutil.ToFloat64(pkts); got != 4 {
		t.Fatalf("packets counted after one more: %v, want 4", got)
	}
}
