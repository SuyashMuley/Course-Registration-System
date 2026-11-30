// E3: strategy performance under load. Owner: Suyash.
//
// Every virtual user (VU) is one student who loops: register for a section, and if the
// seat was granted, drop it again. Dropping keeps the seats cycling, so every strategy
// keeps doing real writes on the same section rows for the whole run instead of going
// quiet once the section is full. What differs between strategies is how fast they
// answer and how much work reaches Postgres.
//
// Two load models:
//   closed loop (default)  VUS students run flat out for DURATION. Measures the throughput
//                          each strategy can sustain with the same concurrency.
//   open loop (RATE > 0)   RATE iterations per second arrive no matter how slow the
//                          server is. Measures latency at the same offered load.
//
// Environment variables (all optional; run.sh sets them):
//   BASE_URL   default http://localhost:8080
//   STRATEGY   label only, printed in the result line (the server decides the real one)
//   VUS        default 100       students looping at once (closed loop), or preallocated VUs
//   DURATION   default 30s
//   RATE       default 0         iterations per second; 0 means closed loop
//   SECTIONS   default 1         sections 1..SECTIONS must exist (run reset.sql first)
//   HOT        default 1         when SECTIONS > 1, fraction of requests aimed at section 1
//   STUDENTS   default 1000      students 1..STUDENTS must exist; VUS must not exceed it

import http from 'k6/http';
import { check, fail, sleep } from 'k6';
import { Counter, Trend } from 'k6/metrics';

const BASE_URL = __ENV.BASE_URL || 'http://localhost:8080';
const STRATEGY = __ENV.STRATEGY || 'unknown';
const VUS = Number(__ENV.VUS || 100);
const DURATION = __ENV.DURATION || '30s';
const RATE = Number(__ENV.RATE || 0);
const SECTIONS = Number(__ENV.SECTIONS || 1);
const HOT = Number(__ENV.HOT || 1);
const STUDENTS = Number(__ENV.STUDENTS || 1000);

// Counters (shown in the k6 summary and read by summarize.py).
const registerTotal = new Counter('e3_register_total');
const dropTotal = new Counter('e3_drop_total');
const enrolled = new Counter('e3_enrolled');
const full = new Counter('e3_full');
const alreadyEnrolled = new Counter('e3_already_enrolled');
const dropNotEnrolled = new Counter('e3_drop_not_enrolled');
const errors = new Counter('e3_errors'); // 5xx, 404, timeouts, unreadable answers
const registerMs = new Trend('register_ms', true);
const grantedMs = new Trend('register_granted_ms', true); // latency of registrations that GRANTED a seat
const dropMs = new Trend('drop_ms', true);

// 409 (full / already enrolled / not enrolled) is a correct answer, not a failure.
http.setResponseCallback(http.expectedStatuses(200, 409));

const scenario = RATE > 0
  ? {
      executor: 'constant-arrival-rate',
      rate: RATE,
      timeUnit: '1s',
      duration: DURATION,
      preAllocatedVUs: VUS,
      maxVUs: Math.min(STUDENTS, VUS * 2),
    }
  : { executor: 'constant-vus', vus: VUS, duration: DURATION };

export const options = {
  scenarios: { load: scenario },
  summaryTrendStats: ['avg', 'min', 'med', 'max', 'p(90)', 'p(95)', 'p(99)'],
  thresholds: { e3_errors: ['count==0'] }, // any real error fails the run (non-zero exit)
};

const headers = { 'Content-Type': 'application/json' };

function post(path, studentId, sectionId, name) {
  return http.post(
    `${BASE_URL}${path}`,
    JSON.stringify({ student_id: studentId, section_id: sectionId }),
    { headers, tags: { name } },
  );
}

function statusOf(res) {
  try {
    return res.json('status');
  } catch (_) {
    return '';
  }
}

function pickSection() {
  if (SECTIONS <= 1) return 1;
  if (Math.random() < HOT) return 1;
  return 2 + Math.floor(Math.random() * (SECTIONS - 1));
}

export function setup() {
  if (VUS > STUDENTS) fail(`VUS (${VUS}) must not exceed STUDENTS (${STUDENTS})`);
  for (let i = 0; i < 30; i++) {
    if (http.get(`${BASE_URL}/healthz`, { tags: { name: 'healthz' } }).status === 200) break;
    if (i === 29) fail(`service not healthy at ${BASE_URL}`);
    sleep(1);
  }
  for (const id of [1, SECTIONS]) {
    const res = http.get(`${BASE_URL}/sections/${id}`, { tags: { name: 'section' } });
    if (res.status !== 200) fail(`section ${id} missing (HTTP ${res.status}); run reset.sql first`);
    if (res.json('enrolled') !== 0) fail(`section ${id} is not empty; run reset.sql first`);
  }
}

export default function () {
  const studentId = ((__VU - 1) % STUDENTS) + 1; // one student per VU: no cross-VU duplicates
  const sectionId = pickSection();

  const reg = post('/register', studentId, sectionId, 'register');
  registerTotal.add(1);
  registerMs.add(reg.timings.duration);
  const regStatus = statusOf(reg);

  let holdsSeat = false;
  if (reg.status === 200 && regStatus === 'enrolled') {
    enrolled.add(1);
    grantedMs.add(reg.timings.duration);
    holdsSeat = true;
  } else if (reg.status === 409 && regStatus === 'full') {
    full.add(1);
  } else if (reg.status === 409 && regStatus === 'already_enrolled') {
    alreadyEnrolled.add(1);
    holdsSeat = true; // clean up a seat left over from an earlier iteration
  } else {
    errors.add(1);
  }
  check(reg, { 'register answered 200 or 409': (r) => r.status === 200 || r.status === 409 });

  if (holdsSeat) {
    const drop = post('/drop', studentId, sectionId, 'drop');
    dropTotal.add(1);
    dropMs.add(drop.timings.duration);
    const dropStatus = statusOf(drop);
    if (drop.status === 200 && dropStatus === 'dropped') {
      // seat released
    } else if (drop.status === 409 && dropStatus === 'not_enrolled') {
      dropNotEnrolled.add(1);
    } else {
      errors.add(1);
    }
  }
}

export function teardown() {
  console.log(
    `E3_RESULT strategy=${STRATEGY} vus=${VUS} duration=${DURATION} rate=${RATE} sections=${SECTIONS} hot=${HOT}`,
  );
}
