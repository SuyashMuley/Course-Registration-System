-- Verdict for one drop-storm run, read from the real tables. Owner: Suyash.
-- psql -At -F, -v capacity=20 -v late_start=81 -f check.sql
-- Student ids: 1..capacity holders, capacity+1..late_start-1 the waitlist (in line order),
-- late_start.. late students.
-- Output (one row):
--   counter,enrollment_rows,promoted,still_waiting,late_enrolled,holders_still_enrolled,order_violation,both_lists
WITH enr AS (SELECT student_id FROM enrollments WHERE section_id = 1),
     wl  AS (SELECT student_id FROM waitlist    WHERE section_id = 1),
     promoted AS (SELECT student_id FROM enr WHERE student_id > :capacity AND student_id < :late_start)
SELECT (SELECT enrolled FROM sections WHERE id = 1)                          AS counter,
       (SELECT COUNT(*) FROM enr)                                            AS enrollment_rows,
       (SELECT COUNT(*) FROM promoted)                                       AS promoted,
       (SELECT COUNT(*) FROM wl)                                             AS still_waiting,
       (SELECT COUNT(*) FROM enr WHERE student_id >= :late_start)            AS late_enrolled,
       (SELECT COUNT(*) FROM enr WHERE student_id <= :capacity)              AS holders_still_enrolled,
       -- someone promoted although a student ahead of them (lower id = earlier in line) still waits
       CASE WHEN EXISTS (SELECT 1 FROM promoted p JOIN wl w ON w.student_id < p.student_id)
            THEN 1 ELSE 0 END                                                AS order_violation,
       (SELECT COUNT(*) FROM enr JOIN wl USING (student_id))                 AS both_lists;
