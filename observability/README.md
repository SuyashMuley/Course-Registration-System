# observability

Owner: Sameep.

Prometheus config, Grafana dashboards (one per experiment), alert definitions, and the invariant checker that alerts if any section has enrolled > capacity. Alerts are delivered through an SNS topic.

## Run locally

```sh
docker compose -f observability/docker-compose.yml up -d --build   # from the repo root
```

This includes `deploy/docker/docker-compose.yml` (Postgres + app) and `loadtest/e3-strategies/docker-compose.redis.yml` (Redis, and `REDIS_URL` for the app), and adds:

| Service | URL | Notes |
|---|---|---|
| Prometheus | http://localhost:9090 | Scrapes `app:8080/metrics` every 5 s; keeps 7 days |
| Grafana | http://localhost:3000 | Opens on **CRS Overview**. Viewing needs no login; sign in as `admin` / `admin` to edit. |
| readiness-probe | | Calls `GET /readyz` every 5 s, as the ALB health check would on AWS, so the Health row has data locally |

The app runs the `atomic` strategy by default. To fill the Redis admission filter row, switch it:

```sh
STRATEGY=redis docker compose -f observability/docker-compose.yml up -d app
```

Stop with `docker compose -f observability/docker-compose.yml down` (add `-v` to also delete the database, Prometheus and Grafana data).

| Path | Contents |
|---|---|
| `docker-compose.yml` | Redis, Prometheus, Grafana, the readiness probe and alert-log on top of the app stack |
| `prometheus/prometheus.yml` | Scrape config (local, static target). EC2 service discovery for AWS comes next. |
| `grafana/provisioning/` | Prometheus datasource (uid `prometheus`), the dashboard folder, and `alerting/` (alert rules, contact point, notification policy) |
| `alert-log/server.py` | Prints each alert notification Grafana sends (local stand-in for SNS) |
| `grafana/dashboards/crs-overview.json` | The overview dashboard |

**CRS Overview** panels: headline stats (requests/s, p99 register latency, 5xx rate, seats claimed, pool in use, instances up); traffic (requests by route, responses by status, p50/p95/p99 by route, in-flight); seats (register and drop outcomes, strategy p99); waitlist (operations by outcome, students waitlisted, promotions/s, time waited before promotion, operation latency); database pool (connections, share of acquires that waited, mean wait); health (`/readyz` responses by status, database reachable); Redis admission filter, `STRATEGY=redis` only (share of register calls answered by Redis alone, early rejections vs. passed to Postgres, Redis errors and calls skipped by the circuit breaker, breaker open/closed, breaker opens and counter reloads); runtime (goroutines, memory, CPU). The `instance` dropdown filters to one or more app servers.

To change the dashboard: edit it in Grafana, then **Export → Export as JSON** and replace `grafana/dashboards/crs-overview.json`. Changes made only in the UI are lost when the Grafana volume is deleted.

## Alerts

Grafana alert rules in `grafana/provisioning/alerting/rules.yml`, in the **Course Registration** folder (Alerting → Alert rules). They are provisioned from the file, so they are read-only in the UI: edit the YAML and restart Grafana (`docker compose -f observability/docker-compose.yml restart grafana`).

| Alert | Fires when | For | Severity |
|---|---|---|---|
| App instance down | Prometheus cannot scrape an instance (`up == 0`), or there are no instances | 1 min | high |
| Database unreachable | `/readyz` answers 503 on an instance | 1 min | high |
| Redis unreachable (circuit breaker open) | The Redis breaker keeps skipping Redis (`STRATEGY=redis` only) | 1 min | medium |
| High 5xx rate | More than 1% of an instance's requests return 5xx (`/readyz` excluded) | 2 min | high |
| Slow registrations | p95 of `POST /register` above 500 ms, across instances | 5 min | high |
| Database connection pool saturated | More than 90% of an instance's connections in use | 5 min | medium |

Each alert's description says what it means and what to check first. Over-enrollment (critical) comes with the invariant checker. RDS, ElastiCache and cost alarms are CloudWatch and AWS Budgets (`infra/`).

**Delivery.** Every alert goes to the `crs-alerts` contact point, which locally posts to the `alert-log` container. To watch alerts fire and resolve during an experiment:

