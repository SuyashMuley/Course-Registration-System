// Command server runs the course registration API.
//
// Configuration (environment variables):
//
//	DATABASE_URL   required, e.g. postgres://user:pass@localhost:5432/registration
//	STRATEGY       "atomic" (default), "naive" (the E1 failure baseline), "locking", or "redis"
//	REDIS_URL      required for STRATEGY=redis, e.g. redis://localhost:6379/0
//	REDIS_COUNTER_TTL  optional, default 5s (how long a Redis seat counter lives)
//	REDIS_BREAKER_COOLDOWN  optional, default 5s (how long to skip a failing Redis)
//	PORT           listen port, default 8080
//	DB_MAX_CONNS   connection pool size, default 20
//
// Owner: Suyash.
package main

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/SuyashMuley/Course-Registration-System/internal/api"
	"github.com/SuyashMuley/Course-Registration-System/internal/db"
	"github.com/SuyashMuley/Course-Registration-System/internal/metrics"
	"github.com/SuyashMuley/Course-Registration-System/internal/strategy"
	"github.com/SuyashMuley/Course-Registration-System/internal/waitlist"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := db.ConfigFromEnv()
	if err != nil {
		log.Fatal(err)
	}
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		log.Fatal(err)
	}
	defer pool.Close()

	name := os.Getenv("STRATEGY")
	if name == "" {
		name = "atomic"
	}
	strat, err := strategy.New(name, pool)
	if err != nil {
		log.Fatal(err)
	}
	// The wrapper forwards Close and Counters, so the checks below still see them.
	strat = metrics.InstrumentStrategy(strat)
	if err := metrics.RegisterPool(pool); err != nil {
		log.Fatal(err)
	}
	if err := metrics.RegisterStrategyCounters(strat); err != nil { // redis early rejections, breaker, ...
		log.Fatal(err)
	}
	wl := metrics.InstrumentWaitlist(waitlist.New(pool))
	if err := metrics.RegisterWaitlistSize(pool); err != nil {
		log.Fatal(err)
	}
	if c, ok := strat.(io.Closer); ok { // the redis strategy holds a connection
		defer c.Close()
	}

	addr := ":8080"
	if p := os.Getenv("PORT"); p != "" {
		addr = ":" + p
	}

	srv := &http.Server{
		Addr: addr,
		// metrics.Middleware records request metrics and serves GET /metrics.
		Handler:           metrics.Middleware(api.NewServer(strat, api.PGSections{Pool: pool}, wl).WithReadiness(pool).Routes()),
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	log.Printf("listening on %s (strategy=%s, max_conns=%d)", addr, strat.Name(), cfg.MaxConns)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	// Strategy counters (for example Redis early rejections) are handy in load-test logs.
	if c, ok := strat.(strategy.CounterSource); ok {
		log.Printf("strategy counters at shutdown: %v", c.Counters())
	}
}
