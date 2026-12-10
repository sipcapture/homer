// Copyright (C) 2026 Homer Server Contributors
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package input

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/sipcapture/homer-core/src/utils/metrics"
)

// ingestMetricsFlushInterval batches Prometheus updates on the gnet
// receive path (RecordHEPPacketReceived / Size / BytesReceived).
const ingestMetricsFlushInterval = 128

// ingestMetricsShards is the number of independent batches.
const ingestMetricsShards = 64

// ingestMetricsMaxDelay is how long a packet may wait in a batch that does
// not fill up.
const ingestMetricsMaxDelay = time.Second

// ingestMetricsShard is one batch. One ingestReceiveMetrics serves a whole
// listener: the UDP, TCP and TLS servers run an event loop per core and the
// HTTP servers a goroutine per connection, and all of them record into it. A
// batch is therefore guarded by a mutex, and the event loops spread over the
// shards by file descriptor so that the mutex stays uncontended. One mutex for
// the listener cost a fifth of the UDP throughput with 16 senders.
type ingestMetricsShard struct {
	mu        sync.Mutex
	pending   int
	bytesSum  int64
	sizeBatch []int
	scheduled bool // a delayed flush is on its way
	// Keep neighbouring shards on separate cache lines.
	_ [64]byte
}

// ingestReceiveMetrics accumulates receive-side counters and flushes
// them in batches. Label lookup is done once at construction.
type ingestReceiveMetrics struct {
	pktsCounter  prometheus.Counter
	bytesCounter prometheus.Counter
	sizeHist     prometheus.Observer
	maxDelay     time.Duration

	shards [ingestMetricsShards]ingestMetricsShard
}

func newIngestReceiveMetrics(protocol string) *ingestReceiveMetrics {
	return &ingestReceiveMetrics{
		pktsCounter:  metrics.HEPPacketsReceived.WithLabelValues(protocol),
		bytesCounter: metrics.BytesReceived.WithLabelValues(protocol),
		sizeHist:     metrics.HEPPacketSize.WithLabelValues(protocol),
		maxDelay:     ingestMetricsMaxDelay,
	}
}

// record counts one packet of pktSize bytes.
func (m *ingestReceiveMetrics) record(pktSize int) {
	m.recordFrom(0, pktSize)
}

// recordFrom counts one packet of pktSize bytes. source picks the batch: the
// file descriptor of the connection, so that event loops do not meet in one
// batch. Any value is safe.
func (m *ingestReceiveMetrics) recordFrom(source, pktSize int) {
	s := &m.shards[uint(source)%ingestMetricsShards]
	s.mu.Lock()
	if s.sizeBatch == nil {
		s.sizeBatch = make([]int, 0, ingestMetricsFlushInterval)
	}
	s.pending++
	s.bytesSum += int64(pktSize)
	s.sizeBatch = append(s.sizeBatch, pktSize)
	switch {
	case s.pending >= ingestMetricsFlushInterval:
		m.flushShard(s)
	case !s.scheduled:
		// Without this a batch that never fills up would keep its
		// packets out of the counters for good.
		s.scheduled = true
		time.AfterFunc(m.maxDelay, func() {
			s.mu.Lock()
			s.scheduled = false
			m.flushShard(s)
			s.mu.Unlock()
		})
	}
	s.mu.Unlock()
}

// flush sends every batch to Prometheus.
func (m *ingestReceiveMetrics) flush() {
	for i := range m.shards {
		s := &m.shards[i]
		s.mu.Lock()
		m.flushShard(s)
		s.mu.Unlock()
	}
}

// flushShard needs s.mu held.
func (m *ingestReceiveMetrics) flushShard(s *ingestMetricsShard) {
	if s.pending == 0 {
		return
	}
	m.pktsCounter.Add(float64(s.pending))
	m.bytesCounter.Add(float64(s.bytesSum))
	for _, sz := range s.sizeBatch {
		m.sizeHist.Observe(float64(sz))
	}
	s.pending = 0
	s.bytesSum = 0
	s.sizeBatch = s.sizeBatch[:0]
}
