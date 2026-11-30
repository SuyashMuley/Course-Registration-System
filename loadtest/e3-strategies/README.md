# E3: strategy performance

Owner: Suyash.

Goal: compare how the four seat strategies perform under the same load: throughput, latency, lock waits, and whether they stay correct.

| Strategy | What it is | Expected |
|---|---|---|
| `naive` | read, check in Go, then write; no locking | Fast, but **wrong**: over-enrolls. Included only as the reference. |
| `atomic` | one SQL statement claims the seat | Correct, short row lock |
| `locking` | `SELECT ... FOR UPDATE` in a transaction | Correct, more round trips, longer lock |
| `redis` | Redis rejects early when full; Postgres still decides yes | Correct, fewest requests reach Postgres |

## What the load does

Each virtual user is one student, looping: **register** for a section, and if the seat is granted, **drop** it again. The drop keeps seats cycling, so every strategy keeps doing real writes on the same rows for the whole run instead of going quiet once the section is full.

- **Closed loop (default):** `VUS` students run flat out for `DURATION_S`. Shows the throughput each strategy sustains at the same concurrency.
- **Open loop (`RATE=N`):** N iterations per second arrive regardless of how slow the server is. Shows latency at the same offered load.

Two profiles worth running:

| Profile | Command | Why |
|---|---|---|
| **Hot** (worst case) | `loadtest/e3-strategies/run.sh` | 100 students, one section with 10 seats: every request contends for the same row |
| **Spread** (base case) | `SECTIONS=50 HOT=0 loadtest/e3-strategies/run.sh` | requests spread over sections 2..50, so little contention |

## Prerequisites

- Docker Desktop (the script uses it for Postgres, Redis, the app, and k6 if `k6` is not installed)
- `python3`, `curl`
- Port 5432 and 8080 free (stop any other stack from `deploy/docker`)

## Run (from the repository root)

```sh
loadtest/e3-strategies/run.sh
```

It builds the app, then runs **4 rounds** (`RUNS`). Each round runs every strategy once, and **the order rotates every round**, so with 4 rounds each strategy sits in each position exactly once and drift on your machine cannot favour one strategy. Every run starts from a **fresh Postgres** (the compose project's volume is deleted and recreated), because an earlier test showed every strategy slowing down round after round on a reused database. Per run it also recreates the app with `STRATEGY=<name>`, resets the sections, flushes Redis, samples Postgres every 0.5 s, runs k6, checks the database, and appends one row to `results/e3_summary.csv`. At the end it removes the containers and volume (`KEEP_UP=1` to leave them).

**The compose project is `crs-e3` by default. Its volumes are deleted before every run, so never point `PROJECT` at a stack whose data you want to keep.**

Settings (environment variables):

| Variable | Default | Meaning |
|---|---|---|
| `STRATEGIES` | `naive atomic locking redis` | which strategies to run |
| `RUNS` | 4 | rounds; 4 = every strategy in every position once |
| `DURATION_S` | 30 | seconds per run |
| `VUS` | 100 | concurrent students |
| `RATE` | 0 | iterations/s for open loop; 0 = closed loop |
| `SECTIONS` | 1 | number of sections |
| `HOT` | 1 | when `SECTIONS` > 1, fraction of requests aimed at section 1 |
| `CAPACITY` | 10 | seats per section |
| `WAITLIST_CAP` | 0 | waitlist spots per section |
| `PROJECT` | `crs-e3` | compose project name. **Its volumes are deleted before every run.** |
| `RESET_DB` | 1 | fresh Postgres before every run (0 to reuse the database) |
| `RESULTS_DIR` | `loadtest/e3-strategies/results` | where the CSV and raw files go |

Quick smoke test (about 1 minute plus the first image build):

```sh
PROJECT=crs-e3test RUNS=1 DURATION_S=8 VUS=50 loadtest/e3-strategies/run.sh
```

## Files

| File | Purpose |
|---|---|
| `run.sh` | runs everything above |
| `e3.js` | the k6 script (the loop of register then drop) |
| `reset.sql` | recreates sections 1..N and the students before each run. **Deletes all enrollments, waitlist rows, and sections.** |
| `sample.sql` | sampled every 0.5 s during the run: sessions waiting on locks, and the worst over-enrollment at that instant |
| `check.sql` | final consistency check after the run |
| `summarize.py` | turns one run into one CSV row |
| `docker-compose.redis.yml` | adds Redis and `REDIS_URL` to Santosh's compose file without editing it |

Raw output (`results/raw/`, k6 text, JSON and samples) is git-ignored. Commit only `results/e3_summary.csv`.

## Reading the CSV

| Column | Meaning |
|---|---|
| `position_in_round` | 1 to 4: where this strategy ran within its round. Check that no strategy is always fast or slow in the same position. |
| `enrolled_per_s` | **seats actually granted per second.** The fairest throughput number. |
| `ops_per_s` | all register + drop requests per second, **including early "full" rejections**. Do not compare strategies on this alone: the Redis strategy turns most requests away cheaply, which inflates it. |
| `register_p50/p95/p99_ms` | latency of **every** register request, including cheap early "full" answers |
| `granted_p50/p95/p99_ms` | latency of the register requests that **granted a seat**. The fair latency comparison: for redis the all-requests numbers are dominated by early rejections. |
| `lock_waits_mean/max` | Postgres sessions blocked on a lock, sampled every 0.5 s. Sampling itself adds a little load, and it is the same for every strategy. |
| `max_rows_over_capacity_seen` | **the correctness number.** The worst over-enrollment seen at any sample during the run. Must be 0 for atomic, locking and redis. |
| `final_over_enrolled_sections`, `final_counter_mismatch_sections` | state at the end of the run. The drops in the loop repair naive's over-enrollment, so these can read 0 even for naive; rely on `max_rows_over_capacity_seen`. |
| `errors`, `k6_exit` | 5xx, 404, or unreadable answers, and the k6 exit code. Both should be 0. |

## Caveats

- Everything (k6, the app, Postgres, Redis) shares one machine's CPU, so absolute numbers are only comparable within one session. The relative order is what matters. The real numbers for the report should come from AWS.
- The sampler runs a query every 0.5 s; naive's over-enrollment can occur and be repaired between two samples, so `max_rows_over_capacity_seen` is a lower bound.
- Naive is not expected to be slower than the correct strategies; its problem is correctness, not speed.
- Because the database is recreated for every run, schema changes in `migrations/` are picked up automatically.
- `results/e3_hot_rotated_no_granted_latency.csv` is the second hot run (rotated order, fresh database) made before the granted-latency columns existed. Its numbers are valid but lack those columns.
- `results/e3_hot_fixed_order_drift.csv` is the first hot run, made before the order rotation and fresh database were added. Every strategy slowed down round after round in it. Keep it as the evidence for why the protocol changed, not as a result.
