#!/usr/bin/env python3
"""Turn one drop-storm run into a CSV row and a PASS/FAIL verdict. Owner: Suyash.

PASS needs ALL of:
  - the section is full again (enrollment_rows == capacity): every freed seat was refilled
  - the counter equals the real rows
  - no late student got a seat while people were waiting (late_enrolled == 0, in the database)
  - promotion followed line order (order_violation == 0)
  - no student on both lists, and every holder dropped
  - nobody was lost: promoted + still_waiting + leaves_ok == waitlist length
  - k6 saw no errors (exit code 0)
"""
import argparse
import csv
import json
import os
import sys

COLUMNS = ["strategy", "run", "capacity", "waitlist", "late", "leavers",
           "drops_ok", "late_attempts", "late_full", "late_enrolled_api", "leaves_ok", "leaves_too_late",
           "counter", "enrollment_rows", "promoted", "still_waiting", "late_enrolled_db",
           "holders_still_enrolled", "order_violation", "both_lists", "k6_exit", "verdict", "failed_checks"]


def main():
    p = argparse.ArgumentParser()
    for name in ("summary", "check", "strategy", "out"):
        p.add_argument(f"--{name}", required=True)
    for name in ("run", "capacity", "waitlist", "late", "leavers", "k6-exit"):
        p.add_argument(f"--{name}", required=True, type=int)
    a = p.parse_args()

    if not os.path.exists(a.summary):
        sys.exit(f"no k6 summary at {a.summary}; see the matching .k6.txt for the reason")
    metrics = json.load(open(a.summary))["metrics"]
    count = lambda n: int((metrics.get(n, {}).get("values", metrics.get(n, {}))).get("count", 0) or 0)

    parts = a.check.strip().split(",")
    if len(parts) != 8:
        sys.exit(f"unexpected check.sql output: {a.check!r}")
    (counter, rows, promoted, waiting, late_db, holders, order_v, both) = [int(x) for x in parts]
    leaves_ok = count("leaves_ok")

    failed = []
    if rows != a.capacity:
        failed.append(f"section not refilled ({rows} of {a.capacity} seats taken)")
    if counter != rows:
        failed.append(f"counter {counter} != rows {rows}")
    if late_db != 0:
        failed.append(f"{late_db} late student(s) jumped the waitlist")
    if order_v != 0:
        failed.append("promotion out of line order")
    if both != 0:
        failed.append(f"{both} student(s) on both lists")
    if holders != 0:
        failed.append(f"{holders} holder(s) still enrolled")
    if promoted + waiting + leaves_ok != a.waitlist:
        failed.append(f"students lost: promoted {promoted} + waiting {waiting} + left {leaves_ok} != {a.waitlist}")
    if a.k6_exit != 0 and late_db == 0:  # a k6 failure caused only by late_enrolled is already reported above
        failed.append(f"k6 exit code {a.k6_exit}")

    verdict = "FAIL" if failed else "PASS"
    row = {
        "strategy": a.strategy, "run": a.run, "capacity": a.capacity, "waitlist": a.waitlist,
        "late": a.late, "leavers": a.leavers,
        "drops_ok": count("storm_drops_ok"), "late_attempts": count("late_attempts"),
        "late_full": count("late_full"), "late_enrolled_api": count("late_enrolled"),
        "leaves_ok": leaves_ok, "leaves_too_late": count("leaves_too_late"),
        "counter": counter, "enrollment_rows": rows, "promoted": promoted, "still_waiting": waiting,
        "late_enrolled_db": late_db, "holders_still_enrolled": holders,
        "order_violation": order_v, "both_lists": both, "k6_exit": a.k6_exit,
        "verdict": verdict, "failed_checks": "; ".join(failed),
    }
    new = not os.path.exists(a.out)
    with open(a.out, "a", newline="") as f:
        w = csv.DictWriter(f, fieldnames=COLUMNS)
        if new:
            w.writeheader()
        w.writerow(row)
    detail = "; ".join(failed) if failed else (
        f"{rows}/{a.capacity} seats refilled from the waitlist in order, {row['late_attempts']} late attempts all refused")
    print(f"  {a.strategy:8s} run {a.run}: {verdict} - {detail}")


if __name__ == "__main__":
    main()
