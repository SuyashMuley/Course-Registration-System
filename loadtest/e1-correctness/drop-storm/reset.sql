-- Reset for one drop-storm run. Owner: Suyash.
-- psql -v capacity=20 -v waitlist_cap=60 -v students=280 -f reset.sql
-- Deletes ALL enrollments, waitlist rows and sections, then recreates section 1.
BEGIN;
TRUNCATE waitlist, enrollments;
DELETE FROM sections;
INSERT INTO students (id)
SELECT g FROM generate_series(1, :students) AS g
ON CONFLICT (id) DO NOTHING;
INSERT INTO sections (id, capacity, waitlist_cap, enrolled)
VALUES (1, :capacity, :waitlist_cap, 0);
COMMIT;
