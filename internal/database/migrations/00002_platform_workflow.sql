-- +goose Up
-- The Learning Platforms tables. Platforms are provider.provider_platforms;
-- residents and facilities are core's, which the provider role reads. Goose
-- runs this in one transaction, so a failure leaves the database as it was.
--
-- Each foreign key onto users and facilities briefly locks that table. If a
-- long query holds one first, this gives up instead of queueing every later
-- query behind it; the transaction rolls back and the migration can run
-- again.
SET LOCAL lock_timeout = '5s';

-- Subscriptions, seats and approvals are scoped to facilities.
GRANT SELECT ON public.facilities TO provider;

-- Unqualified names resolve to the provider schema.
SET LOCAL search_path = provider;

-- Course approvals, enforcement settings, resident assignments,
-- suspend/resume operations and their history. A recheck operation is a
-- withdrawn course's suspension queued again by the sweep, to find
-- enrollments made at the platform since; it waits behind new work.
CREATE TABLE platform_course_policies (
 id bigserial PRIMARY KEY, provider_id bigint NOT NULL REFERENCES provider.provider_platforms(id),
 facility_id bigint NOT NULL REFERENCES public.facilities(id), course_id text NOT NULL,
 decision text NOT NULL CHECK(decision IN ('approved','withdrawn')), revision integer NOT NULL DEFAULT 1,
 actor_id bigint NOT NULL REFERENCES public.users(id), updated_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE(provider_id,facility_id,course_id)
);
CREATE TABLE platform_course_settings (
 id bigserial PRIMARY KEY, provider_id bigint NOT NULL REFERENCES provider.provider_platforms(id),
 facility_id bigint NOT NULL REFERENCES public.facilities(id), enabled boolean NOT NULL DEFAULT false,
 actor_id bigint NOT NULL REFERENCES public.users(id), updated_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE(provider_id,facility_id)
);
CREATE TABLE platform_course_assignments (
 id bigserial PRIMARY KEY, provider_id bigint NOT NULL REFERENCES provider.provider_platforms(id),
 facility_id bigint NOT NULL REFERENCES public.facilities(id), course_id text NOT NULL,
 user_id bigint NOT NULL REFERENCES public.users(id), enrollment_id text NOT NULL,
 desired text NOT NULL CHECK(desired IN ('active','inactive')), observed text NOT NULL DEFAULT 'unknown',
 updated_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE(provider_id,facility_id,enrollment_id)
);
CREATE TABLE platform_course_operations (
 id bigserial PRIMARY KEY, operation_key text NOT NULL UNIQUE,
 provider_id bigint NOT NULL REFERENCES provider.provider_platforms(id),
 facility_id bigint NOT NULL REFERENCES public.facilities(id), course_id text NOT NULL,
 user_id bigint NOT NULL DEFAULT 0, action text NOT NULL CHECK(action IN ('suspend','resume','move_role')),
 revision integer NOT NULL, actor_id bigint NOT NULL REFERENCES public.users(id),
 status text NOT NULL DEFAULT 'pending', attempts integer NOT NULL DEFAULT 0, message text NOT NULL DEFAULT '',
 unresolved integer NOT NULL DEFAULT 0, next_at timestamptz NOT NULL DEFAULT now(),
 updated_at timestamptz NOT NULL DEFAULT now(), created_at timestamptz NOT NULL DEFAULT now(),
 recheck boolean NOT NULL DEFAULT false
);
CREATE INDEX platform_course_operations_pending ON platform_course_operations(status,next_at);
-- The institution page's newest operations at a facility.
CREATE INDEX platform_course_operations_facility ON platform_course_operations(provider_id,facility_id,id);
-- A resident's unfinished operations, looked up before ending their access
-- or closing their account.
CREATE INDEX platform_course_operations_unfinished ON platform_course_operations(provider_id,user_id,facility_id)
 WHERE status IN ('pending','running','failed');
-- The withdrawn courses' suspensions the sweep queues again: confirmed
-- ones, and failed ones out of retries.
CREATE INDEX platform_course_operations_finished_suspensions ON platform_course_operations(provider_id,facility_id,course_id,revision)
 WHERE action='suspend' AND user_id=0 AND status IN ('confirmed','failed');
