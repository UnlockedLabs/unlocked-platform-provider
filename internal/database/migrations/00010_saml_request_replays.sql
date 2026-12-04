-- +goose Up
SET LOCAL search_path = provider;
-- The signed SAML sign-in requests UnlockEd has answered, kept until they'd
-- expire anyway, so a captured request can't be answered twice. Shared by
-- every serve instance.
CREATE TABLE lms_saml_request_replays (
 key text PRIMARY KEY CHECK(length(key) BETWEEN 1 AND 2048),
 expires_at timestamptz NOT NULL
);

-- +goose Down
SET LOCAL search_path = provider;
DROP TABLE lms_saml_request_replays;
