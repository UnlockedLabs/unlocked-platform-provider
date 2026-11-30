"""Content only for people who are signed in.

Kolibri serves its channels, lessons and files to anyone who can reach it,
even with guest access off: the content API answers without a session, and
content files are served below Django, before any Django check runs. The
gate wraps Kolibri's two web applications (the main one and the sandboxed
content one) so that no content leaves Kolibri without a signed-in session.

A resident whose access ended (whose account is in no class) gets no
content either, though their Kolibri session is still open.

Everything else passes through unchanged: Kolibri's own pages, scripts and
sign-in, the facility list, and every API that already requires a session.
"""

import logging
import posixpath
import re
from types import SimpleNamespace

logger = logging.getLogger(__name__)

# Below the URL prefix, on the main application. The facility list and
# device info stay open: Kolibri's admin sign-in page needs them, and the
# platform provider service reads the facility list when an admin sets up
# the platform.
CONTENT_PATHS = ("content/", "api/content/", "api/public/")
OPEN_PATHS = ("api/public/v1/facility/", "api/public/info/")

REFUSED_BODY = b"Sign in through UnlockEd to see Kolibri's content.\n"

_slashes = re.compile(r"/{2,}")


def normalize(path):
    """The path as files and URLs are resolved: repeated slashes collapsed
    and dot segments removed, keeping a trailing slash."""
    if not path.startswith("/"):
        path = "/" + path
    path = _slashes.sub("/", path)
    trailing = path.endswith("/") or path.endswith("/.") or path.endswith("/..")
    path = posixpath.normpath(path)
    if path.startswith("//"):
        path = "/" + path.lstrip("/")
    if trailing and not path.endswith("/"):
        path += "/"
    return path


def needs_sign_in(path, prefix="/"):
    """Whether a request for path on the main application serves content."""
    path = normalize(path)
    if not path.startswith(prefix):
        return False
    rest = path[len(prefix):]
    if any(rest.startswith(p) for p in OPEN_PATHS):
        return False
    # "api/content" without its slash is the same route to Django.
    return any(rest.startswith(p) or rest + "/" == p for p in CONTENT_PATHS)


def decode_path(environ):
    """PATH_INFO as Kolibri's file server and Django decode it."""
    raw = environ.get("PATH_INFO", "")
    return raw.encode("iso-8859-1", "replace").decode("utf-8", "replace")


def in_a_class(user):
    """Whether the Kolibri account is a learner in at least one class."""
    from kolibri.core.auth.constants.collection_kinds import CLASSROOM
    from kolibri.core.auth.models import Membership

    return Membership.objects.filter(user=user, collection__kind=CLASSROOM).exists()


def session_user_is_signed_in(environ):
    """Whether the request's Kolibri session belongs to a signed-in account
    that may use Kolibri. Uses Django's own session store and user lookup."""
    from importlib import import_module

    from django.conf import settings
    from django.contrib.auth import get_user
    from django.db import close_old_connections
    from django.http.cookie import parse_cookie

    key = parse_cookie(environ.get("HTTP_COOKIE", "")).get(settings.SESSION_COOKIE_NAME)
    if not key:
        return False
    close_old_connections()
    request = SimpleNamespace(session=import_module(settings.SESSION_ENGINE).SessionStore(key))
    user = get_user(request)
    if not user.is_authenticated:
        return False
    from .claims import may_use_kolibri

    return may_use_kolibri(user, in_a_class)


class SignedInOnly:
    """WSGI wrapper: refuses content to requests without a signed-in session.
    every_path=True guards every request (the sandboxed content server)."""

    def __init__(self, app, prefix="/", every_path=False, signed_in=session_user_is_signed_in):
        self.app = app
        self.prefix = prefix
        self.every_path = every_path
        self.signed_in = signed_in

    def __call__(self, environ, start_response):
        if self.every_path or needs_sign_in(decode_path(environ), self.prefix):
            try:
                allowed = self.signed_in(environ)
            except Exception:
                logger.exception("Couldn't check the Kolibri session; refusing content")
                allowed = False
            if not allowed:
                start_response("403 Forbidden", [
                    ("Content-Type", "text/plain; charset=utf-8"),
                    ("Content-Length", str(len(REFUSED_BODY))),
                    ("Cache-Control", "no-store"),
                ])
                return [REFUSED_BODY]
        return self.app(environ, start_response)


def url_prefix():
    from kolibri.utils.conf import OPTIONS

    prefix = OPTIONS["Deployment"]["URL_PATH_PREFIX"].strip("/")
    return "/" + prefix + "/" if prefix else "/"


def install():
    """Wraps the applications Kolibri's server mounts. Raises if Kolibri's
    server has changed, so Kolibri doesn't start without the gate."""
    from kolibri.utils import server

    def wrap(cls, **kwargs):
        original = cls.__dict__.get("application")
        if not isinstance(original, property):
            raise RuntimeError(
                "kolibri_unlocked_signin: Kolibri's server changed; "
                "content can't be limited to signed-in accounts"
            )
        if getattr(original.fget, "_unlocked_gate", False):
            return

        def application(self):
            return SignedInOnly(original.fget(self), **kwargs)

        application._unlocked_gate = True
        setattr(cls, "application", property(application))

    wrap(server.KolibriServerPlugin, prefix=url_prefix())
    wrap(server.ZipContentServerPlugin, every_path=True)
