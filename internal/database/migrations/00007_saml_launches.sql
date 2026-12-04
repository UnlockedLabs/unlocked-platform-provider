-- +goose Up
SET LOCAL search_path = provider;
-- The course a resident last chose in UnlockEd on a platform that starts its
-- own SAML sign-ins (Essential Education). Launching sends the resident to
-- the platform, which then asks UnlockEd who they are; the sign-in names
-- this course first so the platform opens it. One row per resident and
-- platform, used once and only while fresh.
CREATE TABLE lms_saml_launches (
 provider_id bigint NOT NULL REFERENCES provider.provider_platforms(id),
 user_id bigint NOT NULL REFERENCES public.users(id),
 course_id text NOT NULL CHECK(length(course_id) BETWEEN 1 AND 255),
 created_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY (provider_id, user_id)
);

-- +goose Down
SET LOCAL search_path = provider;
DROP TABLE lms_saml_launches;
