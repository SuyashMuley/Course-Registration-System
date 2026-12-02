#!/usr/bin/env bash
# E2 scaling prototype: throughput and latency with 1, 2, 4 (, 8) app instances behind nginx.
# Prototype written by Suyash for Santosh to review and adopt (Santosh owns this directory).
#
#   loadtest/e2-scaling/run.sh                       # instances 1 2 4, 3 rounds, spread profile
#   HOT=1 SECTIONS=1 loadtest/e2-scaling/run.sh      # hot profile: shows the database bottleneck
#   INSTANCES="1 2 4 8" RUNS=4 loadtest/e2-scaling/run.sh
#
# Same method as E3: every round runs every instance count once, the order ROTATES each round,
# and every run starts from a fresh Postgres. It reuses E3's load script (e3.js), reset,
# sampler and summarizer, so the CSV has the same columns; the instance count is in the
# `profile` column ("e2-n4-sections50-hot0-vus200-rate0"). Per run it also counts how many
# requests each app instance served (raw/<run>.balance.txt) to prove the load was spread.
#
# WARNING: the compose project's volumes are deleted before every run (default project crs-e2).
# Needs Docker with Compose >= 2.24. Settings [defaults]:
#   INSTANCES ["1 2 4"]  RUNS [3]  STRATEGY [atomic]  DURATION_S [30]  VUS [200]
#   DB_MAX_CONNS [20] pool per instance  PG_MAX_CONNECTIONS [400] Postgres limit
#   SECTIONS [50]  HOT [0]  CAPACITY [10]  APP_CPUS [0.25]  PROJECT [crs-e2]  RESULTS_DIR [here/results]
set -euo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
E3="$ROOT/loadtest/e3-strategies"
cd "$ROOT"

INSTANCES="${INSTANCES:-1 2 4}"
RUNS="${RUNS:-3}"
STRATEGY="${STRATEGY:-atomic}"
DURATION_S="${DURATION_S:-30}"
VUS="${VUS:-200}"
RATE="${RATE:-0}"
SECTIONS="${SECTIONS:-50}"
HOT="${HOT:-0}"
CAPACITY="${CAPACITY:-10}"
STUDENTS="${STUDENTS:-1000}"
APP_CPUS="${APP_CPUS:-0.25}"
PROJECT="${PROJECT:-crs-e2}"
SAMPLE_INTERVAL="${SAMPLE_INTERVAL:-0.5}"
RESULTS_DIR="${RESULTS_DIR:-$HERE/results}"
K6_IMAGE="${K6_IMAGE:-grafana/k6:1.0.0}"

RAW="$RESULTS_DIR/raw"
CSV="$RESULTS_DIR/e2_summary.csv"
mkdir -p "$RAW"

COMPOSE=(docker compose -p "$PROJECT" -f deploy/docker/docker-compose.yml -f loadtest/e2-scaling/docker-compose.scale.yml)
psql_() { "${COMPOSE[@]}" exec -T postgres psql -U registration -d registration -v ON_ERROR_STOP=1 "$@"; }

wait_healthy() {
  for _ in $(seq 1 60); do
    if curl -fsS http://localhost:8080/healthz >/dev/null 2>&1; then return 0; fi
    sleep 1
  done
  echo "the stack did not become healthy on http://localhost:8080" >&2
  return 1
}

run_k6() { # $1 = summary file name (inside $RAW)
  local args=(-e "STRATEGY=$STRATEGY" -e "VUS=$VUS" -e "DURATION=${DURATION_S}s" -e "RATE=$RATE"
              -e "SECTIONS=$SECTIONS" -e "HOT=$HOT" -e "STUDENTS=$STUDENTS")
  if command -v k6 >/dev/null 2>&1; then
    k6 run -e BASE_URL=http://localhost:8080 "${args[@]}" --summary-export="$RAW/$1" "$E3/e3.js"
  else
    docker run --rm --network "${PROJECT}_default" -v "$E3:/e3:ro" -v "$RAW:/out" \
      "$K6_IMAGE" run -e BASE_URL=http://nginx:8080 "${args[@]}" --summary-export="/out/$1" /e3/e3.js
  fi
}

sampler() { # $1 = stop file, $2 = output file
  while [ ! -e "$1" ]; do
    "${COMPOSE[@]}" exec -T postgres psql -U registration -d registration -At -F, \
      < "$E3/sample.sql" >> "$2" 2>/dev/null || true
    sleep "$SAMPLE_INTERVAL"
  done
}

