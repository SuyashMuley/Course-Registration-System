// Package metrics exposes Prometheus metrics for the registration service at /metrics.
//
// Owner: Sameep.
//
// What is measured (all names start with crs_):
//
//	HTTP          requests by route/method/status code, latency histogram, in-flight requests
//	Seat ops      register/drop outcomes per strategy (ok, full, already_enrolled, ...) and
//	              their latency; "full" and "already_enrolled" are the seat conflicts
//	DB pool       pgxpool usage: connections in use / idle / max, acquires that had to
//	              wait for a free connection, and total wait time (the E2 scaling limit)
//	Strategy      counters the strategy keeps itself (redis: early rejections, requests
//	              passed to Postgres, Redis errors, circuit-breaker skips/opens) (E3, E5)
//	Waitlist      join/leave/position/info outcomes and latency; promotions on drop (only
//	              counted once the drop commits) and how long the promoted student waited;
//	              students currently waitlisted, read from Postgres on each scrape
//
// Plus the standard Go runtime and process metrics. Prometheus adds the instance label,
// so per-instance numbers come for free when several app servers run behind the ALB.
package metrics

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/SuyashMuley/Course-Registration-System/internal/strategy"
	"github.com/SuyashMuley/Course-Registration-System/internal/waitlist"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Path is where the metrics are served. Requests to it are not counted themselves.
const Path = "/metrics"

// latencyBuckets cover a ~1 ms single-statement seat claim up to multi-second queueing
// under overload (seconds).
var latencyBuckets = []float64{.001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10}

// Metrics owns a registry and the service's collectors. Most code uses the package-level
// functions, which act on Default; tests create their own with New.
type Metrics struct {
	reg *prometheus.Registry

	requests *prometheus.CounterVec
	duration *prometheus.HistogramVec
	inFlight prometheus.Gauge

	seatOps      *prometheus.CounterVec
	seatDuration *prometheus.HistogramVec

	waitlistOps      *prometheus.CounterVec
	waitlistDuration *prometheus.HistogramVec
	promotions       *prometheus.CounterVec
	promotionWait    prometheus.Histogram
}

// waitBuckets cover a student promoted within a load test (seconds) up to one who waited
// an hour or more (seconds).
var waitBuckets = []float64{.1, .5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600, 1800, 3600}

// New creates a registry with the service metrics and the Go runtime/process collectors.
func New() *Metrics {
	m := &Metrics{
		reg: prometheus.NewRegistry(),
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "crs_http_requests_total",
			Help: "HTTP requests by route pattern, method and status code.",
		}, []string{"route", "method", "code"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "crs_http_request_duration_seconds",
			Help:    "HTTP request latency by route pattern and method.",
			Buckets: latencyBuckets,
		}, []string{"route", "method"}),
		inFlight: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "crs_http_requests_in_flight",
			Help: "HTTP requests currently being served.",
		}),
		seatOps: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "crs_seat_operations_total",
			Help: "Seat operations by strategy, operation (register, drop) and outcome.",
		}, []string{"strategy", "op", "outcome"}),
		seatDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "crs_seat_operation_duration_seconds",
			Help:    "Time spent in the seat strategy (database work only, no HTTP).",
			Buckets: latencyBuckets,
		}, []string{"strategy", "op"}),
		waitlistOps: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "crs_waitlist_operations_total",
			Help: "Waitlist operations by operation (join, leave, position, info) and outcome.",
		}, []string{"op", "outcome"}),
		waitlistDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "crs_waitlist_operation_duration_seconds",
			Help:    "Time spent in the waitlist store (database work only, no HTTP).",
			Buckets: latencyBuckets,
		}, []string{"op"}),
		promotions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "crs_waitlist_promotions_total",
			Help: "Students promoted from the waitlist into a freed seat, counted when the drop commits.",
		}, []string{"strategy"}),
		promotionWait: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "crs_waitlist_promotion_wait_seconds",
			Help:    "How long a promoted student had been on the waitlist (database clock).",
			Buckets: waitBuckets,
		}),
	}
	m.reg.MustRegister(
		m.requests, m.duration, m.inFlight, m.seatOps, m.seatDuration,
		m.waitlistOps, m.waitlistDuration, m.promotions, m.promotionWait,
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	return m
}

