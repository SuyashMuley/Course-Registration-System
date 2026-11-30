package strategy

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/singleflight"
)

// Redis is the admission filter in front of the Atomic strategy (strategy 4).
//
// THE RULE: Redis may only say NO. Only Postgres can say YES.
//
// For each section Redis keeps a counter of SEATS LEFT. When it reaches zero the section
// is full, so Redis rejects the register request immediately and Postgres never sees it.
// That is what protects the database during a spike. Every request Redis lets through is
// still decided by Postgres (the Atomic strategy), so a wrong counter can never break
// zero over-enrollment:
//
//   - counter too high (it missed a decrement): the request reaches Postgres, which says
//     "full". Harmless, it only costs a database round trip.
//   - counter too low (it missed an increment): Redis wrongly says "full". The student
//     retries. Bounded by the counter TTL, after which it is reloaded from Postgres.
//
// WAITLIST SPACE IS DELIBERATELY NOT COUNTED. /register can never use a waitlist spot
// (joining the waitlist is a separate call), so a full section with an open waitlist must
// still be answered "full" at once. An earlier version also counted open waitlist spots,
// and with any waitlist capacity the filter almost never rejected anything.
//
// Counter upkeep:
//   - Register succeeds: seats left - 1.
//   - Drop succeeds: seats left + 1 immediately. If a waitlisted student was promoted
//     into the freed seat this overcounts by one (the seat is already taken again), which
//     is the safe direction: the request reaches Postgres, which says "full". The TTL
//     reload corrects it. Waitlist joins and leaves do not change seats left.
//   - The key has a TTL (default 5 s). A missing key is reloaded from Postgres, which is
//     also what repairs an empty Redis after a restart.
//
// FAIL OPEN: if Redis is down, slow or returns an error, the request goes straight to
// Postgres. Losing Redis costs performance, never correctness.
//
// CIRCUIT BREAKER: failing open is not free, because every request would still wait for a
// failed Redis call (about 400 ms in our tests). After 5 failures in a row the breaker
// opens and Redis is skipped entirely for a cooldown (default 5 s), so requests go straight
// to Postgres at full speed. After the cooldown exactly one request probes Redis: if it
// works the breaker closes, if not the cooldown starts again.
type Redis struct {
	inner SeatStrategy
	rdb   *redis.Client
	load  SeatsLeftLoader
	ttl   time.Duration
	sf    singleflight.Group
	br    breaker

	redisErrors     atomic.Int64
	lastLogNano     atomic.Int64
	earlyRejections atomic.Int64 // answered "full" by Redis alone
	passedThrough   atomic.Int64 // sent on to Postgres
	breakerSkipped  atomic.Int64 // Redis calls skipped because the breaker was open
	counterLoads    atomic.Int64 // seat counters rebuilt from Postgres
}

const (
	defaultBreakerThreshold = 5
	defaultBreakerCooldown  = 5 * time.Second
)

// breaker is a small circuit breaker around Redis. Zero openUntil means closed.
type breaker struct {
	threshold int64
	cooldown  time.Duration
	failures  atomic.Int64 // consecutive failures; reset by a success
	openUntil atomic.Int64 // unix nanoseconds; 0 = closed
	probing   atomic.Bool  // a half-open probe is in flight
	opens     atomic.Int64 // times the breaker opened or re-opened
}

// allow reports whether a Redis call may be made right now.
func (b *breaker) allow() bool {
	until := b.openUntil.Load()
	if until == 0 {
		return true
	}
	if time.Now().UnixNano() < until {
		return false
	}
	return b.probing.CompareAndSwap(false, true) // cooldown over: let one probe through
}

func (b *breaker) success() {
	b.failures.Store(0)
	b.openUntil.Store(0)
	b.probing.Store(false)
}

func (b *breaker) failure() {
	if b.failures.Add(1) < b.threshold {
		return
	}
	now := time.Now()
	prev := b.openUntil.Swap(now.Add(b.cooldown).UnixNano())
	if prev == 0 || prev <= now.UnixNano() { // newly opened, or a failed probe re-opened it
		b.opens.Add(1)
	}
	b.probing.Store(false)
}

// SeatsLeftLoader returns the number of seats left in a section.
// ok is false when the section does not exist.
type SeatsLeftLoader func(ctx context.Context, sectionID int64) (remaining int64, ok bool, err error)

