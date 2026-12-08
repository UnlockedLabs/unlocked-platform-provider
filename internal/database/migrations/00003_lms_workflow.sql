-- +goose Up
-- Goose runs each migration in one transaction; unqualified names resolve to
-- the provider schema.
SET LOCAL search_path = provider;
-- The LMS workflow tables from UnlockEd core's uncommitted migrations
-- 00079-00084, in their final state (00082 and 00083 widened check
-- constraints that are written here already widened). Platforms are
-- provider.provider_platforms; residents and facilities are core's. Foreign
-- keys cross schemas the way UnlockEd's own services' do.

-- 00079: course approvals, enforcement settings, resident assignments,
-- suspend/resume operations and their history.
CREATE TABLE lms_course_policies (
 id bigserial PRIMARY KEY, provider_id bigint NOT NULL REFERENCES provider.provider_platforms(id),
 facility_id bigint NOT NULL REFERENCES public.facilities(id), course_id text NOT NULL,
 decision text NOT NULL CHECK(decision IN ('approved','withdrawn')), revision integer NOT NULL DEFAULT 1,
 actor_id bigint NOT NULL REFERENCES public.users(id), updated_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE(provider_id,facility_id,course_id)
);
CREATE TABLE lms_course_settings (
 id bigserial PRIMARY KEY, provider_id bigint NOT NULL REFERENCES provider.provider_platforms(id),
 facility_id bigint NOT NULL REFERENCES public.facilities(id), enabled boolean NOT NULL DEFAULT false,
 actor_id bigint NOT NULL REFERENCES public.users(id), updated_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE(provider_id,facility_id)
);
CREATE TABLE lms_course_assignments (
 id bigserial PRIMARY KEY, provider_id bigint NOT NULL REFERENCES provider.provider_platforms(id),
 facility_id bigint NOT NULL REFERENCES public.facilities(id), course_id text NOT NULL,
 user_id bigint NOT NULL REFERENCES public.users(id), enrollment_id text NOT NULL,
 desired text NOT NULL CHECK(desired IN ('active','inactive')), observed text NOT NULL DEFAULT 'unknown',
 updated_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE(provider_id,facility_id,enrollment_id)
);
CREATE TABLE lms_course_operations (
 id bigserial PRIMARY KEY, operation_key text NOT NULL UNIQUE,
 provider_id bigint NOT NULL REFERENCES provider.provider_platforms(id),
 facility_id bigint NOT NULL REFERENCES public.facilities(id), course_id text NOT NULL,
 user_id bigint NOT NULL DEFAULT 0, action text NOT NULL CHECK(action IN ('suspend','resume')),
 revision integer NOT NULL, actor_id bigint NOT NULL REFERENCES public.users(id),
 status text NOT NULL DEFAULT 'pending', attempts integer NOT NULL DEFAULT 0, message text NOT NULL DEFAULT '',
 unresolved integer NOT NULL DEFAULT 0, next_at timestamptz NOT NULL DEFAULT now(),
 updated_at timestamptz NOT NULL DEFAULT now(), created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX lms_course_operations_pending ON lms_course_operations(status,next_at);
CREATE TABLE lms_course_events (
 id bigserial PRIMARY KEY, provider_id bigint NOT NULL REFERENCES provider.provider_platforms(id),
 facility_id bigint NOT NULL REFERENCES public.facilities(id), course_id text NOT NULL,
 user_id bigint NOT NULL DEFAULT 0, actor_id bigint NOT NULL REFERENCES public.users(id),
 action text NOT NULL, created_at timestamptz NOT NULL DEFAULT now()
);

-- 00083: subscriptions (the purchased agreement) and the institutions each covers.
CREATE TABLE lms_subscriptions (
 id bigserial PRIMARY KEY, provider_id bigint NOT NULL REFERENCES provider.provider_platforms(id),
 customer_reference text NOT NULL DEFAULT '', contract_reference text NOT NULL DEFAULT '',
 product text NOT NULL, quantity integer NOT NULL CHECK(quantity>=0),
 policy text NOT NULL DEFAULT 'unverified' CHECK(policy IN ('unverified','non_reusable','term_reusable')),
 starts_at timestamptz, ends_at timestamptz, renewal_on timestamptz, renewal_notes text NOT NULL DEFAULT '',
 counting_rules text NOT NULL DEFAULT '', reassignment_rules text NOT NULL DEFAULT '',
 evidence_reference text NOT NULL DEFAULT '', verified_on timestamptz, vendor_confirmed boolean NOT NULL DEFAULT false,
 verified_by bigint REFERENCES public.users(id), actor_id bigint NOT NULL REFERENCES public.users(id),
 updated_at timestamptz NOT NULL DEFAULT now(),
 CHECK(ends_at IS NULL OR (starts_at IS NOT NULL AND ends_at>starts_at)),
 CHECK(policy='unverified' OR (vendor_confirmed AND verified_on IS NOT NULL AND verified_by IS NOT NULL AND starts_at IS NOT NULL AND ends_at IS NOT NULL AND customer_reference<>'' AND contract_reference<>'' AND counting_rules<>'' AND reassignment_rules<>'' AND evidence_reference<>''))
);
CREATE TABLE lms_subscription_facilities (
 subscription_id bigint NOT NULL REFERENCES lms_subscriptions(id),
 facility_id bigint NOT NULL REFERENCES public.facilities(id),
 PRIMARY KEY(subscription_id,facility_id)
);

-- 00080 + 00083: institution seat allocations funded by a subscription.
CREATE TABLE lms_allocations (
 id bigserial PRIMARY KEY, provider_id bigint NOT NULL REFERENCES provider.provider_platforms(id),
 facility_id bigint NOT NULL REFERENCES public.facilities(id), quantity integer NOT NULL CHECK(quantity >= 0),
 policy text NOT NULL CONSTRAINT lms_allocations_policy_check CHECK(policy IN ('unverified','non_reusable','term_reusable')),
 starts_at timestamptz, ends_at timestamptz, enabled boolean NOT NULL DEFAULT true,
 actor_id bigint NOT NULL REFERENCES public.users(id), updated_at timestamptz NOT NULL DEFAULT now(),
 subscription_id bigint REFERENCES lms_subscriptions(id),
 UNIQUE(provider_id,facility_id),
 CONSTRAINT lms_allocations_check CHECK((policy IN ('unverified','non_reusable') AND starts_at IS NULL AND ends_at IS NULL) OR (policy='term_reusable' AND starts_at IS NOT NULL AND ends_at>starts_at))
);
-- 00080 + 00082: resident seats, including the 'ending' closure state.
CREATE TABLE lms_seat_assignments (
 id bigserial PRIMARY KEY, allocation_id bigint NOT NULL REFERENCES lms_allocations(id),
 user_id bigint NOT NULL REFERENCES public.users(id),
 status text NOT NULL CONSTRAINT lms_seat_assignments_status_check CHECK(status IN ('reserved','active','ending','consumed','released')),
 actor_id bigint NOT NULL REFERENCES public.users(id), updated_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE(allocation_id,user_id)
);
CREATE TABLE lms_enrollment_requests (
 id bigserial PRIMARY KEY, provider_id bigint NOT NULL REFERENCES provider.provider_platforms(id),
 facility_id bigint NOT NULL REFERENCES public.facilities(id), user_id bigint NOT NULL REFERENCES public.users(id),
 course_id text NOT NULL, actor_id bigint NOT NULL REFERENCES public.users(id),
 status text NOT NULL DEFAULT 'pending' CHECK(status IN ('pending','succeeded','failed')),
 message text NOT NULL DEFAULT '', enrollment_id text NOT NULL DEFAULT '',
 updated_at timestamptz NOT NULL DEFAULT now(), created_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE(provider_id,facility_id,user_id,course_id)
);

-- 00081: the resident-facing browser origin a launch must redirect to.
CREATE TABLE lms_launch_configs (
 provider_id bigint PRIMARY KEY REFERENCES provider.provider_platforms(id), public_origin text NOT NULL,
 actor_id bigint NOT NULL REFERENCES public.users(id), updated_at timestamptz NOT NULL DEFAULT now()
);

-- 00084: resident feature restrictions per allocation and their history.
-- role_id holds the provider's reference for the applied restrictions.
CREATE TABLE lms_resident_policies (
 allocation_id bigint PRIMARY KEY REFERENCES lms_allocations(id),
 discussions text NOT NULL CHECK(discussions IN ('off','read_only','participate')),
 messaging boolean NOT NULL DEFAULT false, roster boolean NOT NULL DEFAULT false,
 collaborations boolean NOT NULL DEFAULT false, conferences boolean NOT NULL DEFAULT false,
 revision bigint NOT NULL DEFAULT 1, role_id text NOT NULL DEFAULT '',
 status text NOT NULL DEFAULT 'pending' CHECK(status IN ('pending','applying','verified','needs_attention')),
 message text NOT NULL DEFAULT '', actor_id bigint NOT NULL REFERENCES public.users(id),
 updated_at timestamptz NOT NULL DEFAULT now(), verified_at timestamptz
);
CREATE TABLE lms_resident_policy_events (
 id bigserial PRIMARY KEY, allocation_id bigint NOT NULL REFERENCES lms_allocations(id),
 revision bigint NOT NULL, actor_id bigint NOT NULL REFERENCES public.users(id),
 policy jsonb NOT NULL, status text NOT NULL, message text NOT NULL DEFAULT '',
 created_at timestamptz NOT NULL DEFAULT now()
);

-- +goose Down
-- Deliberately refuse automatic rollback, as the original migrations did:
-- approvals, seats, subscription evidence, restriction policy and their
-- history must not be silently discarded. Only a development reset (app
-- migrate-reset, which runs only with APP_ENV=dev) sets
-- platform_provider.drop_workflow and drops them.
-- +goose StatementBegin
DO $$ BEGIN
 IF current_setting('platform_provider.drop_workflow', true) IS DISTINCT FROM 'on' THEN
  RAISE EXCEPTION 'Export and explicitly migrate LMS workflow state before rolling back this migration';
 END IF;
END $$;
-- +goose StatementEnd
SET LOCAL search_path = provider;
DROP TABLE lms_resident_policy_events, lms_resident_policies, lms_launch_configs,
 lms_enrollment_requests, lms_seat_assignments, lms_allocations,
 lms_subscription_facilities, lms_subscriptions, lms_course_events,
 lms_course_operations, lms_course_assignments, lms_course_settings,
 lms_course_policies;
