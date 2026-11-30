#!/usr/bin/env python3
"""Turn one E3 run into one CSV row. Owner: Suyash.

Inputs: the k6 --summary-export JSON, the Postgres samples taken during the run
(lines of "lock_waits,over_by"), and the final check.sql output
("over_enrolled_sections,counter_mismatch_sections,enrollment_rows").
"""
import argparse
import csv
import json
import os
import sys

COLUMNS = [
    "profile", "strategy", "run", "position_in_round", "vus", "rate", "duration_s", "sections", "hot", "capacity",
    "registers", "drops", "ops_per_s", "enrolled_per_s", "k6_http_reqs_per_s",
    "register_avg_ms", "register_p50_ms", "register_p95_ms", "register_p99_ms",
    "granted_p50_ms", "granted_p95_ms", "granted_p99_ms", "drop_p95_ms",
    "enrolled", "full", "already_enrolled", "errors",
    "lock_waits_mean", "lock_waits_max", "max_rows_over_capacity_seen",
    "final_over_enrolled_sections", "final_counter_mismatch_sections", "final_enrollment_rows",
    "k6_exit",
]


def values(metrics, name):
    """Stats dict of a metric; handles both flat and {"values": {...}} summary formats."""
    entry = metrics.get(name) or {}
    return entry.get("values", entry)


def stat(metrics, name, key):
    return float(values(metrics, name).get(key, 0) or 0)


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--summary", required=True)
    p.add_argument("--samples", required=True)
    p.add_argument("--check", required=True)
    p.add_argument("--out", required=True)
    for name in ("profile", "strategy"):
        p.add_argument(f"--{name}", required=True)
    for name in ("run", "position", "vus", "rate", "duration-s", "sections", "capacity", "k6-exit"):
        p.add_argument(f"--{name}", required=True, type=int)
    p.add_argument("--hot", required=True, type=float)
    a = p.parse_args()

    if not os.path.exists(a.summary):
        sys.exit(f"no k6 summary at {a.summary}; see the matching .k6.txt for the reason")
    with open(a.summary) as f:
        metrics = json.load(f)["metrics"]

    lock_waits, over = [], []
    with open(a.samples) as f:
        for line in f:
            parts = line.strip().split(",")
            if len(parts) == 2 and all(x.lstrip("-").isdigit() for x in parts):
                lock_waits.append(int(parts[0]))
                over.append(int(parts[1]))

    check = a.check.strip().split(",")
    if len(check) != 3:
        sys.exit(f"unexpected check.sql output: {a.check!r}")

    registers = int(stat(metrics, "e3_register_total", "count"))
    drops = int(stat(metrics, "e3_drop_total", "count"))
    row = {
        "profile": a.profile, "strategy": a.strategy, "run": a.run, "position_in_round": a.position, "vus": a.vus,
        "rate": a.rate, "duration_s": a.duration_s, "sections": a.sections, "hot": a.hot,
        "capacity": a.capacity,
        "registers": registers, "drops": drops,
        "ops_per_s": round((registers + drops) / a.duration_s, 1),
        "enrolled_per_s": round(stat(metrics, "e3_enrolled", "count") / a.duration_s, 1),
        "k6_http_reqs_per_s": round(stat(metrics, "http_reqs", "rate"), 1),
        "register_avg_ms": round(stat(metrics, "register_ms", "avg"), 2),
        "register_p50_ms": round(stat(metrics, "register_ms", "med"), 2),
        "register_p95_ms": round(stat(metrics, "register_ms", "p(95)"), 2),
        "register_p99_ms": round(stat(metrics, "register_ms", "p(99)"), 2),
        "granted_p50_ms": round(stat(metrics, "register_granted_ms", "med"), 2),
        "granted_p95_ms": round(stat(metrics, "register_granted_ms", "p(95)"), 2),
        "granted_p99_ms": round(stat(metrics, "register_granted_ms", "p(99)"), 2),
        "drop_p95_ms": round(stat(metrics, "drop_ms", "p(95)"), 2),
        "enrolled": int(stat(metrics, "e3_enrolled", "count")),
        "full": int(stat(metrics, "e3_full", "count")),
        "already_enrolled": int(stat(metrics, "e3_already_enrolled", "count")),
        "errors": int(stat(metrics, "e3_errors", "count")),
        "lock_waits_mean": round(sum(lock_waits) / len(lock_waits), 2) if lock_waits else "",
        "lock_waits_max": max(lock_waits) if lock_waits else "",
        "max_rows_over_capacity_seen": max(over) if over else "",
        "final_over_enrolled_sections": check[0],
        "final_counter_mismatch_sections": check[1],
        "final_enrollment_rows": check[2],
        "k6_exit": a.k6_exit,
    }

    new_file = not os.path.exists(a.out)
    with open(a.out, "a", newline="") as f:
        w = csv.DictWriter(f, fieldnames=COLUMNS)
        if new_file:
            w.writeheader()
        w.writerow(row)
    print(
        f"  {a.strategy:8s} round {a.run} pos {a.position}: {row['ops_per_s']} ops/s ({row['enrolled_per_s']} seats granted/s), register p95 {row['register_p95_ms']} ms (granted p95 {row['granted_p95_ms']} ms), "
        f"errors {row['errors']}, max over capacity seen {row['max_rows_over_capacity_seen']}, "
        f"lock waits mean {row['lock_waits_mean']}"
    )


if __name__ == "__main__":
    main()