const defaultCounterTTL = 5 * time.Second

// NewRedis builds the filter in front of the Atomic strategy, loading counters from pool.
func NewRedis(pool *pgxpool.Pool, rdb *redis.Client, ttl time.Duration) *Redis {
	return newRedisWith(NewAtomic(pool), rdb, pgSeatsLeft(pool), ttl)
}

func newRedisWith(inner SeatStrategy, rdb *redis.Client, load SeatsLeftLoader, ttl time.Duration) *Redis {
	if ttl <= 0 {
		ttl = defaultCounterTTL
	}
	r := &Redis{inner: inner, rdb: rdb, load: load, ttl: ttl}
	r.br.threshold = defaultBreakerThreshold
	r.br.cooldown = defaultBreakerCooldown
	return r
}

// WithBreaker sets how many consecutive Redis failures open the circuit breaker and how
// long Redis is skipped afterwards. It returns r so it can be chained.
func (r *Redis) WithBreaker(threshold int, cooldown time.Duration) *Redis {
	if threshold > 0 {
		r.br.threshold = int64(threshold)
	}
	if cooldown > 0 {
		r.br.cooldown = cooldown
	}
	return r
}

// Counters implements CounterSource.
func (r *Redis) Counters() map[string]int64 {
	return map[string]int64{
		"early_rejections":   r.earlyRejections.Load(),
		"passed_to_postgres": r.passedThrough.Load(),
		"redis_errors":       r.redisErrors.Load(),
		"breaker_skipped":    r.breakerSkipped.Load(),
		"breaker_opens":      r.br.opens.Load(),
		"counter_loads":      r.counterLoads.Load(),
	}
}

func (r *Redis) Name() string { return "redis" }

// Errors returns how many Redis errors were swallowed (each one failed open).
func (r *Redis) Errors() int64 { return r.redisErrors.Load() }

// Close closes the Redis connection. main.go calls it on shutdown.
func (r *Redis) Close() error { return r.rdb.Close() }

func (r *Redis) Register(ctx context.Context, studentID, sectionID int64) error {
	if r.rejectEarly(ctx, sectionID) {
		r.earlyRejections.Add(1)
		return ErrSectionFull
	}
	r.passedThrough.Add(1)
	err := r.inner.Register(ctx, studentID, sectionID)
	if err == nil {
		r.adjust(ctx, sectionID, -1)
	}
	return err
}

func (r *Redis) Drop(ctx context.Context, studentID, sectionID int64) error {
	err := r.inner.Drop(ctx, studentID, sectionID)
	if err == nil {
		r.adjust(ctx, sectionID, +1)
	}
	return err
}

func counterKey(sectionID int64) string { return fmt.Sprintf("crs:seats_left:%d", sectionID) }

// rejectEarly reports whether Redis can already say "full". It returns false (let the
// request through to Postgres) whenever it is unsure.
func (r *Redis) rejectEarly(ctx context.Context, sectionID int64) bool {
	if !r.br.allow() {
		r.breakerSkipped.Add(1)
		return false
	}
	key := counterKey(sectionID)
	val, err := r.rdb.Get(ctx, key).Int64()
	switch {
	case err == nil:
		r.br.success()
		return val <= 0
	case errors.Is(err, redis.Nil): // a miss means Redis answered, so Redis is healthy
		r.br.success()
		remaining, ok, err := r.loadAndCache(ctx, sectionID, key)
		if err != nil || !ok {
			return false
		}
		return remaining <= 0
	default:
		r.redisFailed(err)
		return false
	}
}

// redisFailed records a Redis error: it is counted and logged (rate limited) and feeds the
// circuit breaker.
func (r *Redis) redisFailed(err error) {
	r.noteError(err)
	r.br.failure()
}

type loaded struct {
	remaining int64
	ok        bool
}

// loadAndCache reads the counter from Postgres and stores it with a TTL. singleflight
// makes a burst of requests on a cold key share one database read. SET NX keeps a
// concurrent Register/Drop adjustment from being overwritten by an older load.
func (r *Redis) loadAndCache(ctx context.Context, sectionID int64, key string) (int64, bool, error) {
	v, err, _ := r.sf.Do(key, func() (any, error) {
		r.counterLoads.Add(1)
		remaining, ok, err := r.load(ctx, sectionID)
		if err != nil {
			return nil, err
		}
		if ok {
			if err := r.rdb.SetNX(ctx, key, remaining, r.ttl).Err(); err != nil {
				r.redisFailed(err)
			}
		}
		return loaded{remaining, ok}, nil
	})
	if err != nil {
		return 0, false, err
	}
	l := v.(loaded)
	return l.remaining, l.ok, nil
}

