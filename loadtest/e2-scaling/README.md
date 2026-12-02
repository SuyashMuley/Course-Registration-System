# E2: horizontal scaling (local prototype)

**Status: prototype written by Suyash for Santosh to review and adopt.** Santosh owns this directory; change anything. The AWS version (instances behind an ALB) will replace the local numbers.

**Question:** how does throughput change as we add application instances, and where does the database become the bottleneck?

## What this prototype does

It runs the same load test as E3 against **1, 2, 4 (and optionally 8) copies of the Go service behind nginx**, all in Docker on one machine, with a fresh Postgres for every run.

- `docker-compose.scale.yml` removes the app's host port (replicas cannot all publish 8080), caps each app instance at `APP_CPUS` CPUs (default 0.25) so that more instances really means more capacity, and adds an nginx round-robin load balancer on host port 8080.
- `nginx.conf` proxies to every `app` replica and logs which instance answered each request.
- `run.sh` does what E3's runner does: every round runs every instance count once, the **order rotates** each round, and each run starts from a fresh database. It reuses E3's `e3.js`, `reset.sql`, `sample.sql`, and `summarize.py`, so the CSV has the same columns. The instance count is in the `profile` column (for example `e2-n4-sections50-hot0-vus200-rate0`).
- After each run it counts the requests each instance served (`results/raw/<run>.balance.txt`) and prints how evenly the load was spread. **Check this line: a scaling number is meaningless if one instance did all the work.**

## Run (from the repository root)

```sh
loadtest/e2-scaling/run.sh                         # spread profile: shows how the app tier scales
HOT=1 SECTIONS=1 loadtest/e2-scaling/run.sh        # hot profile: every request hits one row
INSTANCES="1 2 4 8" RUNS=4 loadtest/e2-scaling/run.sh
```

Needs Docker with Compose 2.24 or newer. The compose project (`crs-e2`) has its volumes **deleted before every run**.

| Variable | Default | Meaning |
|---|---|---|
| `INSTANCES` | `1 2 4` | app instance counts to compare |
| `RUNS` | 3 | rounds (use as many rounds as instance counts for full position balance) |
| `STRATEGY` | `atomic` | seat strategy of every instance |
| `VUS` | 200 | concurrent students (enough to saturate one capped instance) |
| `SECTIONS`, `HOT` | 50, 0 | spread profile; `SECTIONS=1 HOT=1` is the hot profile |
| `APP_CPUS` | 0.25 | CPU cap per app instance. **Why so low:** with 1 CPU a single instance already handled about 13,600 ops/s here, so nginx, k6 and Postgres (sharing the same CPUs) saturated first and no scaling was visible. At 0.25 the app tier is the bottleneck. |
| `PROJECT` | `crs-e2` | compose project name |

## What to expect, and how to read it

- **Spread profile:** throughput should rise with instances until something else saturates. Locally that is usually Postgres, k6, or the machine's cores, not the app.
- **Hot profile:** adding instances should barely help: every request needs the same row lock, so the database serializes them. That is the "scaling is not linear when the database is the bottleneck" result the proposal predicts.

## Results of the first full local run (Nov 30)

32 runs (4 instance counts x 4 rounds x 2 profiles), 0 errors, load identical across instances in every run.

| Instances | Spread: seats/s | Speedup | Hot: seats/s | Hot: lock waits |
|---|---|---|---|---|
| 1 | 1,104 | 1.00x | 115 | 12 |
| 2 | 2,515 | 2.28x | 122 | 28 |
| 4 | 4,151 | 3.76x | 103 | 52 |
| 8 | 5,737 | 5.20x | 91 | 102 |

The spread profile scales; the hot profile does not, because every seat change needs the same row lock. See proposal Section 6 for the full discussion.

## Limits (read before quoting a number)

- **One machine.** k6, nginx, N app instances, and Postgres all share the Docker VM's CPUs (10 on the test machine). Smoke test, one 10 s run each, `APP_CPUS=0.25`: 1, 2, 4 instances gave about 1,139, 2,443 and 4,137 seats per second, with the load spread evenly (50/50 and 25% each). That shows the plumbing works; it is not a result. Scaling will flatten early, partly for reasons that do not exist on AWS. Only the *shape* is meaningful; the AWS runs give the real numbers.
- **The database connection limit is itself a scaling limit.** With the default Postgres `max_connections` of 100, 8 instances each holding a pool of 20 connections (160) were refused ("too many clients already") and the first version of this run stopped there. The compose override raises it to 400 so E2 measures lock and CPU effects, and `run.sh` now checks the budget before each run. On AWS, instances x pool size has to fit inside the RDS limit, which depends on the instance class.
- nginx adds a hop that an ALB also adds, but it is not an ALB.
- Request logging in nginx is buffered but not free; it is the same for every instance count.
- Not yet run on AWS. When Santosh's infrastructure exists, point `BASE_URL` at the ALB and drop the compose override.
