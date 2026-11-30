# Build Plan and Task Order

Owners: **Suyash** (Go service), **Santosh** (infrastructure, load tests), **Sameep** (observability, analysis). Ownership of paths is enforced by `.github/CODEOWNERS`.

## Stage A: Proposal submission (now until the Canvas due date)

Check the due date in Canvas. One PDF per group is uploaded to Homework 9.

| # | Task | Who | Files / output |
|---|---|---|---|
| 1 | Team meeting: review `design_concerns_for_feedback.pdf` and confirm stack, roles, regions (us-east-1 + us-west-2), and scope. The waitlist is decided: it stays in the core. Check what the AWS Learner Lab allows (regions, RDS Multi-AZ, ElastiCache, cross-region replicas). | All | Decisions in chat |
| 2 | Fill the `[FILL IN]` items: bios, recent progress, chat platform, meeting time, course readings | Each person fills their own bio. Sameep: Section 4. Santosh: Sections 8–9. | `docs/proposal.md` |
| 3 | Fix the proposal for the Learner Lab limits (regions, services) | Santosh | Done (merged): second region is us-west-2 with no regional database; read replicas are blocked. |
| 4 | Build the E1 baseline code (table below) | Suyash, Santosh | Done and merged. The `analysis/e1_check.py` item was dropped: `check.sql` and the results CSV replace it. |
| 5 | Run E1 and a single-instance baseline. Write the results into Section 6. | Sameep collects; Suyash and Santosh review | `docs/proposal.md` Section 6. E1 is done: 3 runs per strategy through the HTTP service (k6) are in the Section 6 table. The single-instance baseline belongs to E2 and is not needed for submission. |
| 6 | Final read-through. Delete the "DRAFT NOTE", regenerate the `.docx`, export to PDF. | Sameep | `docs/proposal.pdf` |
| 7 | Upload one PDF to Canvas (Homework 9) | Suyash | Canvas |

### Step 4: minimum code for local E1 numbers (no AWS needed)

| Order | File | Owner | Status |
|---|---|---|---|
| 1 | `internal/db/db.go` (Postgres pool and config) | Suyash | Done (merged) |
| 2 | `internal/strategy/naive.go` and `atomic.go` (atomic: single statement for seat or waitlist) | Suyash | Done, verified against Postgres: atomic enrolled exactly 10 of 10 seats; naive enrolled 200 (200 concurrent requests). The waitlist is not written yet; Sameep owns it (see Stage B). |
| 3 | `internal/api/handlers.go`, wired into `cmd/server/main.go` | Suyash | Done (merged; handler unit tests pass) |
| 4 | `deploy/docker/Dockerfile` and `docker-compose.yml` (app + Postgres) | Santosh | Done (merged): Dockerfile, docker-compose.yml, README |
| 5 | `loadtest/e1-correctness/e1.js` (k6) | Santosh | Done (merged): `e1.js`, `seed.sql`, `reset.sql`, `check.sql`, 3 runs per strategy in `results/e1_summary.csv` |
| 6 | `analysis/e1_check.py` (final `enrolled` vs `capacity`, duplicates) | Sameep | Dropped: replaced by `loadtest/e1-correctness/check.sql` and the results CSV |

Orders 1–5 are done and merged as of Nov 22. Remaining before submission: the `[FILL IN]` items in `docs/proposal.md`, the final read-through, the PDF export, and the upload.

## Stage B: Build (after submission, following the proposal timeline)

### Week of Nov 23–29: single-instance service and metrics