rotate() { # print $INSTANCES rotated left by $1 positions
  local list=($INSTANCES) n i out=""
  n=${#list[@]}
  for ((i = 0; i < n; i++)); do out="$out ${list[$(((i + $1) % n))]}"; done
  echo $out
}

trap '"${COMPOSE[@]}" down -v >/dev/null 2>&1 || true' EXIT

echo "E2 prototype: instances=[$INSTANCES] rounds=$RUNS strategy=$STRATEGY vus=$VUS sections=$SECTIONS hot=$HOT app_cpus=$APP_CPUS"
"${COMPOSE[@]}" build app
n_counts=$(echo $INSTANCES | wc -w | tr -d ' ')
for round in $(seq 1 "$RUNS"); do
  order="$(rotate $(((round - 1) % n_counts)))"
  echo "--- round $round order: $order"
  position=0
  for n in $order; do
    position=$((position + 1))
    echo "=== round $round / $RUNS, position $position: $n instance(s)"
    "${COMPOSE[@]}" down -v >/dev/null 2>&1
    "${COMPOSE[@]}" up -d --wait postgres >/dev/null
    STRATEGY="$STRATEGY" APP_CPUS="$APP_CPUS" "${COMPOSE[@]}" up -d --scale app="$n" app >/dev/null
    # nginx starts AFTER the app is scaled, so it sees every replica. The scale must be repeated
    # here: `up nginx` re-evaluates its `app` dependency and would shrink the app back to 1.
    APP_CPUS="$APP_CPUS" STRATEGY="$STRATEGY" "${COMPOSE[@]}" up -d --scale app="$n" nginx >/dev/null
    wait_healthy
    # Fail early and clearly if the instances could not all get their database connections.
    pgmax="$(psql_ -At -c 'SHOW max_connections' | tr -d '\r')"
    need=$((n * ${DB_MAX_CONNS:-20}))
    if [ "$need" -gt $((pgmax - 10)) ]; then
      echo "$n instances x pool ${DB_MAX_CONNS:-20} need up to $need connections but Postgres allows $pgmax; raise PG_MAX_CONNECTIONS or lower DB_MAX_CONNS" >&2
      exit 1
    fi
    running=$("${COMPOSE[@]}" ps --status running --format '{{.Service}}' | grep -c '^app$' || true)
    if [ "$running" != "$n" ]; then echo "expected $n app instances running, found $running" >&2; exit 1; fi

    psql_ -q -v sections="$SECTIONS" -v capacity="$CAPACITY" -v waitlist_cap=0 -v students="$STUDENTS" \
      < "$E3/reset.sql" >/dev/null

    base="e2-n${n}-sections${SECTIONS}-hot${HOT}-vus${VUS}-rate${RATE}-round${round}"
    : > "$RAW/$base.samples"
    stop="$RAW/$base.stop"; rm -f "$stop"
    sampler "$stop" "$RAW/$base.samples" &
    sampler_pid=$!
    set +e
    run_k6 "$base.json" > "$RAW/$base.k6.txt" 2>&1
    k6_exit=$?
    set -e
    touch "$stop"; wait "$sampler_pid" 2>/dev/null || true; rm -f "$stop"

    # Did the load really spread over all instances? (requests served per upstream address)
    sleep 2
    "${COMPOSE[@]}" exec -T nginx cat /var/log/nginx/upstream.log 2>/dev/null \
      | sort | uniq -c | sort -rn > "$RAW/$base.balance.txt" || true
    balance="$(awk '{c[NR]=$1; t+=$1} END {if (NR==0) print "no data"; else printf "%d instance(s) served traffic, busiest %.0f%% of requests, quietest %.0f%%", NR, 100*c[1]/t, 100*c[NR]/t}' "$RAW/$base.balance.txt")"

    check_out="$(psql_ -At -F, < "$E3/check.sql")"
    python3 "$E3/summarize.py" \
      --summary "$RAW/$base.json" --samples "$RAW/$base.samples" --check "$check_out" \
      --profile "e2-n${n}-sections${SECTIONS}-hot${HOT}-vus${VUS}-rate${RATE}" --strategy "$STRATEGY" \
      --run "$round" --position "$position" --vus "$VUS" --rate "$RATE" --duration-s "$DURATION_S" \
      --sections "$SECTIONS" --hot "$HOT" --capacity "$CAPACITY" --k6-exit "$k6_exit" --out "$CSV"
    echo "    load balance: $balance"
  done
done
echo "Done. Rows appended to $CSV"
