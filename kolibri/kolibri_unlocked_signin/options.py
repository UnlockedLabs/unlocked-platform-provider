"""Kolibri options, each settable by environment variable.

The client secret is read from KOLIBRI_UNLOCKED_CLIENT_SECRET in settings.py,
not here, so it is never written to Kolibri's options file.
"""


def _option(envvar, default=""):
    return {"type": "string", "default": default, "envvars": (envvar,)}


option_spec = {
    "UnlockEdSignIn": {
        # The sign-on client registered for this Kolibri.
        "CLIENT_ID": _option("KOLIBRI_UNLOCKED_CLIENT_ID"),
        # The issuer UnlockEd's sign-on puts in every ID token.
        "ISSUER": _option("KOLIBRI_UNLOCKED_ISSUER"),
        # The address residents open Kolibri at (https, no path). Sign-on's
        # return address is built from it (public_address.py).
        "PUBLIC_URL": _option("KOLIBRI_UNLOCKED_PUBLIC_URL"),
        # The sign-on page the resident's browser is sent to.
        "AUTHORIZATION_ENDPOINT": _option("KOLIBRI_UNLOCKED_AUTHORIZATION_ENDPOINT"),
        # Server-to-server addresses Kolibri calls itself.
        "TOKEN_ENDPOINT": _option("KOLIBRI_UNLOCKED_TOKEN_ENDPOINT"),
        "JWKS_URI": _option("KOLIBRI_UNLOCKED_JWKS_URI"),
        # Where a resident who can't be signed in is sent (UnlockEd's
        # Learning Platforms page).
        "FAILURE_URL": _option("KOLIBRI_UNLOCKED_FAILURE_URL", "/"),
    }
}
