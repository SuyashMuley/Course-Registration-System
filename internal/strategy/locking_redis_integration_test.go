package strategy_test

// Integration tests for the locking strategy, the Redis admission filter, and waitlist
// promotion through Drop. They need a real Postgres (TEST_DATABASE_URL, see
// strategy_integration_test.go). Redis is simulated in memory with miniredis.

import (
	"errors"
	"testing"
	"time"

	"github.com/SuyashMuley/Course-Registration-System/internal/strategy"
	"github.com/SuyashMuley/Course-Registration-System/internal/waitlist"
	"github.com/alicebob/miniredis/v2"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

func newRedisStrategy(t *testing.T, pool *pgxpool.Pool) (*strategy.Redis, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	return strategy.NewRedis(pool, rdb, 5*time.Second), mr
}

// The locking strategy must never exceed capacity, no matter how many requests race.
func TestLockingNeverOverEnrolls(t *testing.T) {
	pool, ctx := setup(t)
	ok, _ := hammer(ctx, strategy.NewLocking(pool))
	col, rows := counts(t, ctx, pool)
	t.Logf("locking: %d succeeded, enrolled=%d, enrollment rows=%d (capacity %d)", ok, col, rows, capacity)
	if col != capacity || rows != capacity || ok != capacity {
		t.Fatalf("want exactly %d enrolled; got succeeded=%d enrolled=%d rows=%d", capacity, ok, col, rows)
	}
}

// With Redis in front, Postgres must still end at exactly capacity, and Redis should have
// turned most of the late requests away without a database round trip.
func TestRedisNeverOverEnrolls(t *testing.T) {
	pool, ctx := setup(t)
	s, mr := newRedisStrategy(t, pool)
	ok, full := hammer(ctx, s)
	col, rows := counts(t, ctx, pool)
	t.Logf("redis: %d succeeded, %d full, enrolled=%d, rows=%d (capacity %d)", ok, full, col, rows, capacity)
	if col != capacity || rows != capacity || ok != capacity {
		t.Fatalf("want exactly %d enrolled; got succeeded=%d enrolled=%d rows=%d", capacity, ok, col, rows)
	}
	if got, _ := mr.Get("crs:seats_left:1"); got != "0" {
		t.Fatalf("counter = %q after the section filled, want 0", got)
	}
}

func TestLockingDuplicateAndDrop(t *testing.T) {
	pool, ctx := setup(t)
	s := strategy.NewLocking(pool)

	if err := s.Register(ctx, 1, 1); err != nil {
		t.Fatalf("first register: %v", err)
	}
	if err := s.Register(ctx, 1, 1); !errors.Is(err, strategy.ErrAlreadyEnrolled) {
		t.Fatalf("duplicate register = %v, want ErrAlreadyEnrolled", err)
	}
	if col, _ := counts(t, ctx, pool); col != 1 { // the failed duplicate must not leak a seat
		t.Fatalf("enrolled = %d after duplicate, want 1", col)
	}
	if err := s.Register(ctx, 1, 999); !errors.Is(err, strategy.ErrNotFound) {
		t.Fatalf("unknown section = %v, want ErrNotFound", err)
	}
	if err := s.Register(ctx, 99999, 1); !errors.Is(err, strategy.ErrNotFound) {
		t.Fatalf("unknown student = %v, want ErrNotFound", err)
	}
	if err := s.Drop(ctx, 1, 1); err != nil {
		t.Fatalf("drop: %v", err)
	}
	if err := s.Drop(ctx, 1, 1); !errors.Is(err, strategy.ErrNotEnrolled) {
		t.Fatalf("second drop = %v, want ErrNotEnrolled", err)
	}
	if err := s.Drop(ctx, 1, 999); !errors.Is(err, strategy.ErrNotEnrolled) {
		t.Fatalf("drop in unknown section = %v, want ErrNotEnrolled", err)
	}
	if col, rows := counts(t, ctx, pool); col != 0 || rows != 0 {
		t.Fatalf("after drop enrolled=%d rows=%d, want 0/0", col, rows)
	}
}

// A drop must hand the freed seat to the first waitlisted student, for every strategy
// that promotes (atomic, locking, and redis wrapping atomic).
func TestDropPromotesWaitlistedStudent(t *testing.T) {
	cases := map[string]func(*testing.T, *pgxpool.Pool) strategy.SeatStrategy{
		"atomic":  func(_ *testing.T, p *pgxpool.Pool) strategy.SeatStrategy { return strategy.NewAtomic(p) },
		"locking": func(_ *testing.T, p *pgxpool.Pool) strategy.SeatStrategy { return strategy.NewLocking(p) },
		"redis": func(t *testing.T, p *pgxpool.Pool) strategy.SeatStrategy {
			s, _ := newRedisStrategy(t, p)
			return s
		},
	}
	for name, mk := range cases {
		t.Run(name, func(t *testing.T) {
			pool, ctx := setup(t)
			if _, err := pool.Exec(ctx, `UPDATE sections SET waitlist_cap = 5 WHERE id = 1`); err != nil {
				t.Fatal(err)
			}
			s := mk(t, pool)
			wl := waitlist.New(pool)

			for id := int64(1); id <= capacity; id++ { // fill the section
				if err := s.Register(ctx, id, 1); err != nil {
					t.Fatalf("register %d: %v", id, err)
				}
			}
			for id := int64(11); id <= 13; id++ { // three students queue up, in order
				if _, err := wl.Join(ctx, id, 1); err != nil {
					t.Fatalf("join %d: %v", id, err)
				}
			}

			if err := s.Drop(ctx, 1, 1); err != nil {
				t.Fatalf("drop: %v", err)
			}
			var enrolled11 bool
			if err := pool.QueryRow(ctx,
				`SELECT EXISTS (SELECT 1 FROM enrollments WHERE student_id = 11 AND section_id = 1)`,
			).Scan(&enrolled11); err != nil {
				t.Fatal(err)
			}
			if !enrolled11 {
				t.Fatal("student 11 (first in line) was not promoted")
			}
			if col, rows := counts(t, ctx, pool); col != capacity || rows != capacity {
				t.Fatalf("after drop+promote enrolled=%d rows=%d, want %d/%d", col, rows, capacity, capacity)
			}
			if pos, err := wl.Position(ctx, 12, 1); err != nil || pos != 1 {
				t.Fatalf("student 12 position = %d, %v; want 1", pos, err)
			}
		})
	}
}

// Regression test: open waitlist space must NOT stop Redis from rejecting register requests
// for a full section. (An earlier version counted waitlist spots, so with any waitlist
// capacity the filter almost never rejected anything and its benefit disappeared.)
func TestRedisRejectsEarlyEvenWhenWaitlistHasRoom(t *testing.T) {
	pool, ctx := setup(t)
	if _, err := pool.Exec(ctx, `UPDATE sections SET waitlist_cap = 50 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	s, mr := newRedisStrategy(t, pool)
	ok, full := hammer(ctx, s)
	col, rows := counts(t, ctx, pool)
	c := s.Counters()
	t.Logf("redis with waitlist room: %d succeeded, %d full, early rejections %d, passed to postgres %d",
		ok, full, c["early_rejections"], c["passed_to_postgres"])
	if col != capacity || rows != capacity || ok != capacity {
		t.Fatalf("want exactly %d enrolled; got succeeded=%d enrolled=%d rows=%d", capacity, ok, col, rows)
	}
	if got, _ := mr.Get("crs:seats_left:1"); got != "0" {
		t.Fatalf("seat counter = %q, want 0 once the section is full", got)
	}
	// The burst itself proves little about early rejections: all 200 requests read the counter
	// before the first seat is taken, so most pass through. Once the section is full the
	// counter is 0, and from then on EVERY register must be turned away by Redis alone, even
	// though the waitlist has room.
	before := c["early_rejections"]
	for i := int64(0); i < 20; i++ {
		if err := s.Register(ctx, 150+i, 1); !errors.Is(err, strategy.ErrSectionFull) {
			t.Fatalf("register on a full section = %v, want ErrSectionFull", err)
		}
	}
	if got := s.Counters()["early_rejections"]; got != before+20 {
		t.Fatalf("early rejections rose by %d, want 20: waitlist room must not count as a seat", got-before)
	}
}
