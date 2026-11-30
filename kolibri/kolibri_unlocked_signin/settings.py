import os

from kolibri.utils.conf import OPTIONS

_o = OPTIONS["UnlockEdSignIn"]

INSTALLED_APPS = ["mozilla_django_oidc"]
AUTHENTICATION_BACKENDS = ["kolibri_unlocked_signin.auth.UnlockEdBackend"]

OIDC_RP_CLIENT_ID = _o["CLIENT_ID"]
OIDC_RP_CLIENT_SECRET = os.environ.get("KOLIBRI_UNLOCKED_CLIENT_SECRET", "")
OIDC_RP_SIGN_ALGO = "RS256"
OIDC_RP_SCOPES = "openid"
OIDC_OP_AUTHORIZATION_ENDPOINT = _o["AUTHORIZATION_ENDPOINT"]
OIDC_OP_TOKEN_ENDPOINT = _o["TOKEN_ENDPOINT"]
OIDC_OP_JWKS_ENDPOINT = _o["JWKS_URI"]
# Never called: residents are matched from the ID token alone.
OIDC_OP_USER_ENDPOINT = ""
OIDC_AUTHENTICATION_CALLBACK_URL = "unlocked_signin:callback"
OIDC_TOKEN_USE_BASIC_AUTH = True  # the client is registered client_secret_basic
OIDC_USE_NONCE = True
OIDC_USE_PKCE = True
OIDC_VERIFY_SSL = True
OIDC_TIMEOUT = 10
OIDC_CREATE_USER = False
OIDC_STORE_ACCESS_TOKEN = False
OIDC_STORE_ID_TOKEN = False

UNLOCKED_ISSUER = _o["ISSUER"]
LOGIN_REDIRECT_URL = "/"
LOGIN_REDIRECT_URL_FAILURE = _o["FAILURE_URL"]
