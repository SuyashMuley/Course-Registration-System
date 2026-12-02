package metrics

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/SuyashMuley/Course-Registration-System/internal/strategy"
	"github.com/SuyashMuley/Course-Registration-System/internal/waitlist"
	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func testMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /sections/{id}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /register", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		w.WriteHeader(http.StatusTeapot) // superfluous: must not change the recorded code
	})
	mux.HandleFunc("GET /implicit", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok")) // no WriteHeader: 200
	})
	return mux
}

func serve(h http.Handler, method, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec
}

func TestMiddlewareLabelsByRoutePattern(t *testing.T) {
	m := New()
	h := m.Middleware(testMux())

	for i := 1; i <= 3; i++ {
		serve(h, "GET", fmt.Sprintf("/sections/%d", i))
	}
	serve(h, "POST", "/register")
	serve(h, "GET", "/implicit")
	serve(h, "GET", "/nope")

	cases := []struct {
		route, method, code string
		want                float64
	}{
		{"/sections/{id}", "GET", "200", 3}, // one series, not one per section id
		{"/register", "POST", "409", 1},
		{"/implicit", "GET", "200", 1},
		{"unmatched", "GET", "404", 1},
	}
	for _, c := range cases {
		got := testutil.ToFloat64(m.requests.WithLabelValues(c.route, c.method, c.code))
		if got != c.want {
			t.Errorf("requests{%s %s %s} = %v, want %v", c.route, c.method, c.code, got, c.want)
		}
	}
	if n := testutil.CollectAndCount(m.requests); n != len(cases) {
		t.Errorf("%d request series, want %d", n, len(cases))
	}
	if n := testutil.CollectAndCount(m.duration); n != len(cases) {
		t.Errorf("%d duration series, want %d", n, len(cases))
	}
	if got := testutil.ToFloat64(m.inFlight); got != 0 {
		t.Errorf("in flight = %v after all requests finished, want 0", got)
	}
}

func TestMetricsEndpoint(t *testing.T) {
	m := New()
	h := m.Middleware(testMux())
	serve(h, "GET", "/sections/1")

	rec := serve(h, "GET", Path)
	body, _ := io.ReadAll(rec.Body)
	if rec.Code != http.StatusOK {
		t.Fatalf("/metrics = %d", rec.Code)
	}
	for _, want := range []string{
		`crs_http_requests_total{code="200",method="GET",route="/sections/{id}"} 1`,
		"crs_http_request_duration_seconds_bucket",
		"go_goroutines",
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("/metrics output is missing %q", want)
		}
	}
	// Scrapes are not counted as API traffic.
	if strings.Contains(string(body), `route="/metrics"`) || strings.Contains(string(body), `route="unmatched"`) {
		t.Error("/metrics scrape was recorded as a request")
	}
}

type fakeStrategy struct{ err error }

func (f fakeStrategy) Name() string                                 { return "fake" }
func (f fakeStrategy) Register(context.Context, int64, int64) error { return f.err }
func (f fakeStrategy) Drop(context.Context, int64, int64) error     { return f.err }

func TestInstrumentStrategyOutcomes(t *testing.T) {
	m := New()
	cases := []struct {
		err  error
		want string
	}{
		{nil, "ok"},
		{strategy.ErrSectionFull, "full"},
		{fmt.Errorf("wrapped: %w", strategy.ErrAlreadyEnrolled), "already_enrolled"},
		{strategy.ErrNotEnrolled, "not_enrolled"},
		{strategy.ErrNotFound, "not_found"},
		{context.DeadlineExceeded, "canceled"},
		{errors.New("connection reset"), "error"},
	}
	for _, c := range cases {
		s := m.InstrumentStrategy(fakeStrategy{err: c.err})
		if s.Name() != "fake" {
			t.Fatalf("wrapper name = %q", s.Name())
		}
		if err := s.Register(context.Background(), 1, 1); !errors.Is(err, c.err) {
			t.Fatalf("wrapper changed the error: %v", err)
		}
		if got := testutil.ToFloat64(m.seatOps.WithLabelValues("fake", "register", c.want)); got != 1 {
			t.Errorf("outcome %q count = %v, want 1", c.want, got)
		}
	}
	_ = m.InstrumentStrategy(fakeStrategy{}).Drop(context.Background(), 1, 1)
	if got := testutil.ToFloat64(m.seatOps.WithLabelValues("fake", "drop", "ok")); got != 1 {
		t.Errorf("drop ok = %v, want 1", got)
	}
}

