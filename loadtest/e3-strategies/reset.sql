-- Reset the database for one E3 run. Owner: Suyash.
-- Run with psql variables, for example:
--   psql -v sections=1 -v capacity=10 -v waitlist_cap=0 -v students=1000 -f reset.sql
-- Removes ALL enrollments, waitlist rows and sections, then recreates sections 1..:sections
-- with :capacity seats, and makes sure students 1..:students exist.
BEGIN;
TRUNCATE waitlist, enrollments;
DELETE FROM sections;
INSERT INTO students (id)
SELECT g FROM generate_series(1, :students) AS g
ON CONFLICT (id) DO NOTHING;
INSERT INTO sections (id, capacity, waitlist_cap, enrolled)
SELECT g, :capacity, :waitlist_cap, 0 FROM generate_series(1, :sections) AS g;
COMMIT;