// Default is the registry served by the package-level Middleware.
var Default = New()

// Middleware records HTTP metrics for next and serves /metrics from Default.
func Middleware(next http.Handler) http.Handler { return Default.Middleware(next) }

// InstrumentStrategy wraps s so Default records seat-operation outcomes and latency.
func InstrumentStrategy(s strategy.SeatStrategy) strategy.SeatStrategy {
	return Default.InstrumentStrategy(s)
}

// RegisterPool exports pool statistics through Default.
func RegisterPool(pool *pgxpool.Pool) error { return Default.RegisterPool(pool) }

// InstrumentWaitlist wraps a waitlist store so Default records its outcomes and latency.
func InstrumentWaitlist(s WaitlistStore) WaitlistStore { return Default.InstrumentWaitlist(s) }

// RegisterWaitlistSize exports the number of waitlisted students through Default.
func RegisterWaitlistSize(q RowQuerier) error { return Default.RegisterWaitlistSize(q) }

// RegisterStrategyCounters exports a strategy's own counters (if any) through Default.
func RegisterStrategyCounters(s strategy.SeatStrategy) error {
	return Default.RegisterStrategyCounters(s)
}

// Handler serves the registry in the Prometheus text format.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{Registry: m.reg})
}

// Middleware records request count, latency and in-flight requests, and answers
// GET /metrics itself so the API router does not need to know about it.
func (m *Metrics) Middleware(next http.Handler) http.Handler {
	metricsHandler := m.Handler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == Path {
			metricsHandler.ServeHTTP(w, r)
			return
		}
		m.inFlight.Inc()
		defer m.inFlight.Dec()

		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
		next.ServeHTTP(rec, r)

		route := routeLabel(r.Pattern)
		m.requests.WithLabelValues(route, r.Method, strconv.Itoa(rec.code)).Inc()
		m.duration.WithLabelValues(route, r.Method).Observe(time.Since(start).Seconds())
	})
}

// routeLabel turns the ServeMux pattern that matched ("POST /register",
// "GET /sections/{id}") into a bounded label ("/register", "/sections/{id}"). Raw paths
// are never used, so /sections/1 ... /sections/99999 do not each create a time series.
// The mux fills in r.Pattern on the request it is given, which is this one.
func routeLabel(pattern string) string {
	if pattern == "" {
		return "unmatched"
	}
	if _, path, ok := strings.Cut(pattern, " "); ok {
		return path
	}
	return pattern
}

type statusRecorder struct {
	http.ResponseWriter
	code        int
	wroteHeader bool
}

func (s *statusRecorder) WriteHeader(code int) {
	if !s.wroteHeader {
		s.code, s.wroteHeader = code, true
	}
	s.ResponseWriter.WriteHeader(code)
}

// Unwrap lets http.ResponseController reach the underlying writer (flush, deadlines).
func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// InstrumentStrategy wraps s; the wrapper has the same Name and behaviour. If s also
// implements io.Closer or strategy.CounterSource (the redis strategy does both), the
// wrapper does too and forwards the calls, so callers' type assertions keep working.
func (m *Metrics) InstrumentStrategy(s strategy.SeatStrategy) strategy.SeatStrategy {
	name := s.Name()
	for _, op := range []string{"register", "drop"} {
		for _, o := range seatOutcomes {
			m.seatOps.WithLabelValues(name, op, o)
		}
		m.seatDuration.WithLabelValues(name, op)
	}
	m.promotions.WithLabelValues(name)
	base := &instrumented{inner: s, m: m}
	closer, isCloser := s.(io.Closer)
	counters, isCounters := s.(strategy.CounterSource)
	switch {
	case isCloser && isCounters:
		return &struct {
			*instrumented
			io.Closer
			strategy.CounterSource
		}{base, closer, counters}
	case isCloser:
		return &struct {
			*instrumented
			io.Closer
		}{base, closer}
	case isCounters:
		return &struct {
			*instrumented
			strategy.CounterSource
		}{base, counters}
	default:
		return base
	}
}

