// Package metrics exposes Vyom's Prometheus metrics.
//
// Series stay bounded: HTTP metrics are labelled by route pattern
// (/api/v1/scans/{id}), never by raw path, and job metrics by kind and
// outcome. Business gauges describe the latest completed scan and are read
// from the database at scrape time, so they are correct whether the scan
// ran through the API, the CLI or another replica sharing the database.
package metrics

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/kaushalacts/vyom/internal/version"
	"github.com/kaushalacts/vyom/pkg/models"
)

const namespace = "vyom"

// ScanSource reads the latest reportable scan.
type ScanSource interface {
	LatestReportableScan(ctx context.Context) (*models.ScanJob, error)
}

// Metrics owns a registry with Vyom's collectors.
type Metrics struct {
	reg          *prometheus.Registry
	httpRequests *prometheus.CounterVec
	httpDuration *prometheus.HistogramVec
	jobs         *prometheus.CounterVec
	jobDuration  *prometheus.HistogramVec
	jobsRunning  *prometheus.GaugeVec
}

// New builds the registry. src may be nil (no scan gauges).
func New(src ScanSource) *Metrics {
	m := &Metrics{
		reg: prometheus.NewRegistry(),
		httpRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Subsystem: "http", Name: "requests_total",
			Help: "HTTP requests by method, route pattern and status code.",
		}, []string{"method", "route", "code"}),
		httpDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace, Subsystem: "http", Name: "request_duration_seconds",
			Help:    "HTTP request latency by method and route pattern.",
			Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30},
		}, []string{"method", "route"}),
		jobs: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "jobs_total",
			Help: "Background jobs started through the API, by kind and outcome (succeeded, failed, cancelled).",
		}, []string{"kind", "outcome"}),
		jobDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace, Name: "job_duration_seconds",
			Help:    "Background job duration by kind.",
			Buckets: []float64{1, 5, 15, 30, 60, 120, 300, 600, 1200, 3600},
		}, []string{"kind"}),
		jobsRunning: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace, Name: "jobs_running",
			Help: "Background jobs currently running, by kind.",
		}, []string{"kind"}),
	}
	info := version.Get()
	build := prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: namespace, Name: "build_info",
		Help:        "Vyom build information; the value is always 1.",
		ConstLabels: prometheus.Labels{"version": info.Version, "commit": info.Commit, "go_version": info.GoVersion},
	})
	build.Set(1)
	m.reg.MustRegister(m.httpRequests, m.httpDuration, m.jobs, m.jobDuration, m.jobsRunning, build,
		collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	if src != nil {
		m.reg.MustRegister(&scanCollector{src: src})
	}
	return m
}

// Handler serves the registry in the Prometheus text format.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{ErrorHandling: promhttp.ContinueOnError})
}

// ObserveHTTP records one request. route is the matched pattern, or
// "unmatched" for 404s, so stray paths cannot create new series.
func (m *Metrics) ObserveHTTP(method, route string, code int, d time.Duration) {
	if m == nil {
		return
	}
	if route == "" {
		route = "unmatched"
	}
	if code == 0 {
		code = http.StatusOK
	}
	m.httpRequests.WithLabelValues(method, route, strconv.Itoa(code)).Inc()
	m.httpDuration.WithLabelValues(method, route).Observe(d.Seconds())
}

// JobStarted marks a background job as running.
func (m *Metrics) JobStarted(kind string) {
	if m != nil {
		m.jobsRunning.WithLabelValues(kind).Inc()
	}
}

// JobFinished records a background job's outcome and duration.
func (m *Metrics) JobFinished(kind, outcome string, d time.Duration) {
	if m == nil {
		return
	}
	m.jobsRunning.WithLabelValues(kind).Dec()
	m.jobs.WithLabelValues(kind, outcome).Inc()
	m.jobDuration.WithLabelValues(kind).Observe(d.Seconds())
}

// scanCollector reports the latest completed or partial scan.
type scanCollector struct{ src ScanSource }

var (
	descScanTime = prometheus.NewDesc(namespace+"_latest_scan_finished_timestamp_seconds",
		"When the latest completed or partial scan finished (Unix time).", nil, nil)
	descScanWindow = prometheus.NewDesc(namespace+"_latest_scan_window_seconds",
		"Length of the latest scan's traffic window.", nil, nil)
	descScanPartial = prometheus.NewDesc(namespace+"_latest_scan_partial",
		"1 when the latest scan is partial (the CDN returned only its top URLs).", nil, nil)
	descBytes = prometheus.NewDesc(namespace+"_latest_scan_bytes",
		"Bytes in the latest scan's window: cdn (all traffic), media, matched (to stored objects), potential_savings.", []string{"kind"}, nil)
	descAssets = prometheus.NewDesc(namespace+"_latest_scan_assets",
		"Assets in the latest scan: matched, opportunities.", []string{"kind"}, nil)
)

func (c *scanCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{descScanTime, descScanWindow, descScanPartial, descBytes, descAssets} {
		ch <- d
	}
}

func (c *scanCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	s, err := c.src.LatestReportableScan(ctx)
	if err != nil || s == nil {
		return // no scan yet (or the database is unavailable): no series
	}
	k := s.Counts
	gauge := func(d *prometheus.Desc, v float64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v, labels...)
	}
	if s.FinishedAt != nil {
		gauge(descScanTime, float64(s.FinishedAt.Unix()))
	}
	gauge(descScanWindow, s.Window.Duration().Seconds())
	partial := 0.0
	if s.Status == models.ScanStatusPartial {
		partial = 1
	}
	gauge(descScanPartial, partial)
	gauge(descBytes, float64(k.BytesDelivered), "cdn")
	gauge(descBytes, float64(k.MediaBytesDelivered), "media")
	gauge(descBytes, float64(k.MatchedTraffic), "matched")
	gauge(descBytes, float64(k.PotentialSavings), "potential_savings")
	gauge(descAssets, float64(k.Assets), "matched")
	gauge(descAssets, float64(k.Opportunities), "opportunities")
}