// closingStrategy looks like the redis strategy: it holds a connection and has counters.
type closingStrategy struct {
	fakeStrategy
	closed *bool
}

func (c closingStrategy) Close() error               { *c.closed = true; return nil }
func (c closingStrategy) Counters() map[string]int64 { return map[string]int64{"early_rejections": 7} }

// main.go type-asserts the strategy to io.Closer and strategy.CounterSource. Wrapping must
// keep those methods when the inner strategy has them, and must not invent them otherwise.
func TestInstrumentStrategyForwardsOptionalInterfaces(t *testing.T) {
	m := New()
	closed := false
	s := m.InstrumentStrategy(closingStrategy{closed: &closed})

	c, ok := s.(io.Closer)
	if !ok {
		t.Fatal("wrapper hides Close")
	}
	if err := c.Close(); err != nil || !closed {
		t.Fatalf("Close not forwarded (err=%v, closed=%v)", err, closed)
	}
	cs, ok := s.(strategy.CounterSource)
	if !ok {
		t.Fatal("wrapper hides Counters")
	}
	if got := cs.Counters()["early_rejections"]; got != 7 {
		t.Fatalf("Counters not forwarded: early_rejections = %d", got)
	}
	if err := s.Register(context.Background(), 1, 1); err != nil {
		t.Fatal(err)
	}
	if got := testutil.ToFloat64(m.seatOps.WithLabelValues("fake", "register", "ok")); got != 1 {
		t.Errorf("forwarding wrapper did not record metrics: %v", got)
	}

	// Registering the wrapped strategy (as main.go does) exports its counters.
	if err := m.RegisterStrategyCounters(s); err != nil {
		t.Fatal(err)
	}
	want := `
# HELP crs_strategy_events_total Events counted inside the seat strategy, e.g. redis early_rejections, passed_to_postgres, redis_errors, breaker_skipped, breaker_opens, counter_loads.
# TYPE crs_strategy_events_total counter
crs_strategy_events_total{event="early_rejections",strategy="fake"} 7
`
	if err := testutil.GatherAndCompare(m.reg, strings.NewReader(want), "crs_strategy_events_total"); err != nil {
		t.Error(err)
	}

	plain := m.InstrumentStrategy(fakeStrategy{})
	if err := m.RegisterStrategyCounters(plain); err != nil {
		t.Errorf("plain strategy: %v", err)
	}
	if _, ok := plain.(io.Closer); ok {
		t.Error("plain strategy gained a Close method")
	}
	if _, ok := plain.(strategy.CounterSource); ok {
		t.Error("plain strategy gained a Counters method")
	}
}

type fakeStats struct{}

func (fakeStats) MaxConns() int32                { return 20 }
func (fakeStats) TotalConns() int32              { return 12 }
func (fakeStats) AcquiredConns() int32           { return 9 }
func (fakeStats) IdleConns() int32               { return 3 }
func (fakeStats) ConstructingConns() int32       { return 0 }
func (fakeStats) AcquireCount() int64            { return 500 }
func (fakeStats) EmptyAcquireCount() int64       { return 40 }
func (fakeStats) CanceledAcquireCount() int64    { return 2 }
func (fakeStats) AcquireDuration() time.Duration { return 1500 * time.Millisecond }

func TestPoolCollector(t *testing.T) {
	c := newPoolCollector(func() PoolStats { return fakeStats{} })
	want := `
# HELP crs_db_pool_acquired_conns Connections in use by a request.
# TYPE crs_db_pool_acquired_conns gauge
crs_db_pool_acquired_conns 9
# HELP crs_db_pool_acquire_wait_seconds_total Total time spent waiting for a connection.
# TYPE crs_db_pool_acquire_wait_seconds_total counter
crs_db_pool_acquire_wait_seconds_total 1.5
# HELP crs_db_pool_max_conns Maximum pool size (DB_MAX_CONNS).
# TYPE crs_db_pool_max_conns gauge
crs_db_pool_max_conns 20
`
	err := testutil.CollectAndCompare(c, strings.NewReader(want),
		"crs_db_pool_acquired_conns", "crs_db_pool_acquire_wait_seconds_total", "crs_db_pool_max_conns")
	if err != nil {
		t.Fatal(err)
	}
	if n := testutil.CollectAndCount(c); n != 9 {
		t.Fatalf("%d pool metrics, want 9", n)
	}
	if problems, err := testutil.CollectAndLint(c); err != nil || len(problems) != 0 {
		t.Fatalf("lint: %v %v", problems, err)
	}
}

type fakeWaitlist struct{ err error }

