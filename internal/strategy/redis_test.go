package strategy

// Unit tests for the Redis admission filter. They use miniredis (an in-memory Redis) and
// a fake inner strategy and loader, so they need neither Docker nor Postgres.

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

type fakeInner struct {
	registerCalls, dropCalls atomic.Int64
	registerErr, dropErr     error
}

func (f *fakeInner) Name() string { return "fake" }
func (f *fakeInner) Register(context.Context, int64, int64) error {
	f.registerCalls.Add(1)
	return f.registerErr
}
func (f *fakeInner) Drop(context.Context, int64, int64) error {
	f.dropCalls.Add(1)
	return f.dropErr
}

type fixture struct {
	mr     *miniredis.Miniredis
	inner  *fakeInner
	r      *Redis
	loads  atomic.Int64
	remain int64
	exists bool
}

func newFixture(t *testing.T, remaining int64) *fixture {
	t.Helper()
	mr := miniredis.RunT(t)
	f := &fixture{mr: mr, inner: &fakeInner{}, remain: remaining, exists: true}
	rdb := redis.NewClient(&redis.Options{
		Addr: mr.Addr(), MaxRetries: -1,
		DialTimeout: 200 * time.Millisecond, ReadTimeout: 200 * time.Millisecond, WriteTimeout: 200 * time.Millisecond,
	})
	t.Cleanup(func() { _ = rdb.Close() })
	load := func(context.Context, int64) (int64, bool, error) {
		f.loads.Add(1)
		return f.remain, f.exists, nil
	}
	f.r = newRedisWith(f.inner, rdb, load, 5*time.Second)
	return f
}

func TestRedisRejectsOnlyWhenNothingRemains(t *testing.T) {
	f := newFixture(t, 2)
	ctx := context.Background()

	for i := 0; i < 2; i++ {
		if err := f.r.Register(ctx, int64(i+1), 1); err != nil {
			t.Fatalf("register %d: %v", i+1, err)
		}
	}
	// Remaining is now 0: Redis answers "full" without asking Postgres.
	before := f.inner.registerCalls.Load()
	if err := f.r.Register(ctx, 3, 1); !errors.Is(err, ErrSectionFull) {
		t.Fatalf("third register = %v, want ErrSectionFull", err)
	}
	if got := f.inner.registerCalls.Load(); got != before {
		t.Fatalf("inner was called %d more times; Redis should have rejected early", got-before)
	}
}

func TestRedisNeverSaysYesByItself(t *testing.T) {
	// Counter says room is left, but Postgres (the inner strategy) says full. The answer
	// must be "full": only the inner strategy can say yes.
	f := newFixture(t, 5)
	f.inner.registerErr = ErrSectionFull
	if err := f.r.Register(context.Background(), 1, 1); !errors.Is(err, ErrSectionFull) {
		t.Fatalf("register = %v, want ErrSectionFull from inner", err)
	}
	if f.inner.registerCalls.Load() != 1 {
		t.Fatal("request must reach the inner strategy when the counter is positive")
	}
	// A failed registration must not move the counter.
	if got, _ := f.mr.Get(counterKey(1)); got != "5" {
		t.Fatalf("counter = %q after a failed register, want 5", got)
	}
}

func TestRedisDropIncrementsImmediately(t *testing.T) {
	f := newFixture(t, 1)
	ctx := context.Background()
	if err := f.r.Register(ctx, 1, 1); err != nil { // remaining 1 -> 0
		t.Fatal(err)
	}
	if err := f.r.Register(ctx, 2, 1); !errors.Is(err, ErrSectionFull) {
		t.Fatalf("want ErrSectionFull, got %v", err)
	}
	if err := f.r.Drop(ctx, 1, 1); err != nil { // remaining 0 -> 1, no waiting for a resync
		t.Fatal(err)
	}
	if err := f.r.Register(ctx, 2, 1); err != nil {
		t.Fatalf("register after drop = %v, want success", err)
	}
}

func TestRedisFailedDropDoesNotMoveCounter(t *testing.T) {
	f := newFixture(t, 3)
	f.inner.dropErr = ErrNotEnrolled
	ctx := context.Background()
	_ = f.r.Register(ctx, 1, 1) // loads the counter (3) and takes a seat (2)
	if err := f.r.Drop(ctx, 9, 1); !errors.Is(err, ErrNotEnrolled) {
		t.Fatalf("drop = %v, want ErrNotEnrolled", err)
	}
	if got, _ := f.mr.Get(counterKey(1)); got != "2" {
		t.Fatalf("counter = %q, want 2", got)
	}
}

func TestRedisFailsOpenWhenRedisIsDown(t *testing.T) {
	f := newFixture(t, 0) // even a "full" counter must not matter once Redis is gone
	f.mr.Close()
	ctx := context.Background()
	if err := f.r.Register(ctx, 1, 1); err != nil {
		t.Fatalf("register with Redis down = %v, want it passed through to the inner strategy", err)
	}
	if f.inner.registerCalls.Load() != 1 {
		t.Fatal("request did not reach the inner strategy")
	}
	if err := f.r.Drop(ctx, 1, 1); err != nil {
		t.Fatalf("drop with Redis down = %v", err)
	}
	if f.r.Errors() == 0 {
		t.Fatal("expected swallowed Redis errors to be counted")
	}
}

func TestRedisReloadsAfterTTLAndAfterRestart(t *testing.T) {
	f := newFixture(t, 1)
	ctx := context.Background()
	_ = f.r.Register(ctx, 1, 1) // load 1, take the seat -> 0
	if err := f.r.Register(ctx, 2, 1); !errors.Is(err, ErrSectionFull) {
		t.Fatalf("want ErrSectionFull, got %v", err)
	}

	// Postgres now says two spots are free (say, a waitlist leave the counter missed).
	// After the TTL the key is gone and the counter is rebuilt from Postgres.
	f.remain = 2
	f.mr.FastForward(6 * time.Second)
	if err := f.r.Register(ctx, 2, 1); err != nil {
		t.Fatalf("after TTL reload, register = %v, want success", err)
	}
	if f.loads.Load() != 2 {
		t.Fatalf("loads = %d, want 2 (initial + after TTL)", f.loads.Load())
	}

	// An empty Redis (restart) must not reject everything: it reloads from Postgres.
	f.mr.FlushAll()
	f.remain = 4
	if err := f.r.Register(ctx, 3, 1); err != nil {
		t.Fatalf("after flush, register = %v, want success", err)
	}
}

func TestRedisUnknownSectionGoesToInner(t *testing.T) {
	f := newFixture(t, 0)
	f.exists = false // the loader reports the section does not exist
	f.inner.registerErr = ErrNotFound
	if err := f.r.Register(context.Background(), 1, 99); !errors.Is(err, ErrNotFound) {
		t.Fatalf("register = %v, want ErrNotFound from inner", err)
	}
	if f.inner.registerCalls.Load() != 1 {
		t.Fatal("unknown section must be answered by the inner strategy")
	}
	if _, err := f.mr.Get(counterKey(99)); err == nil {
		t.Fatal("an unknown section must not be cached")
	}
}

func TestStrategyNewRejectsUnknownAndNeedsRedisURL(t *testing.T) {
	if _, err := New("bogus", nil); err == nil {
		t.Fatal("unknown strategy name should be an error")
	}
	t.Setenv("REDIS_URL", "")
	if _, err := New("redis", nil); err == nil {
		t.Fatal("redis strategy without REDIS_URL should be an error")
	}
	if l, err := New("locking", nil); err != nil || l.Name() != "locking" {
		t.Fatalf("locking: %v %v", l, err)
	}
}
