# unlocked-platform-provider

Learning Platforms: the outside learning platforms residents take courses on
(Canvas, Essential Education and Kolibri), the agreements and seats a
facility buys on them, course approval, resident enrollment and ending
access, resident restrictions, sign-in and progress. It replaces the
Provider Platforms service (unlocked-provider-platforms) and takes over its
tables.

Its pages are in core's frontend: Platform Setup (system admins), Resident
Enrollment (admins) and My Learning (residents). Core forwards
`/api/platform-provider/*` to this service with its service token and the
caller's identity.

## Commands

One binary, one image:

| Command | What it does |
|---|---|
| `app serve` | The API core forwards to, on `PLATFORM_PROVIDER_LISTEN`. Waits until the database is migrated. |
| `app worker` | Applies queued course withdrawals and resumes and retries them, sweeps enforced platforms, ends access for residents deleted in UnlockEd or moved to another facility, links accounts created at a first sign-in, re-checks Kolibri's sign-in settings, and runs each platform's connection test after its settings are saved and once a day. Run one replica. Waits until the database is migrated. |
| `app migrate` | Runs the migrations. Run it after core's: the first moves tables core created into the `provider` schema. |
| `app migrate-reset` | Rolls every migration back, dropping the Learning Platforms records, for core's `make migrate-fresh`. It runs only with `APP_ENV=dev`. |

## Code

Laid out like Programs and Open Content:

| Package | What it holds |
|---|---|
| `cmd/app` | The commands above. |
| `internal/models` | The tables as Go types: the service's own `platform_*` tables, Provider Platforms' tables and the rows of core's `users` and `facilities` it reads. |
| `internal/database` | The connection, which runs as the `provider` role (with a pool of its own for the locks held across platform calls), the migrations, and every query, as `*database.DB` methods in one `<area>_store.go` file per area. `InScope` opens a transaction holding a platform's lock at a facility and hands the caller `*database.Queries`, the queries a rule reads and writes with. It decides nothing. |
| `internal/rules` | The business rules: seats and terms, agreements and allocations, course approvals and enforcement, resident restrictions, End access, account links, schools and duplicate platforms, the worker's retries and order, and which suspensions and resumes still apply. Each runs in one `InScope` transaction, reads with `Queries`, decides, and writes, or refuses with a named error such as `database.ErrNoSeatsLeft`. |
| `internal/handlers` | The `/api/platform-provider` routes and their access checks, and the HTTP side of the agreement, seat, enrollment and launch workflow, resident sign-in (SAML identity provider, Kolibri one-time passwords, Canvas SAML sign-in setup) and the worker's jobs. They call the platforms, `internal/rules` and `internal/database`, never a query of their own, and word what the page shows, the rules' refusals included (`messages.go`). |
| `internal/tasks` | The worker: runs the jobs on their schedule. |
| `internal/server` | The HTTP servers: health checks, version, graceful stop. |
| `internal/providers` | The connector contract every platform implements (`connector.go`, see `CONNECTORS.md`) and its typed models. |
| `internal/providers/registry` | Where connectors are registered. |
| `internal/providers/canvas`, `essentialed`, `kolibri` | One connector per platform: its API calls, data mapping and quirks. |

To add a platform, implement `providers.Connector` (embed
`providers.Unimplemented` and add the optional interfaces it supports),
register it in `internal/providers/registry/registry.go` and give it a
profile in core's `frontend/src/features/platform-provider/providers`. `CONNECTORS.md` lists the
interfaces.

## Run it locally

Core's `make platform-provider` builds and runs this service next to core,
from `main` on GitHub, or from this checkout when core's `.env` sets
`PLATFORM_PROVIDER_DIR` to it, so most of the time that's all you need. To
run it on its own you need Go 1.26 and Docker, plus core's Postgres with
core's migrations run.

```sh
make migrate  # migrations
make run      # API on :8080
make worker   # the worker
make test     # go test -race
make lint     # golangci-lint, in Docker
make build    # the image, named after the repo
```

Settings, all from the environment:

| Variable | What it does |
|---|---|
| `PLATFORM_PROVIDER_DSN` | Core's database. Every command needs it. |
| `PLATFORM_PROVIDER_TOKEN` | The secret core forwards with; core's `PLATFORM_PROVIDER_TOKEN` is the same. `serve` needs it with the DSN. |
| `PLATFORM_PROVIDER_LISTEN` | Where the API listens. Default `:8080`. |
| `PLATFORM_PROVIDER_WITHDRAWN_RECHECK` | How often the worker checks each withdrawn course for enrollments made on the platform, as a Go duration. Default `15m`. |
| `APP_KEY` | Provider Platforms' key, so the platform access keys it stored still decrypt; it also encrypts the SAML signing key. `serve` and `worker` won't start without it. |
| `UNLOCKED_PLATFORM_PROVIDER_ALLOWED_ORIGINS` | The platform API addresses the service may call, comma separated, exactly as saved in Platform Setup. It calls nothing else, so adding a state's platform is a deployment change too. |
| `APP_URL` | UnlockEd's address. Names the SAML identity provider residents sign in through. |
| `SAML_IDP_ENTITY_ID` | The SAML identity provider's permanent name when `APP_URL` isn't one, such as in a local test setup. |
| `APP_VERSION`, `GIT_COMMIT`, `GIT_BRANCH` | What `/api/version` reports. CI bakes them into the image. |

## How it works with core

- **Requests:** core checks the browser session, CSRF and the Learning
  Platforms feature, then forwards `/api/platform-provider/*` with
  `PLATFORM_PROVIDER_TOKEN` and the caller's claims in `X-Identity-Claims`
  (`backend/src/handlers/platform_provider_proxy.go` in core). This service refuses
  anything without the token, then checks each route's role: system admins
  for Platform Setup, any admin for Resident Enrollment, residents for My
  Learning, launch and progress.
- **Records before changes:** every platform change is recorded before it's
  made and confirmed by reading it back from the platform. Course
  withdrawals and resumes are queued and retried by the worker. A resident
  with two accounts on one platform, or an account linked to someone else,
  is refused for review rather than guessed at.
- **Restrictions:** Canvas and Kolibri residents can't be enrolled or open a
  course until the facility's resident restrictions are applied and read
  back. Canvas gets a locked student role per seat allocation, and a
  resident enrolled under another role (an older resident role, or plain
  Student) has that enrollment concluded, or an unused invitation deleted,
  and is enrolled again under it,
  unless they also teach, design or observe the course; Kolibri turns
  off password-free sign-in, sign-up, profile changes, guest access and
  browsing beyond assigned classes.