func (f fakeWaitlist) Join(context.Context, int64, int64) (int, error)     { return 3, f.err }
func (f fakeWaitlist) Leave(context.Context, int64, int64) error           { return f.err }
func (f fakeWaitlist) Position(context.Context, int64, int64) (int, error) { return 2, f.err }
func (f fakeWaitlist) Info(_ context.Context, id int64) (waitlist.Info, error) {
	return waitlist.Info{SectionID: id, Length: 4, Cap: 5}, f.err
}

func TestInstrumentWaitlistOutcomes(t *testing.T) {
	m := New()
	cases := []struct {
		err  error
		want string
	}{
		{nil, "ok"},
		{waitlist.ErrSeatsAvailable, "seats_available"},
		{waitlist.ErrAlreadyEnrolled, "already_enrolled"},
		{fmt.Errorf("wrapped: %w", waitlist.ErrAlreadyWaitlisted), "already_waitlisted"},
		{waitlist.ErrWaitlistFull, "waitlist_full"},
		{waitlist.ErrNotWaitlisted, "not_waitlisted"},
		{waitlist.ErrNotFound, "not_found"},
		{context.Canceled, "canceled"},
		{errors.New("connection reset"), "error"},
	}
	for _, c := range cases {
		w := m.InstrumentWaitlist(fakeWaitlist{err: c.err})
		if pos, err := w.Join(context.Background(), 1, 1); pos != 3 || !errors.Is(err, c.err) {
			t.Fatalf("wrapper changed Join's result: (%d, %v)", pos, err)
		}
		if got := testutil.ToFloat64(m.waitlistOps.WithLabelValues("join", c.want)); got != 1 {
			t.Errorf("join outcome %q count = %v, want 1", c.want, got)
		}
	}
	w := m.InstrumentWaitlist(fakeWaitlist{})
	_ = w.Leave(context.Background(), 1, 1)
	_, _ = w.Position(context.Background(), 1, 1)
	if info, _ := w.Info(context.Background(), 7); info.SectionID != 7 || info.Length != 4 {
		t.Fatalf("wrapper changed Info: %+v", info)
	}
	for _, op := range []string{"leave", "position", "info"} {
		if got := testutil.ToFloat64(m.waitlistOps.WithLabelValues(op, "ok")); got != 1 {
			t.Errorf("%s ok = %v, want 1", op, got)
		}
	}
	if got := testutil.CollectAndCount(m.waitlistDuration); got != 4 {
		t.Errorf("duration series = %d, want 4 (one per op)", got)
	}
}

// promotingStrategy stands in for atomic/locking: its Drop promotes students the way
// waitlist.PromoteNext does, by adding them to the context's Recorder, then returns err
// (an error means the transaction rolled back).
type promotingStrategy struct {
	fakeStrategy
	promote []time.Duration
	dropErr error
}

func (p promotingStrategy) Drop(ctx context.Context, _, sectionID int64) error {
	if rec := waitlist.RecorderFrom(ctx); rec != nil {
		for i, w := range p.promote {
			rec.Add(waitlist.Promotion{SectionID: sectionID, StudentID: int64(100 + i), Waited: w})
		}
	}
	return p.dropErr
}

func TestDropCountsPromotionsOnlyWhenCommitted(t *testing.T) {
	m := New()
	ok := m.InstrumentStrategy(promotingStrategy{promote: []time.Duration{2 * time.Second, 40 * time.Second}})
	if err := ok.Drop(context.Background(), 1, 1); err != nil {
		t.Fatal(err)
	}
	if got := testutil.ToFloat64(m.promotions.WithLabelValues("fake")); got != 2 {
		t.Fatalf("promotions = %v, want 2", got)
	}

	// The transaction rolled back: its promotions never happened and must not be counted.
	failed := m.InstrumentStrategy(promotingStrategy{promote: []time.Duration{time.Second}, dropErr: errors.New("commit failed")})
	if err := failed.Drop(context.Background(), 1, 1); err == nil {
		t.Fatal("want the drop error back")
	}
	if got := testutil.ToFloat64(m.promotions.WithLabelValues("fake")); got != 2 {
		t.Fatalf("promotions after a rolled-back drop = %v, want still 2", got)
	}

	want := `
# HELP crs_waitlist_promotion_wait_seconds How long a promoted student had been on the waitlist (database clock).
# TYPE crs_waitlist_promotion_wait_seconds histogram
crs_waitlist_promotion_wait_seconds_bucket{le="0.1"} 0
crs_waitlist_promotion_wait_seconds_bucket{le="0.5"} 0
crs_waitlist_promotion_wait_seconds_bucket{le="1"} 0
crs_waitlist_promotion_wait_seconds_bucket{le="2.5"} 1
crs_waitlist_promotion_wait_seconds_bucket{le="5"} 1
crs_waitlist_promotion_wait_seconds_bucket{le="10"} 1
crs_waitlist_promotion_wait_seconds_bucket{le="30"} 1
crs_waitlist_promotion_wait_seconds_bucket{le="60"} 2
crs_waitlist_promotion_wait_seconds_bucket{le="120"} 2
crs_waitlist_promotion_wait_seconds_bucket{le="300"} 2
crs_waitlist_promotion_wait_seconds_bucket{le="600"} 2
crs_waitlist_promotion_wait_seconds_bucket{le="1800"} 2
crs_waitlist_promotion_wait_seconds_bucket{le="3600"} 2
crs_waitlist_promotion_wait_seconds_bucket{le="+Inf"} 2
crs_waitlist_promotion_wait_seconds_sum 42
crs_waitlist_promotion_wait_seconds_count 2
`
	if err := testutil.CollectAndCompare(m.promotionWait, strings.NewReader(want)); err != nil {
		t.Error(err)
	}
}