type instrumented struct {
	inner strategy.SeatStrategy
	m     *Metrics
}

func (i *instrumented) Name() string { return i.inner.Name() }

func (i *instrumented) Register(ctx context.Context, studentID, sectionID int64) error {
	start := time.Now()
	err := i.inner.Register(ctx, studentID, sectionID)
	i.observe("register", start, err)
	return err
}

// Drop also counts the waitlist promotions the drop made. They are recorded during the
// transaction and only counted if Drop succeeded, i.e. the transaction committed.
func (i *instrumented) Drop(ctx context.Context, studentID, sectionID int64) error {
	ctx, rec := waitlist.WithRecorder(ctx)
	start := time.Now()
	err := i.inner.Drop(ctx, studentID, sectionID)
	i.observe("drop", start, err)
	if err == nil {
		for _, p := range rec.Promotions() {
			i.m.promotions.WithLabelValues(i.inner.Name()).Inc()
			i.m.promotionWait.Observe(p.Waited.Seconds())
		}
	}
	return err
}

func (i *instrumented) observe(op string, start time.Time, err error) {
	name := i.inner.Name()
	i.m.seatOps.WithLabelValues(name, op, outcome(err)).Inc()
	i.m.seatDuration.WithLabelValues(name, op).Observe(time.Since(start).Seconds())
}

// Every series a wrapper can produce is created at zero when the wrapper is built.
// Prometheus computes rate() and increase() from the difference between samples, so a
// series whose first sample is already 20 (a burst before the first scrape, e.g. E1's
// opening rush) would otherwise never show those 20 events.
var (
	seatOutcomes     = []string{"ok", "full", "already_enrolled", "not_enrolled", "not_found", "canceled", "error"}
	waitlistOps      = []string{"join", "leave", "position", "info"}
	waitlistOutcomes = []string{"ok", "seats_available", "already_enrolled", "already_waitlisted",
		"waitlist_full", "not_waitlisted", "not_found", "canceled", "error"}
)

func outcome(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, strategy.ErrSectionFull):
		return "full"
	case errors.Is(err, strategy.ErrAlreadyEnrolled):
		return "already_enrolled"
	case errors.Is(err, strategy.ErrNotEnrolled):
		return "not_enrolled"
	case errors.Is(err, strategy.ErrNotFound):
		return "not_found"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "canceled"
	default:
		return "error"
	}
}

// RegisterStrategyCounters exports the counters of a strategy that keeps its own (today
// only redis: early rejections, requests passed to Postgres, Redis errors, circuit-breaker
// skips and opens, counter reloads) as crs_strategy_events_total{strategy, event}. The
// values are read fresh on every scrape. Strategies without counters are ignored.
func (m *Metrics) RegisterStrategyCounters(s strategy.SeatStrategy) error {
	src, ok := s.(strategy.CounterSource)
	if !ok {
		return nil
	}
	return m.reg.Register(&strategyCounterCollector{
		strategy: s.Name(),
		src:      src,
		desc: prometheus.NewDesc("crs_strategy_events_total",
			"Events counted inside the seat strategy, e.g. redis early_rejections, "+
				"passed_to_postgres, redis_errors, breaker_skipped, breaker_opens, counter_loads.",
			[]string{"strategy", "event"}, nil),
	})
}

type strategyCounterCollector struct {
	strategy string
	src      strategy.CounterSource
	desc     *prometheus.Desc
}