| File | Owner |
|---|---|
| `internal/strategy/locking.go` | Suyash. Done (Nov 30), tests pass against Postgres. On branch `dev_suyash`; PR to merge. |
| Waitlist backend in `internal/waitlist/`: join, leave, position, promote-next in the drop transaction (the schema is already in `migrations/001_init.sql`). Suyash wires the routes into `internal/api/` and calls the promotion from the drop path, in a small PR. | Sameep (backend), Suyash (wiring). **Done and merged (PR #9, Nov 28):** backend, API routes, promote-on-drop, tests. |
| `internal/metrics/metrics.go` (real Prometheus metrics and `/metrics`) | Sameep. Written on `samsaw/feat/metrics` (Nov 27); **not merged**. The branch predates the waitlist merge, so it needs `main` merged in first. |
| `observability/prometheus.yml`, first Grafana dashboard | Sameep. Not in the repo yet. |
| AWS Budgets alarm; trial launch of RDS and ElastiCache | Santosh. No commits since Nov 22 (Learner Lab check only). |

### Week of Nov 30–Dec 6: deploy to AWS, multiple instances

| File | Owner |
|---|---|
| `infra/terraform/` (VPC, ALB, EC2, RDS Multi-AZ, ElastiCache, SNS) | Santosh. Not started in the repo; this blocks E2, E5, and the AWS runs of E1 and E3. |
| `internal/strategy/redis.go` (admission filter; the Redis client and config live in this package) | Suyash. Done (Nov 30), tests pass (unit tests with miniredis, integration against Postgres). On branch `dev_suyash`; PR to merge. Redis for local runs comes from `loadtest/e3-strategies/docker-compose.redis.yml`, so Santosh's compose file is not blocking. |
| `loadtest/e2-scaling/` | Santosh. **Local prototype by Suyash, run in full on a laptop (Nov 30):** nginx plus 1, 2, 4, or 8 app instances, spread and hot profiles, 4 rounds each, load verified even in all 32 runs. Results in `results/e2_summary.csv` and proposal Section 6: spread scaled 2.3x, 3.8x, 5.2x; hot did not scale (0.79x at 8). Found the Postgres connection limit (8 x pool 20 > 100). **Needs Santosh's review; the AWS version (instances behind an ALB, each on its own machine) is still his.** |
| `loadtest/e3-strategies/` | Suyash. **Done on a laptop (Nov 30):** hot, spread, hot with a 50-spot waitlist, and hot at a fixed 2,000 iterations/s; 4 rounds each, rotating order, fresh Postgres per run; results in `results/e3_summary.csv` (also in proposal Section 6). Still to do: rerun on AWS, a second arrival rate near saturation. |
| `observability/alerts/`, `observability/invariant-checker/` (enrollment, waitlist cap, order) | Sameep. Not started in the repo. |
| Prometheus EC2 service discovery config | Sameep |

### Week of Dec 7–13: experiments and failures (Phase 1), then design Phase 2 if time allows

| File | Owner |
|---|---|
| `loadtest/e4-spike/`, `e5-failure/`, `e6-caching/` | Sameep. (Suyash can contribute the Redis-kill script for E5.) |
| Phase 2 only, after E1–E6 are done: `infra/terraform/` second region (us-west-2); `loadtest/e7-multiregion/` (direct vs. forwarded writes, cross-region latency, stale reads; no read replica, the Learner Lab blocks it) | Santosh |
| `analysis/` plots for all experiments | Sameep |
| Optional SQS variant (E4 stretch) | Whoever finishes first |

### Week of Dec 14 to the end: report and demo

| File | Owner |
|---|---|
| `docs/` final report, graphs, demo | All, each writing their own sections |

### Extra work done outside the original plan (Suyash)

| Item | Status |
|---|---|
| Ten more naive E1 runs (runs 4 to 13, `RUN_OFFSET` added to `run-strategies.sh`) | Done (Nov 30): over-enrolled by 1 to 990 in every run (median 419) |
| E1 for the locking and redis strategies: `loadtest/e1-correctness/run-strategies.sh` (new file in Santosh's directory, needs his review), rows added to `results/e1_summary.csv` | Done (Nov 30), 3 runs each |
| GitHub Actions workflow `.github/workflows/ci.yml` (gofmt, vet, build, all tests with a Postgres service) | Written, not yet run on GitHub. Uses `go-version-file: go.mod`; check the first run. |
| E1 drop storm and waitlist-order check over HTTP: `loadtest/e1-correctness/drop-storm/` (new folder; `CODEOWNERS` gives it to Suyash) | **Done (Nov 30), 3 runs per strategy:** atomic, locking, and redis passed 9 of 9; naive failed 3 of 3, as expected. Results in `results/drop_storm_summary.csv`. Rerun on AWS pending. |
| Circuit breaker for the Redis strategy (for the E5 Redis-kill test), `/readyz` database readiness endpoint, and exported strategy counters (`strategy.CounterSource`, logged at shutdown) | **Done (Nov 30), uncommitted:** breaker opens after 5 consecutive Redis failures and skips Redis for a cooldown (`REDIS_BREAKER_COOLDOWN`, default 5 s), then probes once; `/readyz` returns 503 when the database is unreachable while `/healthz` stays 200 (checked against a real stopped database); all tests pass under `-race` with Postgres. Sameep can publish the counters in Prometheus. |
| Redis filter fix: the counter now tracks seats left only (it used to add open waitlist spots, so with any waitlist capacity it almost never rejected early) | **Fixed (Nov 30), uncommitted.** Found by measurement: with a 50-spot waitlist cap the redis strategy dropped from 26.7k to 11.1k ops/s and its median register latency rose from 0.85 to 7.9 ms. Regression test `TestRedisRejectsEarlyEvenWhenWaitlistHasRoom` fails on the old SQL and passes on the fix. Earlier E3, E1, and drop-storm results used waitlist cap 0 or stayed safe, so they remain valid. |

## Git order (to avoid conflicts)

1. Suyash pushes the skeleton. Add collaborators, then turn on branch protection for `main` (pull requests required, "Require review from Code Owners").
2. The Stage A step 4 files go in as small separate pull requests, each in its owner's directory.
3. The only overlap in Stage B is `cmd/server/main.go`, where Sameep's metrics middleware attaches. He sends that as a small PR after Suyash's handlers merge.
4. Branch per task (`<name>/<task>`), rebase on `main` before opening a PR, merge the same day, never force-push `main`.

## Scope priority

- **Core:** E1, E2, E3, E5, and the waitlist (required; owner: Sameep; it is not cut).
- **Stretch:** E4 (SQS variant), E6, E7 (Phase 2). If time runs short, cut E7 first, then the SQS variant and E6.
