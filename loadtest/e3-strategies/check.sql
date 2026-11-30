-- Final consistency check after an E3 run. Owner: Suyash.
-- Output: over_enrolled_sections,counter_mismatch_sections,enrollment_rows  (run with psql -At -F,)
-- Counts real enrollment rows, not the sections.enrolled counter, because the naive
-- strategy can leave the two out of step.
SELECT COALESCE(SUM(CASE WHEN c.cnt > s.capacity THEN 1 ELSE 0 END), 0) AS over_enrolled_sections,
       COALESCE(SUM(CASE WHEN c.cnt <> s.enrolled THEN 1 ELSE 0 END), 0) AS counter_mismatch_sections,
       COALESCE(SUM(c.cnt), 0)                                           AS enrollment_rows
FROM sections s
CROSS JOIN LATERAL (SELECT COUNT(*) AS cnt FROM enrollments e WHERE e.section_id = s.id) c;
