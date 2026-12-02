// E1 follow-up: DROP STORM. Owner: Suyash.
//
// Question: when many students drop at the same moment while others keep trying to
// register, does every freed seat go to the FIRST waitlisted student, in order?
//
// Layout (student ids, section 1 with CAPACITY seats):
//   1 .. C            holders. Registered in setup(), then all DROP at the same moment.
//   C+1 .. C+W        the waitlist, joined one at a time in setup(), so id order = line order.
//   C+W+1 .. C+W+L    "late" students. During the storm they keep trying to /register.
//                     While anyone is still waiting, a late student must NEVER get a seat.
//   LEAVERS of the waitlisted students (spread through the line) leave during the storm.
//
// The three groups run at once (k6 scenarios). This script only counts what the API
// answered; the real verdict comes from check.sql, which looks at the database after the
// storm (see run.sh). A late student who is enrolled is also flagged here, as a fast signal.
//
// Environment variables (run.sh sets them):
//   BASE_URL [http://localhost:8080]  STRATEGY (label)  CAPACITY [20]  WAITLIST [60]
//   LATE [200]  LEAVERS [10]  STORM_S [10]   (WAITLIST - LEAVERS must be >= CAPACITY)

import http from 'k6/http';
import exec from 'k6/execution';
import { fail, sleep } from 'k6';
import { Counter } from 'k6/metrics';

const BASE_URL = __ENV.BASE_URL || 'http://localhost:8080';
const STRATEGY = __ENV.STRATEGY || 'unknown';
const C = Number(__ENV.CAPACITY || 20);
const W = Number(__ENV.WAITLIST || 60);
const L = Number(__ENV.LATE || 200);
const LEAVERS = Number(__ENV.LEAVERS || 10);
const STORM_S = Number(__ENV.STORM_S || 10);
const SECTION = 1;
const LATE_START = C + W + 1;

const dropsOk = new Counter('storm_drops_ok');
const dropsOther = new Counter('storm_drops_other');
const lateAttempts = new Counter('late_attempts');
const lateFull = new Counter('late_full');
const lateEnrolled = new Counter('late_enrolled'); // VIOLATION: a late student got a seat
const leavesOk = new Counter('leaves_ok');
const leavesTooLate = new Counter('leaves_too_late'); // already promoted: fine
const errors = new Counter('storm_errors');

http.setResponseCallback(http.expectedStatuses(200, 409));

const scenarios = {
  drops: { executor: 'shared-iterations', vus: Math.min(C, 50), iterations: C, maxDuration: '60s', exec: 'dropHolder' },
  late: { executor: 'constant-vus', vus: L, duration: `${STORM_S}s`, exec: 'lateRegister' },
};
if (LEAVERS > 0) {
  scenarios.leavers = {
    executor: 'shared-iterations', vus: Math.min(LEAVERS, 10), iterations: LEAVERS,
    maxDuration: '60s', exec: 'leaveWaiting',
  };
}

export const options = {
  scenarios,
  thresholds: {
    late_enrolled: ['count==0'], // a late student must never jump the waitlist
    storm_errors: ['count==0'],
  },
};

const headers = { 'Content-Type': 'application/json' };
const post = (path, studentId) =>
  http.post(`${BASE_URL}${path}`, JSON.stringify({ student_id: studentId, section_id: SECTION }),
    { headers, tags: { name: path } });
const statusOf = (res) => { try { return res.json('status'); } catch (_) { return ''; } };

export function setup() {
  if (W - LEAVERS < C) fail(`WAITLIST - LEAVERS (${W - LEAVERS}) must be >= CAPACITY (${C}), or the waitlist could legitimately run dry`);
  for (let i = 0; i < 30; i++) {
    if (http.get(`${BASE_URL}/healthz`).status === 200) break;
    if (i === 29) fail(`service not healthy at ${BASE_URL}`);
    sleep(1);
  }
  const sec = http.get(`${BASE_URL}/sections/${SECTION}`);
  if (sec.status !== 200 || sec.json('capacity') !== C || sec.json('enrolled') !== 0) {
    fail(`section ${SECTION} must exist, be empty, and have capacity ${C}; run reset.sql first`);
  }

  // Fill the section: the holders.
  for (let id = 1; id <= C; id++) {
    const res = post('/register', id);
    if (res.status !== 200) fail(`holder ${id} could not register: ${res.status} ${res.body}`);
  }
  // Queue the waitlist one student at a time, so line order is exactly id order.
  for (let i = 1; i <= W; i++) {
    const res = post('/waitlist/join', C + i);
    if (res.status !== 200 || res.json('position') !== i) {
      fail(`waitlist join ${C + i} expected position ${i}, got ${res.status} ${res.body}`);
    }
  }
}

export function dropHolder() {
  const studentId = exec.scenario.iterationInTest + 1; // 1..C
  const res = post('/drop', studentId);
  if (res.status === 200 && statusOf(res) === 'dropped') dropsOk.add(1);
  else if (res.status === 409) dropsOther.add(1); // not_enrolled etc.
  else errors.add(1);
}

export function lateRegister() {
  const studentId = LATE_START + exec.vu.idInInstance - 1; // one late student per VU
  const res = post('/register', studentId);
  lateAttempts.add(1);
  const s = statusOf(res);
  if (res.status === 200 && s === 'enrolled') lateEnrolled.add(1);
  else if (res.status === 409 && s === 'full') lateFull.add(1);
  else if (res.status === 409 && s === 'already_enrolled') lateEnrolled.add(1);
  else errors.add(1);
  sleep(0.02);
}

export function leaveWaiting() {
  const step = Math.max(1, Math.floor(W / LEAVERS));
  const studentId = C + 1 + exec.scenario.iterationInTest * step; // spread through the line
  const res = post('/waitlist/leave', studentId);
  const s = statusOf(res);
  if (res.status === 200 && s === 'left') leavesOk.add(1);
  else if (res.status === 409 && s === 'not_waitlisted') leavesTooLate.add(1);
  else errors.add(1);
}

export function teardown() {
  console.log(`DROP_STORM_RESULT strategy=${STRATEGY} capacity=${C} waitlist=${W} late=${L} leavers=${LEAVERS}`);
}