// adjustScript changes the counter only if the key exists, so a missing (expired or
// never loaded) key is left for loadAndCache to rebuild from Postgres.
var adjustScript = redis.NewScript(`
if redis.call('EXISTS', KEYS[1]) == 1 then
  return redis.call('INCRBY', KEYS[1], ARGV[1])
end
return nil`)

func (r *Redis) adjust(ctx context.Context, sectionID int64, delta int64) {
	if !r.br.allow() {
		r.breakerSkipped.Add(1)
		return
	}
	err := adjustScript.Run(ctx, r.rdb, []string{counterKey(sectionID)}, delta).Err()
	if err != nil && !errors.Is(err, redis.Nil) {
		r.redisFailed(err)
		return
	}
	r.br.success()
}

// noteError counts a swallowed Redis error and logs at most once every 5 seconds.
func (r *Redis) noteError(err error) {
	if err == nil {
		return
	}
	n := r.redisErrors.Add(1)
	now := time.Now().UnixNano()
	last := r.lastLogNano.Load()
	if now-last > int64(5*time.Second) && r.lastLogNano.CompareAndSwap(last, now) {
		log.Printf("redis admission filter: %v (failing open to Postgres; %d errors so far)", err, n)
	}
}

// pgSeatsLeft reads the seats left in a section from Postgres.
func pgSeatsLeft(pool *pgxpool.Pool) SeatsLeftLoader {
	return func(ctx context.Context, sectionID int64) (int64, bool, error) {
		var remaining int64
		err := pool.QueryRow(ctx, `
			SELECT capacity - enrolled FROM sections WHERE id = $1`, sectionID,
		).Scan(&remaining)
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, false, nil // unknown section: let Atomic answer not-found
		}
		if err != nil {
			return 0, false, err
		}
		return remaining, true, nil
	}
}

// newRedisFromEnv builds the strategy from the environment:
//
//	REDIS_URL          required, e.g. redis://localhost:6379/0
//	REDIS_COUNTER_TTL  optional Go duration, default 5s
//
// A bad URL is a startup error. An unreachable Redis is only a warning, because the
// filter fails open and Redis may simply start after the app.
func newRedisFromEnv(pool *pgxpool.Pool) (*Redis, error) {
	url := os.Getenv("REDIS_URL")
	if url == "" {
		return nil, errors.New("STRATEGY=redis needs REDIS_URL (e.g. redis://localhost:6379/0)")
	}
	opt, err := redis.ParseURL(url)
	if err != nil {
		return nil, fmt.Errorf("parse REDIS_URL: %w", err)
	}
	// Short timeouts and no retries: a dead Redis must not slow every request down.
	opt.DialTimeout = 500 * time.Millisecond
	opt.ReadTimeout = 200 * time.Millisecond
	opt.WriteTimeout = 200 * time.Millisecond
	opt.MaxRetries = -1

	ttl := defaultCounterTTL
	if v := os.Getenv("REDIS_COUNTER_TTL"); v != "" {
		if ttl, err = time.ParseDuration(v); err != nil || ttl <= 0 {
			return nil, fmt.Errorf("REDIS_COUNTER_TTL must be a positive duration, got %q", v)
		}
	}

	cooldown := defaultBreakerCooldown
	if v := os.Getenv("REDIS_BREAKER_COOLDOWN"); v != "" {
		if cooldown, err = time.ParseDuration(v); err != nil || cooldown <= 0 {
			return nil, fmt.Errorf("REDIS_BREAKER_COOLDOWN must be a positive duration, got %q", v)
		}
	}

	rdb := redis.NewClient(opt)
	pingCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := rdb.Ping(pingCtx).Err(); err != nil {
		log.Printf("warning: cannot reach Redis at startup (%v); the filter will fail open to Postgres", err)
	}
	return NewRedis(pool, rdb, ttl).WithBreaker(defaultBreakerThreshold, cooldown), nil
}