type fakeRow struct {
	n   int64
	err error
}

func (r fakeRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	*dest[0].(*int64) = r.n
	return nil
}

type fakeQuerier struct{ row fakeRow }

func (q fakeQuerier) QueryRow(context.Context, string, ...any) pgx.Row { return q.row }

func TestWaitlistSize(t *testing.T) {
	m := New()
	if err := m.RegisterWaitlistSize(fakeQuerier{fakeRow{n: 17}}); err != nil {
		t.Fatal(err)
	}
	want := `
# HELP crs_waitlist_entries Students currently on a waitlist, across all sections (database-wide; same on every instance).
# TYPE crs_waitlist_entries gauge
crs_waitlist_entries 17
`
	if err := testutil.GatherAndCompare(m.reg, strings.NewReader(want), "crs_waitlist_entries"); err != nil {
		t.Error(err)
	}

	// A failing query leaves the metric out; the rest of the scrape still works.
	down := New()
	if err := down.RegisterWaitlistSize(fakeQuerier{fakeRow{err: errors.New("database down")}}); err != nil {
		t.Fatal(err)
	}
	if n, err := testutil.GatherAndCount(down.reg, "crs_waitlist_entries"); err != nil || n != 0 {
		t.Fatalf("with the database down: %d series, err %v; want 0, nil", n, err)
	}
	if n, _ := testutil.GatherAndCount(down.reg, "go_goroutines"); n != 1 {
		t.Fatal("a failing waitlist query broke the rest of the scrape")
	}
}

// Series exist at zero before the first event, so a burst before the first scrape still
// shows up in rate(). Every outcome the mappers can return must be in the pre-created lists.
func TestSeriesStartAtZero(t *testing.T) {
	m := New()
	m.InstrumentStrategy(fakeStrategy{})
	m.InstrumentWaitlist(fakeWaitlist{})

	if got, want := testutil.CollectAndCount(m.seatOps), 2*len(seatOutcomes); got != want {
		t.Errorf("seat operation series = %d, want %d", got, want)
	}
	if got, want := testutil.CollectAndCount(m.waitlistOps), len(waitlistOps)*len(waitlistOutcomes); got != want {
		t.Errorf("waitlist operation series = %d, want %d", got, want)
	}
	if got := testutil.ToFloat64(m.promotions.WithLabelValues("fake")); got != 0 {
		t.Errorf("promotions = %v, want a zero series", got)
	}

	in := func(list []string, s string) bool {
		for _, x := range list {
			if x == s {
				return true
			}
		}
		return false
	}
	for _, err := range []error{nil, strategy.ErrSectionFull, strategy.ErrAlreadyEnrolled,
		strategy.ErrNotEnrolled, strategy.ErrNotFound, context.Canceled, errors.New("x")} {
		if o := outcome(err); !in(seatOutcomes, o) {
			t.Errorf("seat outcome %q is not pre-created", o)
		}
	}
	for _, err := range []error{nil, waitlist.ErrSeatsAvailable, waitlist.ErrAlreadyEnrolled,
		waitlist.ErrAlreadyWaitlisted, waitlist.ErrWaitlistFull, waitlist.ErrNotWaitlisted,
		waitlist.ErrNotFound, context.Canceled, errors.New("x")} {
		if o := waitlistOutcome(err); !in(waitlistOutcomes, o) {
			t.Errorf("waitlist outcome %q is not pre-created", o)
		}
	}
}
