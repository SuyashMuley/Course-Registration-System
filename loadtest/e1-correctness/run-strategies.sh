#!/usr/bin/env bash
# Run E1 for more strategies (default: locking and redis) and append rows to
# results/e1_summary.csv in the same format as the atomic and naive rows.
#
#   loadtest/e1-correctness/run-strategies.sh
#   STRATEGIES="locking" RUNS=1 loadtest/e1-correctness/run-strategies.sh
#
# Same experiment as README.md (1,000 students, one section, 10 seats, all at once), but
# automated: each run starts a FRESH Postgres (schema and seed load automatically), then
# recreates the app with STRATEGY=<name>, runs k6, checks the database and appends a row.
# The Redis strategy needs Redis, which comes from
# loadtest/e3-strategies/docker-compose.redis.yml.
#
# WARNING: the compose project's volumes are deleted before every run. The default project
# name (crs-e1x) is separate from the plain `crs` stack from README.md, so your data there is safe.
# Needs Docker. Settings: STRATEGIES ["locking redis"], RUNS [3], PROJECT [crs-e1x], K6_IMAGE,
# RUN_OFFSET [0]: added to the run number written to the CSV and the file names, so extra
# runs can continue after earlier ones (RUN_OFFSET=3 RUNS=10 labels the runs 4 to 13).
# Added by Suyash (E1 follow-up), reviewed by Santosh as owner of this directory.
set -euo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
cd "$ROOT"

STRATEGIES="${STRATEGIES:-locking redis}"
RUNS="${RUNS:-3}"
RUN_OFFSET="${RUN_OFFSET:-0}"
PROJECT="${PROJECT:-crs-e1x}"
K6_IMAGE="${K6_IMAGE:-grafana/k6:1.0.0}"
STUDENTS=1000
CSV="$HERE/results/e1_summary.csv"
RAW="$HERE/results/raw"
mkdir -p "$RAW"

COMPOSE=(docker compose -p "$PROJECT" -f deploy/docker/docker-compose.yml -f loadtest/e3-strategies/docker-compose.redis.yml)
psql_() { "${COMPOSE[@]}" exec -T postgres psql -U registration -d registration -v ON_ERROR_STOP=1 "$@"; }

wait_healthy() {
  for _ in $(seq 1 60); do
    if curl -fsS http://localhost:8080/healthz >/dev/null 2>&1; then return 0; fi
    sleep 1
  done
  echo "the app did not become healthy on http://localhost:8080" >&2
  return 1
}

run_k6() { # $1 = strategy, $2 = summary file name (inside $RAW)
  if command -v k6 >/dev/null 2>&1; then
    ulimit -n 10000 2>/dev/null || true
    k6 run -e BASE_URL=http://localhost:8080 -e "STRATEGY=$1" -e "STUDENTS=$STUDENTS" \
      --summary-export="$RAW/$2" "$HERE/e1.js"
  else
    docker run --rm --network "${PROJECT}_default" -v "$HERE:/e1:ro" -v "$RAW:/out" \
      "$K6_IMAGE" run -e BASE_URL=http://app:8080 -e "STRATEGY=$1" -e "STUDENTS=$STUDENTS" \
      --summary-export="/out/$2" /e1/e1.js
  fi
}

trap '"${COMPOSE[@]}" down -v >/dev/null 2>&1 || true' EXIT

"${COMPOSE[@]}" build app
for i in $(seq 1 "$RUNS"); do
  run=$((i + RUN_OFFSET))
  for s in $STRATEGIES; do
    echo "=== E1 $s run $run ($i / $RUNS)"
    "${COMPOSE[@]}" down -v >/dev/null 2>&1
    "${COMPOSE[@]}" up -d --wait postgres redis >/dev/null
    STRATEGY="$s" "${COMPOSE[@]}" up -d --force-recreate app >/dev/null
    wait_healthy

    set +e
    run_k6 "$s" "$s-run$run.json" > "$RAW/$s-run$run.txt" 2>&1
    k6_exit=$?
    set -e

    # check.sql prints: section_id, capacity, enrolled_counter, enrollment_rows, over_enrolled, counter_matches
    check="$(psql_ -At -F, < "$HERE/check.sql")"
    python3 - "$RAW/$s-run$run.json" "$check" "$s" "$run" "$STUDENTS" "$k6_exit" "$CSV" <<'PY'
import csv, json, os, sys
summary, check, strategy, run, students, k6_exit, out = sys.argv[1:]
m = json.load(open(summary))["metrics"]
v = lambda name, key: float((m.get(name, {}).get("values", m.get(name, {}))).get(key, 0) or 0)
_, capacity, counter, rows, over, _ = check.strip().split(",")
row = [strategy, run, students, capacity, rows, counter, over,
       int(v("reg_full", "count")), int(v("reg_other_errors", "count")), round(v("http_req_duration", "p(95)"), 2)]
new = not os.path.exists(out)
with open(out, "a", newline="") as f:
    w = csv.writer(f)
    if new:
        w.writerow(["strategy","run","students","capacity","enrollment_rows","enrolled_counter",
                    "over_enrolled","reg_full","reg_other_errors","p95_ms"])
    w.writerow(row)
print(f"  {strategy} run {run}: enrollment_rows={rows} (capacity {capacity}), over_enrolled={over}, "
      f"reg_full={row[7]}, other_errors={row[8]}, p95={row[9]} ms, k6 exit {k6_exit}")
PY
  done
done
echo "Done. Rows appended to $CSV"
