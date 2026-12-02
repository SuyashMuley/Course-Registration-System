#!/usr/bin/env bash
# Drop-storm check for each seat strategy. Owner: Suyash.
#
#   loadtest/e1-correctness/drop-storm/run.sh
#   STRATEGIES="atomic" RUNS=1 loadtest/e1-correctness/drop-storm/run.sh
#
# Per run: fresh Postgres, app recreated with STRATEGY=<name>, reset, k6 storm, then the
# database verdict (check.sql). Appends one row to results/drop_storm_summary.csv and prints
# PASS or FAIL. The naive strategy never promotes from the waitlist, so it is EXPECTED to
# fail; every other strategy must pass or this script exits non-zero.
#
# WARNING: the compose project's volumes are deleted before every run (default project
# crs-storm, separate from your own crs stack). Needs Docker. Settings [defaults]:
#   STRATEGIES [atomic locking redis naive]  RUNS [3]  CAPACITY [20]  WAITLIST [60]
#   LATE [200]  LEAVERS [10]  STORM_S [10]  PROJECT [crs-storm]  RESULTS_DIR [here/results]
set -euo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
ROOT="$(cd "$HERE/../../.." && pwd)"
cd "$ROOT"

STRATEGIES="${STRATEGIES:-atomic locking redis naive}"
RUNS="${RUNS:-3}"
CAPACITY="${CAPACITY:-20}"
WAITLIST="${WAITLIST:-60}"
LATE="${LATE:-200}"
LEAVERS="${LEAVERS:-10}"
STORM_S="${STORM_S:-10}"
PROJECT="${PROJECT:-crs-storm}"
RESULTS_DIR="${RESULTS_DIR:-$HERE/results}"
K6_IMAGE="${K6_IMAGE:-grafana/k6:1.0.0}"
EXPECTED_TO_FAIL="naive"

STUDENTS=$((CAPACITY + WAITLIST + LATE))
LATE_START=$((CAPACITY + WAITLIST + 1))
RAW="$RESULTS_DIR/raw"
CSV="$RESULTS_DIR/drop_storm_summary.csv"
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
  local args=(-e "STRATEGY=$1" -e "CAPACITY=$CAPACITY" -e "WAITLIST=$WAITLIST" -e "LATE=$LATE"
              -e "LEAVERS=$LEAVERS" -e "STORM_S=$STORM_S")
  if command -v k6 >/dev/null 2>&1; then
    k6 run -e BASE_URL=http://localhost:8080 "${args[@]}" --summary-export="$RAW/$2" "$HERE/storm.js"
  else
    docker run --rm --network "${PROJECT}_default" -v "$HERE:/storm:ro" -v "$RAW:/out" \
      "$K6_IMAGE" run -e BASE_URL=http://app:8080 "${args[@]}" --summary-export="/out/$2" /storm/storm.js
  fi
}

trap '"${COMPOSE[@]}" down -v >/dev/null 2>&1 || true' EXIT

echo "Drop storm: strategies=[$STRATEGIES] runs=$RUNS capacity=$CAPACITY waitlist=$WAITLIST late=$LATE leavers=$LEAVERS"
"${COMPOSE[@]}" build app
unexpected_failures=0
for run in $(seq 1 "$RUNS"); do
  for s in $STRATEGIES; do
    echo "=== $s run $run / $RUNS"
    "${COMPOSE[@]}" down -v >/dev/null 2>&1
    "${COMPOSE[@]}" up -d --wait postgres redis >/dev/null
    STRATEGY="$s" "${COMPOSE[@]}" up -d --force-recreate app >/dev/null
    wait_healthy
    psql_ -q -v capacity="$CAPACITY" -v waitlist_cap="$WAITLIST" -v students="$STUDENTS" \
      < "$HERE/reset.sql" >/dev/null

    base="$s-run$run"
    set +e
    run_k6 "$s" "$base.json" > "$RAW/$base.k6.txt" 2>&1
    k6_exit=$?
    set -e

    check="$(psql_ -At -F, -v capacity="$CAPACITY" -v late_start="$LATE_START" < "$HERE/check.sql")"
    verdict="$(python3 "$HERE/summarize.py" --summary "$RAW/$base.json" --check "$check" \
      --strategy "$s" --run "$run" --capacity "$CAPACITY" --waitlist "$WAITLIST" --late "$LATE" \
      --leavers "$LEAVERS" --k6-exit "$k6_exit" --out "$CSV")"
    echo "$verdict"
    case "$verdict" in
      *"PASS"*) ;;
      *) if [ "$s" != "$EXPECTED_TO_FAIL" ]; then unexpected_failures=$((unexpected_failures + 1)); fi ;;
    esac
  done
done

echo "Done. Rows appended to $CSV"
if [ "$unexpected_failures" -gt 0 ]; then
  echo "FAILED: $unexpected_failures run(s) of a strategy that is supposed to pass" >&2
  exit 1
fi