- **Canvas** signs residents in through the SAML identity provider below.
  Setting up resident sign-in in Platform Setup adds it to the Canvas root
  account as a SAML authentication provider (which needs a root account
  admin's access key), even for a platform set up on a sub-account: Canvas
  keeps sign-in providers and every login on the root account. It saves Canvas's entity ID and signing certificate from its
  `/saml2` metadata. A launch posts a signed sign-in to Canvas's
  `/login/saml` at the resident browser address, naming the resident by
  their Canvas login (made with their UnlockEd username, and kept if that
  changes) and opening the course. A
  sign-in Canvas starts is answered too, when Canvas signs it. Setting up
  moves linked residents' logins to the SAML provider (never staff logins),
  because Canvas deletes a provider's logins along with it; any it can't
  reach in time move when the resident next opens a course, and the
  page says how many are left.
- **Essential Education** completes only sign-ins it starts. Opening a
  product sends the resident to Essential Education, which asks this service
  who they are with a signed request (HTTP-Redirect only). The service is
  the SAML identity provider (crewjam/saml): its signing key is generated on
  first start and stored encrypted, and it checks each request against the
  certificate file Essential Education sent, saved in Platform Setup. A
  request it has answered once is refused. The first sign-in creates the
  resident's account and adds the product; the worker then links the
  account.
- **Kolibri** (0.19.5, checked by the setup test) has no single sign-on. A
  launch sets a random password on the resident's own learner account and
  serves a page that posts it to Kolibri's sign-in. The password works until
  the resident's next launch sets another; changing it sooner would sign them
  out, since Kolibri ends a user's sessions when their password changes.
  Removing a resident from their last class (End access, a withdrawal, or
  their deletion in UnlockEd) replaces it first, which signs them out; if
  that fails, the class stays and the retry tries both again.
  UnlockEd stores no Kolibri passwords. A resident's account is created as
  `ue<user ID>`, with Identifier `unlocked:<login identity>`, and the
  service changes only learner accounts carrying that Identifier. An
  account Provider Platforms created (Identifier the UnlockEd user ID,
  username the UnlockEd username, link saved with dashes) is taken over the
  first time the service enrolls, launches or withdraws the resident: if
  it's a learner carrying both, it gets the Identifier and keeps its
  username, and the link is saved as Kolibri lists the account. Any other
  account is refused for review. Until then the sweep already matches the
  resident's class memberships to them.
- **Deleted and moved residents:** when core deletes a resident or moves
  them to another facility, the worker ends their access at the old facility
  as End access would. A deleted resident's account links are removed once
  nothing is left open.
- **Settings changed on a platform:** each minute the worker re-reads
  Kolibri's sign-in settings without changing them. If someone changed one
  in Kolibri, the facility's restrictions need applying again, and
  enrollment and launch pause until they are.
- **Connection tests:** within seconds of a platform's settings being saved,
  and once a day for each enabled platform, the worker runs the platform's
  connection test (the read-only checks Platform Setup's button runs) and
  saves the result for Platform Setup to show. It also warns 60 days before
  a platform's saved SAML signing certificate expires, and the result then
  shows as passed with a warning. Essential
  Education's test reads only the schools facilities use and one page of
  students, and Canvas's one page of courses. Tests run on their own loop,
  so a platform slow to answer doesn't hold up the worker's other jobs; a
  test is dated when it starts, so settings saved during it are tested
  next, and one cut short by the worker stopping isn't saved. One test of a
  platform runs at a time: the page's button says when one is already
  running.

## Database

The service's tables live in core's database, in the `provider` schema,
which it takes over from Provider Platforms. Its queries run as the
`provider` role, which can:

- read and write only the `provider` schema: `provider_platforms` (access
  keys encrypted with `APP_KEY`), `provider_user_mappings` and the
  workflow's `platform_*` tables (Provider Platforms' `oidc_clients` moves there
  too, unused since Canvas signs in with SAML);
- read core's `users` and `facilities`.

Postgres refuses anything else.

- **Migrations** are in `internal/database/migrations` and run as core's
  database user. Their ledger is `public.goose_db_version_providerplatforms`,
  Provider Platforms' own, so a site that ran Provider Platforms doesn't run
  its migration again. Never edit a merged migration; add a new one.
- **Create new tables in the `provider` schema** (`SET LOCAL search_path =
  provider;` at the top of the migration), so the role can use them.

## Tests

- The workflow tests in `internal/handlers` run the routes, the worker and
  sign-in against a real Postgres through a fake platform. They need a
  server where they may create and drop databases, named by
  `PLATFORM_PROVIDER_TEST_DSN`; without it they're skipped. CI runs them
  against a throwaway Postgres:

  ```sh
  docker run -d --name pp-testpg -e POSTGRES_PASSWORD=test -p 55432:5432 postgres:16
  PLATFORM_PROVIDER_TEST_DSN='postgres://postgres:test@127.0.0.1:55432/postgres?sslmode=disable' make test
  ```

- Each connector's tests (`internal/providers/*`) answer as the platform's
  API does, from a test server.
- Nothing here calls a real platform. Check a change against a test Canvas,
  Essential Education's QA district or a Kolibri 0.19.5 through core's
  `make platform-provider`.

## How to release

1. Merge PRs to `main` with conventional-commit titles (`feat: ...`,
   `fix: ...`), with the Jira ticket at the end:
   `fix(canvas): keep residents' enrollments on a retry (EN-123)`. Each merge
   pushes `:sha-<short>` to ECR, then moves `:latest` to it if it's still the
   tip of `main`. Once staging runs this service, it also sets staging's tag
   in `unlocked-platform`, which deploys staging.
2. release-please keeps a `chore(main): release X.Y.Z` PR open with the
   changelog. A `feat` bumps the minor version, a `fix` the patch (before
   1.0.0, a breaking change bumps the minor version).
3. Merge that PR when you want a release. It tags `vX.Y.Z`, and CI pushes
   `:X.Y.Z` to ECR.

The `conventional commits` and `pr title` checks allow `feat`, `fix`, `perf`,
`revert`, `chore`, `docs`, `style`, `refactor`, `test`, `build` and `ci`. A
`!` after the type marks a breaking change.

## How to deploy

The templates belong in `unlocked-platform` and aren't there yet: the `serve`
Deployment, with its readiness probe on `/api/healthcheck`, and Service; the
`worker` Deployment with one replica; a migrate Job that runs after core's;
and the settings above as secrets. Core's server needs `PLATFORM_PROVIDER_URL`
and `PLATFORM_PROVIDER_TOKEN`. Pin the release in each site file except
staging, which follows `main` (see How to release), and deploy through the
deploy workflow.

## Vulnerability alerts

`govulncheck` runs on every PR, on every push to `main`, every Monday, and on demand, against the Go
version in `go.mod`. Vulnerabilities fail the check and post to #unlockedv2-alerts through
the `SLACK_WEBHOOK_URL` secret; a run that couldn't check fails without posting. Without
the secret, a finding shows only as a red check. To fix one, bump the module
(`go get <module>@<fixed version>`, `go mod tidy`) or the `go` line in `go.mod` to the
patch release that fixes it.
