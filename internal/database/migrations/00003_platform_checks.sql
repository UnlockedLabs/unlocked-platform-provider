-- +goose Up
-- The foreign key briefly locks provider_platforms; give up rather than
-- queue every later query behind a long one, as 00002 does.
SET LOCAL lock_timeout = '5s';
SET LOCAL search_path = provider;
-- The last connection test of each platform, run by the worker after its
-- settings are saved (requested_at), once a day, or from Platform Setup.
CREATE TABLE lms_platform_checks (
 provider_id bigint PRIMARY KEY REFERENCES provider.provider_platforms(id),
 status text NOT NULL DEFAULT 'not_checked' CHECK(status IN ('not_checked','checks_passed','checks_passed_with_warnings','needs_attention')),
 checks jsonb NOT NULL DEFAULT '[]',
 trigger text NOT NULL DEFAULT '' CHECK(trigger IN ('','saved','daily','manual')),
 checked_at timestamptz,
 requested_at timestamptz
);

-- +goose Down
SET LOCAL search_path = provider;
DROP TABLE lms_platform_checks;
