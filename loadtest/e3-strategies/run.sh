#!/usr/bin/env bash
# E3 runner: compares the seat strategies under the same load. Owner: Suyash.
#
#   loadtest/e3-strategies/run.sh                      # all four strategies, 3 runs each
#   STRATEGIES="atomic locking" RUNS=1 DURATION_S=10 loadtest/e3-strategies/run.sh
#
# Each ROUND runs every strategy once. The order is ROTATED each round (round 1:
# naive atomic locking redis; round 2: atomic locking redis naive; ...), so with RUNS equal
# to the number of strategies every strategy occupies every position exactly once and a
# slow drift of the machine cannot favour one strategy. Each run:
#   1. starts a FRESH Postgres (the project's volume is deleted and recreated), so dead
#      rows and cache state from earlier runs cannot slow later runs down (RESET_DB=0 to skip)
#   2. recreates the app container with STRATEGY=<name>, resets the sections, flushes Redis
#   3. samples Postgres every SAMPLE_INTERVAL seconds in the background
#   4. runs k6 (local k6 if installed, otherwise the grafana/k6 container)
#   5. checks the database and appends one row to results/e3_summary.csv
#
# Needs Docker. Settings (environment variables, defaults in brackets):
#   STRATEGIES [naive atomic locking redis]   RUNS [4]        DURATION_S [30]
#   VUS [100]  RATE [0 = closed loop]         SECTIONS [1]    HOT [1]
#   CAPACITY [10]  WAITLIST_CAP [0]  STUDENTS [1000]  PROFILE [derived]
#   PROJECT [crs-e3] compose project name. WARNING: its volumes are deleted before every run
#   RESET_DB [1] fresh Postgres per run   SAMPLE_INTERVAL [0.5]   KEEP_UP [0]
#   RESULTS_DIR [loadtest/e3-strategies/results]
set -euo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
cd "$ROOT"

STRATEGIES="${STRATEGIES:-naive atomic locking redis}"
RUNS="${RUNS:-4}"
DURATION_S="${DURATION_S:-30}"
VUS="${VUS:-100}"
RATE="${RATE:-0}"
SECTIONS="${SECTIONS:-1}"
HOT="${HOT:-1}"
CAPACITY="${CAPACITY:-10}"
WAITLIST_CAP="${WAITLIST_CAP:-0}"
STUDENTS="${STUDENTS:-1000}"
PROFILE="${PROFILE:-sections${SECTIONS}-hot${HOT}-vus${VUS}-rate${RATE}}"
PROJECT="${PROJECT:-crs-e3}"
RESET_DB="${RESET_DB:-1}"
SAMPLE_INTERVAL="${SAMPLE_INTERVAL:-0.5}"
RESULTS_DIR="${RESULTS_DIR:-$HERE/results}"
KEEP_UP="${KEEP_UP:-0}"
K6_IMAGE="${K6_IMAGE:-grafana/k6:1.0.0}"

RAW="$RESULTS_DIR/raw"
CSV="$RESULTS_DIR/e3_summary.csv"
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
  local args=(-e "STRATEGY=$1" -e "VUS=$VUS" -e "DURATION=${DURATION_S}s" -e "RATE=$RATE"
              -e "SECTIONS=$SECTIONS" -e "HOT=$HOT" -e "STUDENTS=$STUDENTS")
  if command -v k6 >/dev/null 2>&1; then
    k6 run -e BASE_URL=http://localhost:8080 "${args[@]}" --summary-export="$RAW/$2" "$HERE/e3.js"
  else
    docker run --rm --network "${PROJECT}_default" -v "$HERE:/e3:ro" -v "$RAW:/out" \
      "$K6_IMAGE" run -e BASE_URL=http://app:8080 "${args[@]}" --summary-export="/out/$2" /e3/e3.js
  fi
}

sampler() { # $1 = stop file, $2 = output file
  while [ ! -e "$1" ]; do
    "${COMPOSE[@]}" exec -T postgres psql -U registration -d registration -At -F, \
      < "$HERE/sample.sql" >> "$2" 2>/dev/null || true
    sleep "$SAMPLE_INTERVAL"
  done
}

cleanup() {
  if [ "$KEEP_UP" != "1" ]; then "${COMPOSE[@]}" down -v >/dev/null 2>&1 || true; fi
}

# Print $STRATEGIES rotated left by $1 positions.
rotate() {
  local list=($STRATEGIES) n i out=""
  n=${#list[@]}
  for ((i = 0; i < n; i++)); do out="$out ${list[$(((i + $1) % n))]}"; done
  echo $out
}
trap cleanup EXIT

echo "E3: strategies=[$STRATEGIES] runs=$RUNS profile=$PROFILE duration=${DURATION_S}s vus=$VUS rate=$RATE"
"${COMPOSE[@]}" build app

n_strategies=$(echo $STRATEGIES | wc -w | tr -d ' ')
for run in $(seq 1 "$RUNS"); do
  order="$(rotate $(((run - 1) % n_strategies)))"
  echo "--- round $run order: $order"
  position=0
  for s in $order; do
    position=$((position + 1))
    echo "=== round $run / $RUNS, position $position: $s"
    if [ "$RESET_DB" = "1" ]; then
      "${COMPOSE[@]}" down -v >/dev/null 2>&1   # fresh Postgres: schema and seed reload on start
    fi
    "${COMPOSE[@]}" up -d --wait postgres redis >/dev/null
    STRATEGY="$s" "${COMPOSE[@]}" up -d --force-recreate app >/dev/null
    wait_healthy

    psql_ -q -v sections="$SECTIONS" -v capacity="$CAPACITY" -v waitlist_cap="$WAITLIST_CAP" \
      -v students="$STUDENTS" < "$HERE/reset.sql" >/dev/null
    "${COMPOSE[@]}" exec -T redis redis-cli FLUSHALL >/dev/null

    base="${s}-${PROFILE}-run${run}"
    : > "$RAW/$base.samples"
    stop="$RAW/$base.stop"
    rm -f "$stop"
    sampler "$stop" "$RAW/$base.samples" &
    sampler_pid=$!

    set +e
    run_k6 "$s" "$base.json" > "$RAW/$base.k6.txt" 2>&1
    k6_exit=$?
    set -e

    touch "$stop"
    wait "$sampler_pid" 2>/dev/null || true
    rm -f "$stop"

    check_out="$(psql_ -At -F, < "$HERE/check.sql")"
    python3 "$HERE/summarize.py" \
      --summary "$RAW/$base.json" --samples "$RAW/$base.samples" --check "$check_out" \
      --profile "$PROFILE" --strategy "$s" --run "$run" --position "$position" --vus "$VUS" --rate "$RATE" \
      --duration-s "$DURATION_S" --sections "$SECTIONS" --hot "$HOT" --capacity "$CAPACITY" \
      --k6-exit "$k6_exit" --out "$CSV"
  done
done

echo "Done. Summary rows appended to $CSV"