CREATE TABLE platform_course_events (
 id bigserial PRIMARY KEY, provider_id bigint NOT NULL REFERENCES provider.provider_platforms(id),
 facility_id bigint NOT NULL REFERENCES public.facilities(id), course_id text NOT NULL,
 user_id bigint NOT NULL DEFAULT 0, actor_id bigint NOT NULL REFERENCES public.users(id),
 action text NOT NULL, created_at timestamptz NOT NULL DEFAULT now()
);

-- Subscriptions (the purchased agreement) and the institutions each covers.
CREATE TABLE platform_subscriptions (
 id bigserial PRIMARY KEY, provider_id bigint NOT NULL REFERENCES provider.provider_platforms(id),
 customer_reference text NOT NULL DEFAULT '', contract_reference text NOT NULL DEFAULT '',
 product text NOT NULL, quantity integer NOT NULL CHECK(quantity>=0),
 policy text NOT NULL DEFAULT 'unverified' CHECK(policy IN ('unverified','non_reusable','term_reusable')),
 starts_at date, ends_at date, renewal_on date, renewal_notes text NOT NULL DEFAULT '',
 counting_rules text NOT NULL DEFAULT '', reassignment_rules text NOT NULL DEFAULT '',
 evidence_reference text NOT NULL DEFAULT '', verified_on date, vendor_confirmed boolean NOT NULL DEFAULT false,
 verified_by bigint REFERENCES public.users(id), actor_id bigint NOT NULL REFERENCES public.users(id),
 updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE platform_subscription_facilities (
 subscription_id bigint NOT NULL REFERENCES platform_subscriptions(id),
 facility_id bigint NOT NULL REFERENCES public.facilities(id),
 PRIMARY KEY(subscription_id,facility_id)
);

-- Institution seat allocations funded by a subscription, and resident seats.
CREATE TABLE platform_allocations (
 id bigserial PRIMARY KEY, provider_id bigint NOT NULL REFERENCES provider.provider_platforms(id),
 facility_id bigint NOT NULL REFERENCES public.facilities(id), quantity integer NOT NULL CHECK(quantity >= 0),
 policy text NOT NULL CONSTRAINT platform_allocations_policy_check CHECK(policy IN ('unverified','non_reusable','term_reusable')),
 starts_at date, ends_at date, enabled boolean NOT NULL DEFAULT true,
 actor_id bigint NOT NULL REFERENCES public.users(id), updated_at timestamptz NOT NULL DEFAULT now(),
 subscription_id bigint REFERENCES platform_subscriptions(id),
 UNIQUE(provider_id,facility_id)
);
CREATE TABLE platform_seat_assignments (
 id bigserial PRIMARY KEY, allocation_id bigint NOT NULL REFERENCES platform_allocations(id),
 user_id bigint NOT NULL REFERENCES public.users(id),
 status text NOT NULL CONSTRAINT platform_seat_assignments_status_check CHECK(status IN ('reserved','active','ending','consumed','released')),
 actor_id bigint NOT NULL REFERENCES public.users(id), updated_at timestamptz NOT NULL DEFAULT now(),
 end_attempts integer NOT NULL DEFAULT 0, end_retry_at timestamptz, end_error text NOT NULL DEFAULT '',
 UNIQUE(allocation_id,user_id)
);
CREATE TABLE platform_enrollment_requests (
 id bigserial PRIMARY KEY, provider_id bigint NOT NULL REFERENCES provider.provider_platforms(id),
 facility_id bigint NOT NULL REFERENCES public.facilities(id), user_id bigint NOT NULL REFERENCES public.users(id),
 course_id text NOT NULL, actor_id bigint NOT NULL REFERENCES public.users(id),
 status text NOT NULL DEFAULT 'pending' CHECK(status IN ('pending','succeeded','failed')),
 message text NOT NULL DEFAULT '', enrollment_id text NOT NULL DEFAULT '',
 updated_at timestamptz NOT NULL DEFAULT now(), created_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE(provider_id,facility_id,user_id,course_id)
);

-- The resident-facing browser origin a launch must redirect to.
CREATE TABLE platform_launch_configs (
 provider_id bigint PRIMARY KEY REFERENCES provider.provider_platforms(id), public_origin text NOT NULL,
 actor_id bigint NOT NULL REFERENCES public.users(id), updated_at timestamptz NOT NULL DEFAULT now()
);

-- Resident feature restrictions per allocation and their history. role_id
-- holds the provider's reference for the applied restrictions.
CREATE TABLE platform_resident_policies (
 allocation_id bigint PRIMARY KEY REFERENCES platform_allocations(id),
 discussions text NOT NULL CHECK(discussions IN ('off','read_only','participate')),
 messaging boolean NOT NULL DEFAULT false, roster boolean NOT NULL DEFAULT false,
 collaborations boolean NOT NULL DEFAULT false, conferences boolean NOT NULL DEFAULT false,
 revision bigint NOT NULL DEFAULT 1, role_id text NOT NULL DEFAULT '',
 status text NOT NULL DEFAULT 'pending' CHECK(status IN ('pending','applying','verified','needs_attention')),
 message text NOT NULL DEFAULT '', actor_id bigint NOT NULL REFERENCES public.users(id),
 updated_at timestamptz NOT NULL DEFAULT now(), verified_at timestamptz
);
CREATE TABLE platform_resident_policy_events (
 id bigserial PRIMARY KEY, allocation_id bigint NOT NULL REFERENCES platform_allocations(id),
 revision bigint NOT NULL, actor_id bigint NOT NULL REFERENCES public.users(id),
 policy jsonb NOT NULL, status text NOT NULL, message text NOT NULL DEFAULT '',
 created_at timestamptz NOT NULL DEFAULT now()
);

-- The organizational unit in the provider that a facility's residents belong
-- to: an Essential Education school ID, a Brightspace org unit, and so on.
-- Accounts the connector creates for the facility's residents are placed
-- there. One per platform and facility.
CREATE TABLE platform_facility_org_units (
 provider_id bigint NOT NULL REFERENCES provider.provider_platforms(id),
 facility_id bigint NOT NULL REFERENCES public.facilities(id),
 org_unit_id text NOT NULL,
 actor_id bigint NOT NULL REFERENCES public.users(id),
 updated_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY (provider_id, facility_id)
);

-- A platform whose students sign in through UnlockEd as a SAML identity
-- provider: the platform's service provider entity ID and the assertion
-- consumer service URL UnlockEd posts signed assertions to. Both come from
-- the platform (for Essential Education, from its support team). A platform
-- that signs its sign-in requests (Essential Education) is checked against
-- the signing certificates read from its metadata; the service re-reads the
-- metadata every few hours so a replaced certificate is picked up, and keeps
-- the last good certificates when a read fails.
CREATE TABLE platform_saml_service_providers (
 provider_id bigint PRIMARY KEY REFERENCES provider.provider_platforms(id),
 entity_id text NOT NULL UNIQUE CHECK(length(entity_id) BETWEEN 1 AND 512),
 acs_url text NOT NULL CHECK(length(acs_url) BETWEEN 1 AND 2048),
 actor_id bigint NOT NULL REFERENCES public.users(id),
 updated_at timestamptz NOT NULL DEFAULT now(),
 metadata_url text NOT NULL DEFAULT '' CHECK(length(metadata_url) <= 2048),
 signing_certificates text NOT NULL DEFAULT '',
 metadata_read_at timestamptz,
 metadata_tried_at timestamptz
);

-- UnlockEd's SAML identity provider signing key, generated by the service the
-- first time it starts against this database, as Hydra generates its own
-- signing keys. Each deployment (each state) has its own; nothing is supplied
-- in configuration. The private key is sealed with AES-256-GCM under a key
-- derived from APP_KEY, with the certificate as associated data, so it is
-- never stored readable and can't be paired with another certificate. The
-- certificate is public: it's what platforms receive in UnlockEd's metadata.
-- One key is active; the partial unique index keeps two instances starting at
-- once from each creating one.
CREATE TABLE platform_saml_signing_keys (
 id bigserial PRIMARY KEY,
 certificate bytea NOT NULL,
 sealed_private_key bytea NOT NULL,
 not_after timestamptz NOT NULL,
 active boolean NOT NULL DEFAULT true,
 created_at timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX platform_saml_signing_keys_one_active ON platform_saml_signing_keys(active) WHERE active;

-- The course a resident last chose in UnlockEd on a platform that starts its
-- own SAML sign-ins (Essential Education). Launching sends the resident to
-- the platform, which then asks UnlockEd who they are; the sign-in names
-- this course first so the platform opens it. One row per resident and
-- platform, used once and only while fresh.
CREATE TABLE platform_saml_launches (
 provider_id bigint NOT NULL REFERENCES provider.provider_platforms(id),
 user_id bigint NOT NULL REFERENCES public.users(id),
 course_id text NOT NULL CHECK(length(course_id) BETWEEN 1 AND 255),
 created_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY (provider_id, user_id)
);

-- The signed SAML sign-in requests UnlockEd has answered, kept until they'd
-- expire anyway, so a captured request can't be answered twice. Shared by
-- every serve instance.
CREATE TABLE platform_saml_request_replays (
 key text PRIMARY KEY CHECK(length(key) BETWEEN 1 AND 2048),
 expires_at timestamptz NOT NULL
);

-- The last connection test of each platform, run by the worker after its
-- settings are saved (requested_at), once a day, or from Platform Setup.
CREATE TABLE platform_checks (
 provider_id bigint PRIMARY KEY REFERENCES provider.provider_platforms(id),
 status text NOT NULL DEFAULT 'not_checked' CHECK(status IN ('not_checked','checks_passed','checks_passed_with_warnings','needs_attention')),
 checks jsonb NOT NULL DEFAULT '[]',
 trigger text NOT NULL DEFAULT '' CHECK(trigger IN ('','saved','daily','manual')),
 checked_at timestamptz,
 requested_at timestamptz
);

-- Platform accounts staff marked as not a resident's, such as a vendor's
-- test student or a staff member in a student role. An account with no
-- resident link counts as unresolved and holds back withdrawals and
-- restrictions; once marked, it no longer does. A mark is for the whole
-- platform, and is ignored once the account is linked to a resident.
CREATE TABLE platform_non_resident_accounts (
 provider_id bigint NOT NULL REFERENCES provider.provider_platforms(id),
 external_user_id text NOT NULL CHECK(length(external_user_id) BETWEEN 1 AND 128),
 facility_id bigint NOT NULL REFERENCES public.facilities(id),
 actor_id bigint NOT NULL REFERENCES public.users(id),
 created_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY (provider_id, external_user_id)
);

-- +goose Down
-- Rollback is refused: approvals, seats, subscription evidence, restriction
-- policy and their history must not be silently discarded. Only a
-- development reset (app migrate-reset, which runs only with APP_ENV=dev)
-- sets platform_provider.drop_workflow and drops them.
-- +goose StatementBegin
DO $$ BEGIN
 IF current_setting('platform_provider.drop_workflow', true) IS DISTINCT FROM 'on' THEN
  RAISE EXCEPTION 'Export and explicitly migrate platform workflow state before rolling back this migration';
 END IF;
END $$;
-- +goose StatementEnd
SET LOCAL lock_timeout = '5s';
SET LOCAL search_path = provider;
DROP TABLE platform_checks, platform_saml_request_replays, platform_saml_launches, platform_saml_signing_keys,
 platform_saml_service_providers, platform_facility_org_units,
 platform_resident_policy_events, platform_resident_policies, platform_launch_configs,
 platform_enrollment_requests, platform_seat_assignments, platform_allocations,
 platform_subscription_facilities, platform_subscriptions, platform_course_events,
 platform_course_operations, platform_course_assignments, platform_course_settings,
 platform_course_policies, platform_non_resident_accounts;
REVOKE SELECT ON public.facilities FROM provider;
