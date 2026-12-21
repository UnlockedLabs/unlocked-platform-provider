-- +goose Up
-- Platform accounts staff marked as not a resident's, such as a vendor's
-- test student or a staff member in a student role. An account with no
-- resident link counts as unresolved and holds back withdrawals and
-- restrictions; once marked, it no longer does. A mark is for the whole
-- platform, and is ignored once the account is linked to a resident.
SET LOCAL lock_timeout = '5s';
SET LOCAL search_path = provider;

CREATE TABLE lms_non_resident_accounts (
 provider_id bigint NOT NULL REFERENCES provider.provider_platforms(id),
 external_user_id text NOT NULL CHECK(length(external_user_id) BETWEEN 1 AND 128),
 facility_id bigint NOT NULL REFERENCES public.facilities(id),
 actor_id bigint NOT NULL REFERENCES public.users(id),
 created_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY (provider_id, external_user_id)
);

-- +goose Down
-- Rollback is refused like 00002's: staff decisions must not be silently
-- discarded. Only a development reset drops them.
-- +goose StatementBegin
DO $$ BEGIN
 IF current_setting('platform_provider.drop_workflow', true) IS DISTINCT FROM 'on' THEN
  RAISE EXCEPTION 'Export and explicitly migrate LMS workflow state before rolling back this migration';
 END IF;
END $$;
-- +goose StatementEnd
SET LOCAL lock_timeout = '5s';
SET LOCAL search_path = provider;
DROP TABLE lms_non_resident_accounts;
