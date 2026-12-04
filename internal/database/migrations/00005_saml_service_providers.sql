-- +goose Up
SET LOCAL search_path = provider;
-- A platform whose students sign in through UnlockEd as a SAML identity
-- provider: the platform's service provider entity ID and the assertion
-- consumer service URL UnlockEd posts signed assertions to. Both come from
-- the platform (for Essential Education, from its support team).
CREATE TABLE lms_saml_service_providers (
 provider_id bigint PRIMARY KEY REFERENCES provider.provider_platforms(id),
 entity_id text NOT NULL UNIQUE CHECK(length(entity_id) BETWEEN 1 AND 512),
 acs_url text NOT NULL CHECK(length(acs_url) BETWEEN 1 AND 2048),
 actor_id bigint NOT NULL REFERENCES public.users(id),
 updated_at timestamptz NOT NULL DEFAULT now()
);

-- +goose Down
SET LOCAL search_path = provider;
DROP TABLE lms_saml_service_providers;
