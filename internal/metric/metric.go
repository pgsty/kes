// Copyright 2020 - MinIO, Inc. All rights reserved.
// Use of this source code is governed by the AGPLv3
// license that can be found in the LICENSE file.

package metric

import (
	"runtime"
	"strconv"
	"time"

	"github.com/minio/kes/internal/api"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/common/expfmt"
)

// New returns a new Metrics that gathers and exposes various
// metrics about the application.
func New() *Metrics {
	requestStatusLabels := []string{"code"}

	registry := prometheus.NewRegistry()
	factory := promauto.With(registry)

	metrics := &Metrics{
		gatherer: registry,
		requestSucceeded: factory.NewCounterVec(prometheus.CounterOpts{
			Namespace: "kes",
			Subsystem: "http",
			Name:      "request_success",
			Help:      "Number of requests that have been served successfully.",
		}, requestStatusLabels),
		requestErrored: factory.NewCounterVec(prometheus.CounterOpts{
			Namespace: "kes",
			Subsystem: "http",
			Name:      "request_error",
			Help:      "Number of request that failed due to some error. (HTTP 4xx status code)",
		}, requestStatusLabels),
		requestFailed: factory.NewCounterVec(prometheus.CounterOpts{
			Namespace: "kes",
			Subsystem: "http",
			Name:      "request_failure",
			Help:      "Number of request that failed due to some internal failure. (HTTP 5xx status code)",
		}, requestStatusLabels),
		requestActive: factory.NewGauge(prometheus.GaugeOpts{
			Namespace: "kes",
			Subsystem: "http",
			Name:      "request_active",
			Help:      "Number of active requests that are not finished, yet.",
		}),
		requestLatency: factory.NewHistogram(prometheus.HistogramOpts{
			Namespace: "kes",
			Subsystem: "http",
			Name:      "response_time",
			Buckets:   []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1.0, 1.5, 3.0, 5.0, 10.0}, // from 10ms to 10s
			Help:      "Histogram of request response times spawning from 10ms to 10s.",
		}),

		errorLogEvents: factory.NewCounter(prometheus.CounterOpts{
			Namespace: "kes",
			Subsystem: "log",
			Name:      "error_events",
			Help:      "Number of error log events written to the error log targets.",
		}),
		auditLogEvents: factory.NewCounter(prometheus.CounterOpts{
			Namespace: "kes",
			Subsystem: "log",
			Name:      "audit_events",
			Help:      "Number of audit log events written to the audit log targets.",
		}),

		startTime: time.Now(),
		upTimeInSeconds: factory.NewGauge(prometheus.GaugeOpts{
			Namespace: "kes",
			Subsystem: "system",
			Name:      "up_time",
			Help:      "The time the server has been up and running in seconds.",
		}),

		numCPUs: factory.NewGauge(prometheus.GaugeOpts{
			Namespace: "kes",
			Subsystem: "system",
			Name:      "num_cpu",
			Help:      "The number of logical CPUs available on the system. It may be larger than the number of usable CPUs.",
		}),
		numUsableCPUs: factory.NewGauge(prometheus.GaugeOpts{
			Namespace: "kes",
			Subsystem: "system",
			Name:      "num_cpu_used",
			Help:      "The number of logical CPUs usable by the server. It may be smaller than the number of available CPUs.",
		}),
		numThreads: factory.NewGauge(prometheus.GaugeOpts{
			Namespace: "kes",
			Subsystem: "system",
			Name:      "num_threads",
			Help:      "The number of concurrent co-routines/threads that currently exists.",
		}),

		memHeapUsed: factory.NewGauge(prometheus.GaugeOpts{
			Namespace: "kes",
			Subsystem: "system",
			Name:      "mem_heap_used",
			Help:      "The number of bytes that are currently allocated on the heap memory.",
		}),
		memHeapObjects: factory.NewGauge(prometheus.GaugeOpts{
			Namespace: "kes",
			Subsystem: "system",
			Name:      "mem_heap_objects",
			Help:      "The number of objects that are currently allocated on the heap memory.",
		}),
		memStackUsed: factory.NewGauge(prometheus.GaugeOpts{
			Namespace: "kes",
			Subsystem: "system",
			Name:      "mem_stack_used",
			Help:      "The bytes of stack memory obtained from the OS.",
		}),
	}

	return metrics
}

// Metrics is a type that gathers various metrics and information
// about an application.
type Metrics struct {
	gatherer prometheus.Gatherer

	requestSucceeded *prometheus.CounterVec
	requestFailed    *prometheus.CounterVec
	requestErrored   *prometheus.CounterVec
	requestActive    prometheus.Gauge
	requestLatency   prometheus.Histogram

	errorLogEvents prometheus.Counter
	auditLogEvents prometheus.Counter

	startTime       time.Time // Used to compute the up time as upTime = now - startTime
	upTimeInSeconds prometheus.Gauge
	numCPUs         prometheus.Gauge
	numUsableCPUs   prometheus.Gauge
	numThreads      prometheus.Gauge

	memHeapUsed    prometheus.Gauge
	memHeapObjects prometheus.Gauge
	memStackUsed   prometheus.Gauge
}

// EncodeTo collects all outstanding metrics information
// about the application and writes it to encoder.
func (m *Metrics) EncodeTo(encoder expfmt.Encoder) error {
	var memStats runtime.MemStats
	runtime.ReadMemStats(&memStats)

	m.upTimeInSeconds.Set(time.Since(m.startTime).Truncate(10 * time.Millisecond).Seconds())
	m.numCPUs.Set(float64(runtime.NumCPU()))
	m.numUsableCPUs.Set(float64(runtime.GOMAXPROCS(0)))
	m.numThreads.Set(float64(runtime.NumGoroutine()))
	m.memHeapUsed.Set(float64(memStats.HeapAlloc))
	m.memHeapObjects.Set(float64(memStats.HeapObjects))
	m.memStackUsed.Set(float64(memStats.StackSys))

	metrics, err := m.gatherer.Gather()
	if err != nil {
		return err
	}
	for _, metric := range metrics {
		if err := encoder.Encode(metric); err != nil {
			return err
		}
	}
	return nil
}

// Measure records the latency and final HTTP status of one API operation.
func (m *Metrics) Measure(h api.HandlerFunc) api.Handler {
	return api.HandlerFunc(func(resp *api.Response, req *api.Request) {
		start := time.Now()
		m.requestActive.Inc()
		defer m.requestActive.Dec()
		h(resp, req)
		m.requestLatency.Observe(time.Since(start).Seconds())
		status := resp.Status()
		switch {
		case status >= 500:
			m.requestFailed.WithLabelValues(strconv.Itoa(status)).Inc()
		case status >= 400:
			m.requestErrored.WithLabelValues(strconv.Itoa(status)).Inc()
		default:
			m.requestSucceeded.WithLabelValues(strconv.Itoa(status)).Inc()
		}
	})
}

// ErrorEvent counts one error log record regardless of subscriber count.
func (m *Metrics) ErrorEvent() { m.errorLogEvents.Inc() }

// AuditEvent counts one audit record regardless of subscriber count.
func (m *Metrics) AuditEvent() { m.auditLogEvents.Inc() }
