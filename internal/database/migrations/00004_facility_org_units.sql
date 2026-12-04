-- +goose Up
SET LOCAL search_path = provider;
-- The organizational unit in the provider that a facility's residents belong
-- to: an Essential Education school ID, a Brightspace org unit, and so on.
-- Accounts the connector creates for the facility's residents are placed
-- there. One per platform and facility.
CREATE TABLE lms_facility_org_units (
 provider_id bigint NOT NULL REFERENCES provider.provider_platforms(id),
 facility_id bigint NOT NULL REFERENCES public.facilities(id),
 org_unit_id text NOT NULL CHECK(org_unit_id ~ '^[A-Za-z0-9_.:-]{1,64}$'),
 actor_id bigint NOT NULL REFERENCES public.users(id),
 updated_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY (provider_id, facility_id)
);

-- +goose Down
SET LOCAL search_path = provider;
DROP TABLE lms_facility_org_units;