```sh
docker compose -f observability/docker-compose.yml logs -f alert-log
# FIRING   [high] Database unreachable: app:8080 cannot reach Postgres
# RESOLVED [high] Database unreachable: app:8080 cannot reach Postgres
```

On AWS the same contact point will deliver to the SNS topic (email or chat webhook) once the topic exists.

## Metrics exposed by the service

`GET /metrics` on every app instance (Prometheus text format). Code: `internal/metrics/`.

| Metric | Type | Labels | Use |
|---|---|---|---|
| `crs_http_requests_total` | counter | `route`, `method`, `code` | Throughput and error rate per endpoint. `route` is the router pattern (`/sections/{id}`), never the raw path. |
| `crs_http_request_duration_seconds` | histogram | `route`, `method` | p50/p95/p99 latency |
| `crs_http_requests_in_flight` | gauge | | Concurrency per instance |
| `crs_seat_operations_total` | counter | `strategy`, `op`, `outcome` | Outcomes: `ok`, `full`, `already_enrolled`, `not_enrolled`, `not_found`, `canceled`, `error`. Seat conflicts = `full` + `already_enrolled`. |
| `crs_seat_operation_duration_seconds` | histogram | `strategy`, `op` | Database time per strategy (E3) |
| `crs_db_pool_{max,total,acquired,idle,constructing}_conns` | gauge | | Connection pool usage |
| `crs_db_pool_empty_acquires_total` | counter | | Acquires that waited for a connection: rises when the pool is the bottleneck (E2) |
| `crs_db_pool_acquire_wait_seconds_total` | counter | | Total wait for a connection |
| `crs_db_pool_{acquires,canceled_acquires}_total` | counter | | |
| `crs_waitlist_operations_total` | counter | `op`, `outcome` | `op`: `join`, `leave`, `position`, `info`. Outcomes: `ok`, `seats_available`, `already_enrolled`, `already_waitlisted`, `waitlist_full`, `not_waitlisted`, `not_found`, `canceled`, `error`. |
| `crs_waitlist_operation_duration_seconds` | histogram | `op` | Database time per waitlist operation |
| `crs_waitlist_promotions_total` | counter | `strategy` | Students promoted into a freed seat by a drop, counted only once the drop commits |
| `crs_waitlist_promotion_wait_seconds` | histogram | | How long a promoted student had waited (database clock) |
| `crs_waitlist_entries` | gauge | | Students on any waitlist, read from Postgres on each scrape. Database-wide, so the same on every instance: use `max()`, not `sum()`. Missing from a scrape if the query fails. |
| `crs_strategy_events_total` | counter | `strategy`, `event` | Counters the strategy keeps itself (only `redis` today). Events: `early_rejections` (answered "full" by Redis alone), `passed_to_postgres`, `redis_errors`, `breaker_skipped` (Redis skipped while the circuit breaker is open), `breaker_opens`, `counter_loads` (seat counters rebuilt from Postgres). E3 and E5. |

Plus Go runtime (`go_*`) and process (`process_*`) metrics. Prometheus adds the `instance` label.

Useful queries:

```promql
sum by (route) (rate(crs_http_requests_total[1m]))                                      # requests/s
histogram_quantile(0.99, sum by (le, route) (rate(crs_http_request_duration_seconds_bucket[1m])))  # p99
sum by (outcome) (rate(crs_seat_operations_total{op="register"}[1m]))                  # register outcomes/s
rate(crs_db_pool_acquire_wait_seconds_total[1m]) / rate(crs_db_pool_acquires_total[1m]) # mean pool wait
# share of register calls Redis answered without touching Postgres (E3)
sum(rate(crs_strategy_events_total{event="early_rejections"}[1m]))
  / sum(rate(crs_strategy_events_total{event=~"early_rejections|passed_to_postgres"}[1m]))
histogram_quantile(0.95, sum by (le) (rate(crs_waitlist_promotion_wait_seconds_bucket[5m])))  # p95 wait before promotion
sum(rate(crs_waitlist_operations_total{op="join",outcome="waitlist_full"}[1m]))         # turned away: waitlist full
sum(rate(crs_strategy_events_total{event="breaker_skipped"}[30s])) > 0                 # breaker open (E5)
sum(increase(crs_strategy_events_total{event="redis_errors"}[1m]))                    # Redis errors (fail open)
```
