-- +goose Up
SET LOCAL search_path = provider;
-- Where a platform publishes its SAML service provider metadata, and the
-- signing certificates read from it. A platform that signs its sign-in
-- requests (Essential Education) is checked against these; the service
-- re-reads the metadata every few hours so a replaced certificate is picked
-- up, and keeps the last good certificates when a read fails.
ALTER TABLE lms_saml_service_providers
 ADD COLUMN metadata_url text NOT NULL DEFAULT '' CHECK(length(metadata_url) <= 2048),
 ADD COLUMN signing_certificates text NOT NULL DEFAULT '',
 ADD COLUMN metadata_read_at timestamptz,
 ADD COLUMN metadata_tried_at timestamptz;

-- +goose Down
SET LOCAL search_path = provider;
ALTER TABLE lms_saml_service_providers
 DROP COLUMN metadata_url,
 DROP COLUMN signing_certificates,
 DROP COLUMN metadata_read_at,
 DROP COLUMN metadata_tried_at;
