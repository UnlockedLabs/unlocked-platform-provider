# unlocked-platform-provider

A separate service that gives UnlockEd one consistent interface to external
learning platforms. Each platform's authentication, endpoints, configuration and
data mapping live in its own provider package behind a common contract.

It has two parts:

- **The provider-neutral base:** the common interfaces, the provider registry,
  license-seat accounting, and an optional signed v1 HTTP API for callers
  other than UnlockEd (UnlockEd core doesn't use it).
- **The LMS workflow** under `/api/platform-provider/*`, which UnlockEd core forwards
  to: subscriptions, institution seat allocations, course approvals, resident
  enrollment, suspension and resume, resident restrictions, launch and
  progress. It is ported from core's uncommitted `/api/lms` work. Its
  records live in the `provider` schema of UnlockEd's database, which this
  service takes over from Provider Platforms.

**Providers:** Canvas (`internal/providers/canvas`, for UnlockEd's `canvas_oss`
and `canvas_cloud` platform types): `CheckConfiguration`, `CreateStudent`,
`ListCourses`, `ListEnrollments`, `CreateEnrollment`, `ChangeEnrollmentState`,
`LaunchStudent`, `ReadProgress` and `ApplyRestrictions`. Every write is read
back from Canvas before it's reported done. Its options:

- `authentication_provider_id`: the Canvas account's OpenID Connect provider
  (the platform's `external_auth_provider_id`). The setup check verifies it,
  new resident logins sign in through it, and launch uses it.
- `browser_origin`: the resident-facing Canvas address launch sends the
  browser to (the platform's launch configuration).
- `restriction_reference`: the resident role from `ApplyRestrictions` that
  enrollments use.

Restrictions are a locked custom student role per seat allocation
("UnlockEd Resident allocation N"): `discussions` off, read_only or
participate; `messaging`, `roster`, `collaborations` and `conferences` on or
off. With `collaborations` or `conferences` off, residents can't create them,
but Canvas's role API can't stop them joining one they're invited to.
Student-organized groups (a course setting a role can't block) are turned off,
and read back, on every course a resident is enrolled in.
The setup check fails if the account (or a parent account) has conference or
collaboration LTI tools installed, and asks the administrator to confirm that
site-wide conferencing and Google or Microsoft collaborations, which the API
can't see, are turned off.

Essential Education (`internal/providers/essentialed`, for the `essential_ed`
platform type): `CheckConfiguration`, `ListStudents` (all students),
`ListCourses` (the products a school can assign), `ListEnrollments` (the
students a product is assigned to) and `ChangeEnrollmentState` (removing a
product, and restoring it to an existing account). The base URL includes the
API's version prefix (`https://api.essentialed.com/v20181129`); the access
key is the API token, sent as `X-API-Token`, and decides which district is
visible, so the account ID isn't used. Each UnlockEd facility is mapped to
one of the district's schools in Platform Setup (`lms_facility_org_units`);
requests carry it as the `org_unit_id` option. Accounts aren't created
through the API: residents sign in to Essential Education with SAML, with
UnlockEd as the identity provider (metadata at
`/api/platform-provider/saml/metadata`, signing key generated per deployment
and stored encrypted, the district's service provider saved in Platform
Setup, `lms_saml_service_providers`). Their first sign-in creates their
account and adds the product they launched, so an enrollment waits for that
sign-in, and the service then links the account it created. The enrollment
ID is `<product>:<student>`. Progress and restrictions aren't implemented
yet. The setup check passes resident sign-in once the SAML settings are saved.
Every district shares the same API address, and a platform is unique by
address and account, so a deployment has one Essential Education platform: a
second district in the same state would be refused as a duplicate.

Blackboard Learn (`internal/providers/blackboard`) is written but not
enabled: it isn't registered, so it can't be added, until it has been tested
against a Learn site. It reads courses and memberships and creates students
and memberships with each site's own application key and secret.

Kolibri (`internal/providers/kolibri`, for the `kolibri` platform type) is the
Kolibri image in `kolibri/` (see its README), reached over HTTPS. Every
deployment runs its own Kolibri, and the service adds it to Learning Platforms
itself when it starts (`internal/platpro/kolibrideploy.go`); it isn't offered
on the add form. From the deployment's settings it saves the platform (named
"Kolibri"), the residents' browser address and the sign-on client, and on
every start brings them back in line: the stored login with the
`kolibri-admin` secret, Hydra's client with the `kolibri-signin` secret and
the browser address (registering it again if Hydra lost it), the platform's
address with `KOLIBRI_BASE_URL` (moving the existing platform rather than
adding a second), and its facility with the one the account administers (a
Kolibri set up again has a new one). The access key is
the service's Kolibri account as JSON (`username`, `password`), which Kolibri
provisions itself with; it administers the facility and has device
permissions. The account ID is the one facility that account administers.
Administrators can rename, disable or archive the platform; its address,
login, browser address and sign-on can't be edited, and it can't be deleted.
Core's old `add-user-to-kolibri` and `setup-kolibri` calls still go to
Provider Platforms; neither is needed, since accounts are made at enrollment.
Operations: `CheckConfiguration`, `ListStudents` (by UnlockEd identity),
`CreateStudent` (username `ue` + UnlockEd user number, the resident's name,
Identifier `unlocked:<identity>`, a random password nobody is told),
`ListCourses` (the facility's classes), `ListEnrollments`, `CreateEnrollment`
and `ChangeEnrollmentState` (class membership: suspending removes it, resuming
adds it back; progress belongs to the account and survives), `LaunchStudent`
(the add-on's sign-in on the `browser_origin`, returning to the class) and
`ApplyRestrictions`. Kolibri 0.19.5 has no discussions, messaging, learner
rosters, collaborations or conferences, so every restriction is enforced by
its design; applying them also turns off password-free learner sign-in,
learner sign-up, username, name and password changes, account deletion,
guest access and learners browsing resources their classes don't assign,
and is verified only when those read back off. UnlockEd's Kolibri add-on
refuses Kolibri's content to anyone who isn't signed in, and refuses sign-in
and content to a resident in no class, which is how a resident whose access
ended is locked out. Sign-on registration
uses the deployment's `KOLIBRI_SIGNIN_CLIENT_ID` and
`KOLIBRI_SIGNIN_CLIENT_SECRET` (its `kolibri-signin` secret, which Kolibri
reads too), so one deployment signs residents in to one Kolibri. Its options:
`browser_origin` (launch), and `signin_client_id` and `signin_redirect_uri`
(the setup check compares them with what Kolibri's sign-in asks for).

## Layout

| Path | Purpose |
| --- | --- |
| `cmd/unlocked-platform-provider` | Service entry point |
| `internal/httpapi` | v1 HTTP API: request verification, origin allowlist, provider dispatch; `registry.go` is where providers are registered |
| `internal/providers/canvas` | Canvas provider |
| `internal/providers/essentialed` | Essential Education provider |
| `internal/providers/blackboard` | Blackboard Learn provider, not enabled |
| `internal/providers/kolibri` | Kolibri provider |
| `kolibri` | The Kolibri image with UnlockEd sign-in |
| `internal/providers` | Common `Connector` contract, typed models, v1 capability interfaces, `Registry` (see `CONNECTORS.md`) |
| `internal/licenses` | Seat accounting rules (`non_reusable`, `term_reusable`) |
| `internal/platpro` | The `/api/platform-provider` LMS workflow and its course access worker |
| `internal/database` | The `provider` schema's migrations (00001 is Provider Platforms' own, kept on its ledger `goose_db_version_providerplatforms`), and the connection that runs as the `provider` role |

## API

Each route maps to one operation of the `Connector` contract
(`internal/providers/connector.go`); the signed operation name is that method name.

| Route | Operation | Changes provider state |
| --- | --- | --- |
| `GET /healthz` | none, unauthenticated | |
| `GET /v1/providers` | `ListProviders` (discovery) | |
| `POST /v1/setup/check` | `CheckConfiguration` | |
| `POST /v1/students/query` | `ListStudents` | |
| `POST /v1/students/create` | `CreateStudent` | yes |
| `POST /v1/students/deactivate` | `DeactivateStudent` | yes |
| `POST /v1/courses/query` | `ListCourses` | |
| `POST /v1/enrollments/query` | `ListEnrollments` | |
| `POST /v1/enrollments/create` | `CreateEnrollment` | yes |
| `POST /v1/enrollments/state` | `ChangeEnrollmentState` | yes |
| `POST /v1/seats/query` | `ListSeats` | |
| `POST /v1/seats/assign` | `AssignSeat` | yes |
| `POST /v1/seats/release` | `ReleaseSeat` | yes |
| `POST /v1/launch` | `LaunchStudent` | yes |
| `POST /v1/progress/query` | `ReadProgress` | |
| `POST /v1/grades/query` | `ReadGrades` | |
| `POST /v1/certificates/query` | `ListCertificates` | |
| `POST /v1/certificates/download` | `DownloadCertificate` | |
| `POST /v1/restrictions/apply` | `ApplyRestrictions` | yes |

Operation request body:

```json
{
  "provider_type": "<registered provider id>",
  "base_url": "https://lms.example",
  "account_id": "<provider account or tenant>",
  "access_key": "<provider credential>",
  "request": { "...": "the operation's typed request; vendor-specific identifiers go in \"options\"" }
}
```

Responses are `{"data": ..., "service": "unlocked-platform-provider", "api_version": "v1"}`
or `{"error": {"code": ..., "message": ...}}`. Unknown request fields are
rejected. Provider error details are never echoed.

Signed requests carry `Authorization: Bearer <base64url(claims)>.<base64url(Ed25519 signature)>`.
Claims bind issuer, audience `unlocked-platform-provider`, actor, operation and a
lifetime of at most 60 seconds. Operation requests also bind method, path and
body SHA-256, and state-changing operations need a single-use request ID.
Operation requests require HTTPS and an allow-listed provider base URL; the
operation must be in the adapter's `SupportedOperations`.

## `/api/platform-provider` (through UnlockEd core)

Core checks the browser session, CSRF and the Learning Platforms feature, then
forwards with a shared service token and the caller's identity claims. This
service checks the token, then each route's role: system admins only for
platform setup, sign-on registration, subscriptions, allocations, resident
restrictions and launch settings; any
admin for course access and the institution workflow; residents for
My Learning, launch and progress.

Data comes from two places, and only one is written:

- **The `provider` schema** (written), which this service takes over from
  Provider Platforms: `provider_platforms` (platforms and their access keys,
  encrypted with `APP_KEY` as Provider Platforms encrypted them),
  `oidc_clients` (sign-on clients), `provider_user_mappings` (the links
  between residents and their LMS accounts, including the ones Provider
  Platforms already made), and the workflow's records. Queries run as the
  `provider` role.
- **Core's `users` and `facilities`** (read only): the `provider` role can
  only `SELECT` them.

Platform setup (`/api/platform-provider/platforms`) and sign-on registration
(`/api/platform-provider/oidc/clients`) are ported from Provider Platforms. Registering
a platform creates its client in UnlockEd's Ory Hydra; for Canvas it can also
create the OpenID Connect authentication provider in the Canvas account and
store its ID in `external_auth_provider_id`, which the Canvas setup check
verifies. Access keys are never returned.

LMS calls go through this service's own connectors, with the same allowed-origin
list, operation checks and no-echo error rule as `/v1`.

Enrollment uses a resident's existing account link for the platform and creates
an LMS account only when there is none. A resident with two different accounts
on one platform, or an account already linked to another resident, is refused
for review rather than guessed at.

## Configuration

See `.env.example`. Core reaches the service through `/api/platform-provider`,
which needs `PLATFORM_PROVIDER_TOKEN` (core's `PLATFORM_PROVIDER_TOKEN`),
`PLATFORM_PROVIDER_DSN` and `APP_KEY` (Provider Platforms' key, so the access
keys it stored still decrypt). Sign-on registration needs `APP_URL`,
`HYDRA_ADMIN_URL`, `HYDRA_PUBLIC_URL` and `ORY_TOKEN`. Canvas's servers use
`APP_URL` for the token exchange, user info and signing keys; in development,
where Canvas can't reach the browser's `127.0.0.1`, `CANVAS_DEV_URL`
(`http://hydra:4444`) is used instead. Leave it unset in production.

Every platform's API address must be on
`UNLOCKED_PLATFORM_PROVIDER_ALLOWED_ORIGINS` (comma separated, exactly as
saved) before it can be added or used; the service calls nothing else. Adding
a state's Canvas or Essential Education is therefore a deployment change as
well as a Platform Setup one. The deployment's Kolibri is added to the list
automatically.

The SAML identity provider (Essential Education sign-in) is named by
`APP_URL`, or by `SAML_IDP_ENTITY_ID` when `APP_URL` isn't a permanent
address, such as in a local test setup. Its signing key is generated on first
start and kept in the database.

The signed `/v1` API runs only when `UNLOCKED_PLATFORM_PROVIDER_ISSUER` and
`UNLOCKED_PLATFORM_PROVIDER_PUBLIC_KEY` are set, and needs a TLS certificate
and key to accept credential requests.

The deployment's Kolibri, when it runs one (all four together, or none):

| Variable | Value |
|---|---|
| `KOLIBRI_BASE_URL` | Where the service reaches Kolibri: its HTTPS front end, without a path. Trusted like the allowed origins. |
| `KOLIBRI_BROWSER_URL` | Where residents' browsers open Kolibri: the same address as Kolibri's `KOLIBRI_UNLOCKED_PUBLIC_URL` |
| `KOLIBRI_ADMIN_USERNAME`, `KOLIBRI_ADMIN_PASSWORD` | The service's Kolibri account. A deployment generates these once into its own secret (called `kolibri-admin` here), which Kolibri reads too. The username can't contain spaces or line breaks, nor the password line breaks; the service refuses to start otherwise. If Kolibri can't be set up, the service logs each failed try, tries once a minute for 30 minutes, then logs an error and stops trying; a wrong login or facility stops it at once |
| `KOLIBRI_ACCEPT_NEW_FACILITY` | Unset. Residents' Kolibri accounts and work are in Kolibri's database, which every redeploy keeps. If that database is lost or replaced, the platform's facility is gone from Kolibri: the service logs an error and stops setting Kolibri up, so the database can be restored from backup. Only to start over without residents' Kolibri accounts and work, set this to the new facility's ID (the error names it) and restart; residents' Kolibri links, course approvals and enrollments are cleared, seats are kept, and resident restrictions must be applied again |

Kolibri's sign-on client comes from `KOLIBRI_SIGNIN_CLIENT_ID` and
`KOLIBRI_SIGNIN_CLIENT_SECRET`, set together: another per-deployment secret
(`kolibri-signin`) that Kolibri reads too.
Platform Setup checks that Hydra has that client with the callback on the
browser address, and that Kolibri asks for the same callback. The service
tries once a minute, for up to 30 minutes, until Kolibri, UnlockEd's first
administrator and the sign-on server are ready (see
`KOLIBRI_ADMIN_USERNAME` above). The browser address is recorded as set by
that administrator.

## Develop

```bash
go vet ./...
go test ./...
# The workflow tests need a Postgres server where they may create and drop
# databases; without PLATFORM_PROVIDER_TEST_DSN they're skipped. For example:
docker run -d --name pp-testpg -e POSTGRES_PASSWORD=test -p 55432:5432 postgres:16
PLATFORM_PROVIDER_TEST_DSN='postgres://postgres:test@127.0.0.1:55432/postgres?sslmode=disable' go test -race ./...
python3 -m unittest discover -s kolibri/tests
make lint   # golangci-lint, the version CI runs, in Docker
docker build -t unlocked-platform-provider .
docker build -f kolibri/Dockerfile -t unlockedlabs.org/kolibri:dev .
```

`GET /api/healthcheck` (`OK`) and `GET /api/version` (`{"version", "commit",
"branch"}`, from the image's build arguments) are on the internal listener,
as in every UnlockEd service.

To run it with UnlockEd, check this repository out beside UnlockEdv2, set
`PLATFORM_PROVIDER_DIR=../unlocked-platform-provider` in UnlockEdv2's `.env`
and run `make platform-provider` there. That starts UnlockEd with this
service, Kolibri and Kolibri's HTTPS front end
(`config/docker-compose.platform-provider.yml`). Without
`PLATFORM_PROVIDER_DIR`, UnlockEdv2 builds both from this repository's `main`
branch on GitHub.

## Checks and releases

This repository follows UnlockedLabs' repository standard
(`docs/repo-standard.md` in unlocked-core) and the workflows of
`unlocked-product-template`.

- **Every push:** `vet and test` (Go vet, the Go tests with the race
  detector against a throwaway Postgres, and the Kolibri add-on's tests) and
  `golangci-lint`.
- **Every PR:** `govulncheck`, `conventional commits` (every commit) and
  `pr title`.
- **Merges to `main`:** the service's image is pushed to ECR as
  `:sha-<short>` and `:latest`, and staging's tag in unlocked-platform is
  updated, once staging runs this service.
- **Releases:** release-please keeps a `chore(main): release X.Y.Z` PR open.
  Merging it tags `vX.Y.Z`, and CI pushes `:X.Y.Z`.

Commits and PR titles are conventional commits, with the Jira ticket at the
end: `fix(kolibri): keep residents' work across redeploys (EN-123)`.

| Type | In the changelog? | Version bump |
|---|---|---|
| `feat` | yes | minor |
| `fix`, `perf`, `revert` | yes | patch |
| `chore`, `docs`, `style`, `refactor`, `test`, `build`, `ci` | no | none on its own |

A `!` after the type (`feat!:`) marks a breaking change. A scope is optional.

### Set up by an org admin

These live in GitHub, AWS and Slack, not in this repository. They follow the
"New product checklist" in unlocked-product-template's README.

1. **Branch protection:** copy unlocked-product-template's `protect-main`
   ruleset after the first PR merges, requiring `vet and test`,
   `golangci-lint`, `govulncheck`, `conventional commits` and `pr title`.
   Check `@UnlockedLabs/reviewers` can write to the repository.
2. **Release bot:** install the unlocked-release-bot app on the repository,
   and add the variable `RELEASE_APP_CLIENT_ID` and the secret
   `RELEASE_APP_PRIVATE_KEY`.
3. **ECR:** a repository named `unlocked-platform-provider` in `us-west-2`,
   with mutable tags.
4. **AWS access for CI:** add the repository to the trust policy of the
   `GithubActionsBuildPushEcr` role and give the role's ARN as the secret
   `AWS_IAM_ROLE`.
5. **Slack:** the secret `SLACK_WEBHOOK_URL`, so `govulncheck` findings are
   posted to `#unlockedv2-alerts`.
6. **CodeRabbit:** add the repository to the CodeRabbit app.
7. **Deployment (unlocked-platform):** the chart needs this service's
   templates and its image tag in each site file (`platformProvider`, the key
   `update-staging` writes), with the settings under Configuration as
   secrets. Kolibri, its database and its `KOLIBRI_HOME` volume (both kept and
   backed up), its HTTPS front end, and the `kolibri-admin` and
   `kolibri-signin` secrets are part of the same deployment. The Kolibri
   image (`kolibri/Dockerfile`) isn't built by this repository's CI yet.

