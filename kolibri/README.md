# Kolibri with UnlockEd sign-in

The Kolibri image each deployment runs, with `kolibri_unlocked_signin`, an
add-on that signs residents in through UnlockEd's sign-on (OpenID Connect).

```
docker build -f kolibri/Dockerfile -t unlockedlabs.org/kolibri:latest .
python3 -m unittest discover -s kolibri/tests
```

## How residents are matched

The platform provider service creates each resident's Kolibri account:

| Kolibri field | Value |
|---|---|
| Username | `ue` + the resident's UnlockEd user number |
| Full name | The resident's name |
| Identifier | `unlocked:` + the resident's permanent UnlockEd sign-in ID |

The add-on signs a resident in to the one account whose Identifier carries
their sign-in ID (the ID token's `sub`; the Kolibri sign-on client uses public
subjects). It never matches by username and never creates accounts. It refuses
when no account or several accounts carry the ID, and when the account has an
admin or coach role or is a superuser, and when the account is in no class:
the platform provider service removes residents from every class when their
access ends, so a resident whose access ended can't sign in until they're
enrolled again. Deleted accounts are ignored. A refused resident is sent to
`KOLIBRI_UNLOCKED_FAILURE_URL`.

It checks the ID token's signature and nonce (through mozilla-django-oidc),
and its issuer, audience, authorized party, expiry and issue time (which that
library doesn't check). PKCE is on and TLS certificates are verified.

## Content only for people who are signed in

Kolibri alone shows its channels, lessons and files to anyone who can reach
it, even with guest access off. The add-on wraps Kolibri's main server and
its sandboxed content server so that, without a signed-in session, it refuses
(403):

- the content API (`/api/content/`) and content files (`/content/`)
- the public API (`/api/public/`), apart from the facility list and device
  info, which Kolibri's sign-in page and the platform provider service need
- everything on the sandboxed content server

The same applies to a resident's account (one carrying the UnlockEd ID) that
is in no class, so a resident still signed in when their access ends loses
Kolibri's content at once. Kolibri's administrators and coaches are
unaffected.

Kolibri's own pages, scripts and sign-in are unchanged. The service turns
guest access off when resident restrictions are applied, and its setup check
confirms both (`sign_in_settings`, `content_sign_in`). If Kolibri's server
code changes so the add-on can't wrap it, Kolibri refuses to start.

## Settings

Every value belongs to one deployment (one state) and is never shared. The
deployment generates the admin login and the sign-on client's ID and secret
once and keeps them in two secrets of its own (called `kolibri-admin` and
`kolibri-signin` here; in Kubernetes, two Secrets) that both Kolibri and the
platform provider service read. The service reads the client ID and secret as
`KOLIBRI_SIGNIN_CLIENT_ID` and `KOLIBRI_SIGNIN_CLIENT_SECRET`. For local
development, UnlockEdv2's `config/docker-compose.platform-provider.yml` sets
every value.

| Environment variable | Value | Source |
|---|---|---|
| `KOLIBRI_DATABASE_PASSWORD` | Kolibri's database password (also `KOLIBRI_DATABASE_HOST`, `_NAME`, `_USER`; the image defaults them to `postgres`, `kolibri`, `kolibri`) | A per-deployment secret, like Hydra's DSN |
| `KOLIBRI_ADMIN_USERNAME` | The platform provider service's Kolibri account. No spaces or line breaks; Kolibri refuses to start otherwise | The deployment's `kolibri-admin` secret, shared with the platform provider service |
| `KOLIBRI_ADMIN_PASSWORD` | That account's password, generated randomly at deployment | Same secret |
| `KOLIBRI_FACILITY_NAME` | The facility a new Kolibri is provisioned with (default `UnlockEd`) | The deployment's settings |
| `KOLIBRI_UNLOCKED_CLIENT_ID` | The Kolibri sign-on client's ID | The deployment's `kolibri-signin` secret, shared with the platform provider service |
| `KOLIBRI_UNLOCKED_CLIENT_SECRET` | The Kolibri sign-on client's secret, generated randomly at deployment | Same secret |
| `KOLIBRI_UNLOCKED_PUBLIC_URL` | The https address residents open Kolibri at, without a path. Sign-on's return address is built from it. Unset only for a local test on a loopback address | The deployment's Kolibri address, the same value as the service's `KOLIBRI_BROWSER_URL` |
| `KOLIBRI_ZIP_CONTENT_PORT` | The sandboxed content server's port (interactive lessons). The image sets 8443 | Leave as is; the front end publishes this port |
| `KOLIBRI_UNLOCKED_ISSUER` | The issuer in UnlockEd's ID tokens | The deployment's sign-on address |
| `KOLIBRI_UNLOCKED_AUTHORIZATION_ENDPOINT` | The sign-on page browsers are sent to | The deployment's address + `/oauth2/auth` |
| `KOLIBRI_UNLOCKED_TOKEN_ENDPOINT` | Hydra's token endpoint, called by Kolibri | Internal address |
| `KOLIBRI_UNLOCKED_JWKS_URI` | Hydra's signing keys, read by Kolibri | Internal address |
| `KOLIBRI_UNLOCKED_FAILURE_URL` | Where a refused resident goes | The deployment's address + `/learning-platforms/my-learning` |

The platform provider service registers the sign-on client with Hydra using
the ID and secret from `kolibri-signin`, so nobody copies a secret by hand.

Before Kolibri starts, the image runs `kolibri manage unlocked_provision`. On
a new Kolibri it provisions the device with one facility and the service's
account (a superuser, so it administers the facility and has device
permissions), from `kolibri-admin`. On every later start it sets that
account's password from the secret again, so a rotated secret takes effect
when Kolibri and the service restart. Without the two settings it does
nothing. The service then adds this Kolibri to UnlockEd's Learning Platforms
itself, with the same login stored encrypted on the platform row, like every
platform's credentials.

Kolibri must be reached over HTTPS by the service: put TLS in front of it,
as for every platform.

## Hosting behind HTTPS

Tested with a front end like a cloud ingress (TLS on the public host name,
Kolibri behind it on plain HTTP):

- Publish two HTTPS ports on Kolibri's host name: 443 to Kolibri's port 8000,
  and 8443 to its sandboxed content server, port 8443. Kolibri tells
  browsers to load interactive lessons from the same host name on 8443. A
  front end that opens only 443 leaves every interactive lesson unable to
  load.
- Keep the content server on the same host name. A separate content host
  name (`KOLIBRI_ZIP_CONTENT_ORIGIN`) doesn't get the Kolibri sign-in
  cookie, so the add-on would refuse every lesson; Kolibri 0.19.5 also fails
  every page when that setting is a port. The add-on stops Kolibri from
  starting with either setting, or without a fixed content port, when
  `KOLIBRI_UNLOCKED_PUBLIC_URL` is set.
- Set `KOLIBRI_UNLOCKED_PUBLIC_URL` to the public address. Behind a front end
  Kolibri sees plain HTTP and may see an internal host name, so without it
  the sign-on return address wouldn't match the one the service registers and
  every resident sign-in would fail.
- Residents' Kolibri accounts and work must survive every redeploy. They are
  in Kolibri's Postgres database, which must be kept and backed up like
  UnlockEd's. Keep `KOLIBRI_HOME` (`/kolibrihome`: downloaded channels and
  Kolibri's settings) on a persistent volume too; the image enables the
  add-on there every time Kolibri starts. If Kolibri's database is lost, the
  platform provider service stops setting Kolibri up until it is restored
  (see `KOLIBRI_ACCEPT_NEW_FACILITY` in the service's README).
