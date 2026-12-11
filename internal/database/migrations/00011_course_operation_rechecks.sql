-- +goose Up
SET LOCAL search_path = provider;
-- A withdrawn course's suspension queued again by the sweep, to find
-- enrollments made at the platform since. Re-checks wait behind new work.
ALTER TABLE lms_course_operations ADD COLUMN recheck boolean NOT NULL DEFAULT false;

-- +goose Down
SET LOCAL search_path = provider;
ALTER TABLE lms_course_operations DROP COLUMN recheck;