func (c *strategyCounterCollector) Describe(ch chan<- *prometheus.Desc) { ch <- c.desc }

func (c *strategyCounterCollector) Collect(ch chan<- prometheus.Metric) {
	for event, v := range c.src.Counters() {
		ch <- prometheus.MustNewConstMetric(c.desc, prometheus.CounterValue, float64(v), c.strategy, event)
	}
}

// RegisterPool exports the pool's statistics, read fresh on every scrape.
func (m *Metrics) RegisterPool(pool *pgxpool.Pool) error {
	return m.reg.Register(newPoolCollector(func() PoolStats { return pool.Stat() }))
}

// PoolStats is the part of *pgxpool.Stat the collector reads (an interface so tests can
// fake it).
type PoolStats interface {
	MaxConns() int32
	TotalConns() int32
	AcquiredConns() int32
	IdleConns() int32
	ConstructingConns() int32
	AcquireCount() int64
	EmptyAcquireCount() int64
	CanceledAcquireCount() int64
	AcquireDuration() time.Duration
}

type poolCollector struct {
	stat func() PoolStats

	maxConns, totalConns, acquiredConns, idleConns, constructingConns *prometheus.Desc
	acquires, emptyAcquires, canceledAcquires, acquireWait            *prometheus.Desc
}

func newPoolCollector(stat func() PoolStats) *poolCollector {
	d := func(name, help string) *prometheus.Desc {
		return prometheus.NewDesc("crs_db_pool_"+name, help, nil, nil)
	}
	return &poolCollector{
		stat:              stat,
		maxConns:          d("max_conns", "Maximum pool size (DB_MAX_CONNS)."),
		totalConns:        d("total_conns", "Open connections."),
		acquiredConns:     d("acquired_conns", "Connections in use by a request."),
		idleConns:         d("idle_conns", "Open connections not in use."),
		constructingConns: d("constructing_conns", "Connections being opened."),
		acquires:          d("acquires_total", "Connections handed out."),
		emptyAcquires: d("empty_acquires_total",
			"Acquires that found no idle connection and had to wait or open one; climbs when the pool is the bottleneck."),
		canceledAcquires: d("canceled_acquires_total", "Acquires canceled before a connection was free."),
		acquireWait:      d("acquire_wait_seconds_total", "Total time spent waiting for a connection."),
	}
}

func (c *poolCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{
		c.maxConns, c.totalConns, c.acquiredConns, c.idleConns, c.constructingConns,
		c.acquires, c.emptyAcquires, c.canceledAcquires, c.acquireWait,
	} {
		ch <- d
	}
}

func (c *poolCollector) Collect(ch chan<- prometheus.Metric) {
	s := c.stat()
	gauge := func(d *prometheus.Desc, v float64) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v)
	}
	counter := func(d *prometheus.Desc, v float64) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.CounterValue, v)
	}
	gauge(c.maxConns, float64(s.MaxConns()))
	gauge(c.totalConns, float64(s.TotalConns()))
	gauge(c.acquiredConns, float64(s.AcquiredConns()))
	gauge(c.idleConns, float64(s.IdleConns()))
	gauge(c.constructingConns, float64(s.ConstructingConns()))
	counter(c.acquires, float64(s.AcquireCount()))
	counter(c.emptyAcquires, float64(s.EmptyAcquireCount()))
	counter(c.canceledAcquires, float64(s.CanceledAcquireCount()))
	counter(c.acquireWait, s.AcquireDuration().Seconds())
}

// WaitlistStore is the waitlist backend as the API uses it (api.WaitlistStore has the same
// methods; it is repeated here so this package does not import the API).
type WaitlistStore interface {
	Join(ctx context.Context, studentID, sectionID int64) (int, error)
	Leave(ctx context.Context, studentID, sectionID int64) error
	Position(ctx context.Context, studentID, sectionID int64) (int, error)
	Info(ctx context.Context, sectionID int64) (waitlist.Info, error)
}

