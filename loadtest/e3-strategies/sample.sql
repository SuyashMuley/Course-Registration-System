-- One sample taken every ~0.5 s DURING a run by run.sh. Owner: Suyash.
-- Output: sessions_waiting_on_locks,max_rows_over_capacity
--   sessions_waiting_on_locks  backends blocked on a heavyweight/row lock right now (lock waits)
--   max_rows_over_capacity     worst over-enrollment seen at this instant, from real rows
SELECT (SELECT COUNT(*) FROM pg_stat_activity
         WHERE datname = current_database() AND wait_event_type = 'Lock') AS lock_waits,
       (SELECT COALESCE(MAX(GREATEST(c.cnt - s.capacity, 0)), 0)
          FROM sections s
          JOIN (SELECT section_id, COUNT(*) AS cnt FROM enrollments GROUP BY section_id) c
            ON c.section_id = s.id) AS over_by;
