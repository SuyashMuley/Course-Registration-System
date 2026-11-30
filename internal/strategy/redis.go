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
// For each section Redis keeps a counter of "remaining" = seats left + waitlist spots
// left. When it reaches zero the section and its waitlist are full, so Redis rejects the
// request immediately and Postgres never sees it. That is what protects the database
// during a spike. Every request Redis lets through is still decided by Postgres (the
// Atomic strategy), so a wrong counter can never break zero over-enrollment:
//
//   - counter too high (it missed a decrement): the request reaches Postgres, which says
//     "full". Harmless, it only costs a database round trip.
//   - counter too low (it missed an increment): Redis wrongly says "full". The student
//     retries. Bounded by the counter TTL, after which it is reloaded from Postgres.
//
// Counter upkeep:
//   - Register succeeds: remaining - 1 (a seat was taken).
//   - Drop succeeds: remaining + 1 immediately. Whether or not the freed seat was given to
//     a waitlisted student, a seat plus a waitlist spot together grew by one.
//   - Waitlist join or leave does not go through this strategy, so it is not tracked
//     here; the TTL reload corrects the counter.
//   - The key has a TTL (default 5 s). A missing key is reloaded from Postgres, which is
//     also what repairs an empty Redis after a restart.
//
// FAIL OPEN: if Redis is down, slow or returns an error, the request goes straight to
// Postgres. Losing Redis costs performance, never correctness.
type Redis struct {
	inner SeatStrategy
	rdb   *redis.Client
	load  RemainingLoader
	ttl   time.Duration
	sf    singleflight.Group

	redisErrors atomic.Int64
	lastLogNano atomic.Int64
}

// RemainingLoader returns seats left plus waitlist spots left for a section.
// ok is false when the section does not exist.
type RemainingLoader func(ctx context.Context, sectionID int64) (remaining int64, ok bool, err error)

const defaultCounterTTL = 5 * time.Second

// NewRedis builds the filter in front of the Atomic strategy, loading counters from pool.
func NewRedis(pool *pgxpool.Pool, rdb *redis.Client, ttl time.Duration) *Redis {
	return newRedisWith(NewAtomic(pool), rdb, pgRemaining(pool), ttl)
}

func newRedisWith(inner SeatStrategy, rdb *redis.Client, load RemainingLoader, ttl time.Duration) *Redis {
	if ttl <= 0 {
		ttl = defaultCounterTTL
	}
	return &Redis{inner: inner, rdb: rdb, load: load, ttl: ttl}
}

func (r *Redis) Name() string { return "redis" }

// Errors returns how many Redis errors were swallowed (each one failed open).
func (r *Redis) Errors() int64 { return r.redisErrors.Load() }

// Close closes the Redis connection. main.go calls it on shutdown.
func (r *Redis) Close() error { return r.rdb.Close() }

func (r *Redis) Register(ctx context.Context, studentID, sectionID int64) error {
	if r.rejectEarly(ctx, sectionID) {
		return ErrSectionFull
	}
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

func counterKey(sectionID int64) string { return fmt.Sprintf("crs:remaining:%d", sectionID) }

// rejectEarly reports whether Redis can already say "full". It returns false (let the
// request through to Postgres) whenever it is unsure.
func (r *Redis) rejectEarly(ctx context.Context, sectionID int64) bool {
	key := counterKey(sectionID)
	val, err := r.rdb.Get(ctx, key).Int64()
	switch {
	case err == nil:
		return val <= 0
	case errors.Is(err, redis.Nil):
		remaining, ok, err := r.loadAndCache(ctx, sectionID, key)
		if err != nil || !ok {
			return false
		}
		return remaining <= 0
	default:
		r.noteError(err)
		return false
	}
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
		remaining, ok, err := r.load(ctx, sectionID)
		if err != nil {
			return nil, err
		}
		if ok {
			if err := r.rdb.SetNX(ctx, key, remaining, r.ttl).Err(); err != nil {
				r.noteError(err)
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
	err := adjustScript.Run(ctx, r.rdb, []string{counterKey(sectionID)}, delta).Err()
	if err != nil && !errors.Is(err, redis.Nil) {
		r.noteError(err)
	}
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

// pgRemaining reads seats left + waitlist spots left for a section from Postgres.
func pgRemaining(pool *pgxpool.Pool) RemainingLoader {
	return func(ctx context.Context, sectionID int64) (int64, bool, error) {
		var remaining int64
		err := pool.QueryRow(ctx, `
			SELECT (capacity - enrolled)
			     + (waitlist_cap - (SELECT count(*) FROM waitlist WHERE section_id = $1))
			  FROM sections WHERE id = $1`, sectionID,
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

	rdb := redis.NewClient(opt)
	pingCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := rdb.Ping(pingCtx).Err(); err != nil {
		log.Printf("warning: cannot reach Redis at startup (%v); the filter will fail open to Postgres", err)
	}
	return NewRedis(pool, rdb, ttl), nil
}