// InstrumentWaitlist wraps s; the wrapper returns exactly what s returns.
func (m *Metrics) InstrumentWaitlist(s WaitlistStore) WaitlistStore {
	for _, op := range waitlistOps {
		for _, o := range waitlistOutcomes {
			m.waitlistOps.WithLabelValues(op, o)
		}
		m.waitlistDuration.WithLabelValues(op)
	}
	return &instrumentedWaitlist{inner: s, m: m}
}

type instrumentedWaitlist struct {
	inner WaitlistStore
	m     *Metrics
}

func (w *instrumentedWaitlist) Join(ctx context.Context, studentID, sectionID int64) (int, error) {
	start := time.Now()
	pos, err := w.inner.Join(ctx, studentID, sectionID)
	w.observe("join", start, err)
	return pos, err
}

func (w *instrumentedWaitlist) Leave(ctx context.Context, studentID, sectionID int64) error {
	start := time.Now()
	err := w.inner.Leave(ctx, studentID, sectionID)
	w.observe("leave", start, err)
	return err
}

func (w *instrumentedWaitlist) Position(ctx context.Context, studentID, sectionID int64) (int, error) {
	start := time.Now()
	pos, err := w.inner.Position(ctx, studentID, sectionID)
	w.observe("position", start, err)
	return pos, err
}

func (w *instrumentedWaitlist) Info(ctx context.Context, sectionID int64) (waitlist.Info, error) {
	start := time.Now()
	info, err := w.inner.Info(ctx, sectionID)
	w.observe("info", start, err)
	return info, err
}

func (w *instrumentedWaitlist) observe(op string, start time.Time, err error) {
	w.m.waitlistOps.WithLabelValues(op, waitlistOutcome(err)).Inc()
	w.m.waitlistDuration.WithLabelValues(op).Observe(time.Since(start).Seconds())
}

func waitlistOutcome(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, waitlist.ErrSeatsAvailable):
		return "seats_available"
	case errors.Is(err, waitlist.ErrAlreadyEnrolled):
		return "already_enrolled"
	case errors.Is(err, waitlist.ErrAlreadyWaitlisted):
		return "already_waitlisted"
	case errors.Is(err, waitlist.ErrWaitlistFull):
		return "waitlist_full"
	case errors.Is(err, waitlist.ErrNotWaitlisted):
		return "not_waitlisted"
	case errors.Is(err, waitlist.ErrNotFound):
		return "not_found"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "canceled"
	default:
		return "error"
	}
}

// RowQuerier runs a single-row query. *pgxpool.Pool satisfies it.
type RowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// waitlistSizeTimeout bounds the query so a slow database cannot stall a scrape.
const waitlistSizeTimeout = time.Second

// RegisterWaitlistSize exports crs_waitlist_entries, the number of students on any
// waitlist, read from Postgres on every scrape. Every app instance reports the same
// database-wide value, so dashboards take max() across instances, not sum(). If the query
// fails the metric is left out of that scrape (a gap in the graph) instead of failing it.
func (m *Metrics) RegisterWaitlistSize(q RowQuerier) error {
	return m.reg.Register(&waitlistSizeCollector{
		q: q,
		desc: prometheus.NewDesc("crs_waitlist_entries",
			"Students currently on a waitlist, across all sections (database-wide; same on every instance).",
			nil, nil),
	})
}

type waitlistSizeCollector struct {
	q    RowQuerier
	desc *prometheus.Desc
}

func (c *waitlistSizeCollector) Describe(ch chan<- *prometheus.Desc) { ch <- c.desc }

func (c *waitlistSizeCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), waitlistSizeTimeout)
	defer cancel()
	var n int64
	if err := c.q.QueryRow(ctx, `SELECT count(*) FROM waitlist`).Scan(&n); err != nil {
		return
	}
	ch <- prometheus.MustNewConstMetric(c.desc, prometheus.GaugeValue, float64(n))
}
