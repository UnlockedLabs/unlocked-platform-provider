-- +goose Up
SET LOCAL search_path = provider;
-- Platforms with no single sign-on (Kolibri) sign a resident in with a
-- one-time password set on their account at launch. Each launch leaves a row
-- here; once due, the worker sets a new random password nobody is told, so
-- the launch's stops working, and removes the row. One row per account.
CREATE TABLE lms_sign_in_rotations (
 provider_id bigint NOT NULL REFERENCES provider.provider_platforms(id),
 student_id text NOT NULL CHECK(length(student_id) BETWEEN 1 AND 255),
 due_at timestamptz NOT NULL,
 PRIMARY KEY (provider_id, student_id)
);

-- +goose Down
SET LOCAL search_path = provider;
DROP TABLE lms_sign_in_rotations;
