# E1 follow-up: drop storm

Owner: Suyash.

**Question:** when many students drop at the same moment while others keep trying to register, does every freed seat go to the *first* waitlisted student, in line order, and never to someone who just walked up?

This is the check behind the waitlist rule "promote the first waiting student in the same transaction as the drop".

## The scenario

Section 1 has `CAPACITY` seats (default 20). Student ids:

| Ids | Role |
|---|---|
| `1 .. C` | **holders**: registered in setup, then all drop at the same moment |
| `C+1 .. C+W` | **the waitlist** (default 60), joined one at a time in setup, so id order is line order |
| `C+W+1 ..` | **late students** (default 200): keep trying to register for 10 s while the storm runs |

During the storm, 10 of the waitlisted students (spread through the line) also **leave**. `WAITLIST - LEAVERS` must be at least `CAPACITY`, so the waitlist can never legitimately run dry. That is what makes "a late student must never get a seat" a strict rule.

## What counts as a pass

After the storm, `check.sql` reads the database. A run **passes** only if all of these hold:

1. **Refilled:** the section is full again (`enrollment_rows == capacity`). Every freed seat went to someone on the waitlist.
2. **Counter matches the rows.**
3. **No queue jumping:** zero late students are enrolled.
4. **Line order:** nobody was promoted while a student ahead of them was still waiting.
5. **No student is on both lists**, and every holder really dropped.
6. **Nobody lost:** promoted + still waiting + left = the waitlist length.
7. k6 saw no errors.

The **naive** strategy never promotes from the waitlist, so it is *expected to fail* (late students take the freed seats). It is in the run as the proof that the check can fail. Every other strategy must pass, or `run.sh` exits non-zero.

## Run (from the repository root)

```sh
loadtest/e1-correctness/drop-storm/run.sh
```

Per run it starts a fresh Postgres, recreates the app with `STRATEGY=<name>`, resets the section, runs k6 (in a container if `k6` is not installed), checks the database, and appends a row to `results/drop_storm_summary.csv`.

| Variable | Default | Meaning |
|---|---|---|
| `STRATEGIES` | `atomic locking redis naive` | which strategies to run |
| `RUNS` | 3 | runs per strategy |
| `CAPACITY`, `WAITLIST`, `LATE`, `LEAVERS` | 20, 60, 200, 10 | scenario size |
| `STORM_S` | 10 | seconds the late students keep trying |
| `PROJECT` | `crs-storm` | compose project name. **Its volumes are deleted before every run.** |

## Files

| File | Purpose |
|---|---|
| `storm.js` | the k6 scenario (setup, then drops, late registrations, and leaves at once) |
| `reset.sql` | recreates section 1 and the students before each run |
| `check.sql` | the database verdict |
| `summarize.py` | applies the pass rules, writes the CSV row, prints PASS or FAIL |
| `run.sh` | runs it all |

Raw k6 output (`results/raw/`) is git-ignored. Commit only `results/drop_storm_summary.csv`.

## Limits

- The window in which a wrong implementation could hand a freed seat to a late student is tiny, so a pass shows the implementation is correct *under this load*, not that it is proven. The seat refill, order, and conservation checks are what make a pass meaningful.
- The Redis strategy is checked here with Redis tracking only registers and drops. Waitlist joins and leaves do not touch its counter, so it can briefly over-admit or over-reject; Postgres still decides every seat, which this test confirms.
- One machine, one section. Waitlist order across several sections is not tested here.
