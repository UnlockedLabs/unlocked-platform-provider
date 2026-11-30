"""The sign-on return address residents' browsers come back to.

Kolibri builds absolute addresses from the request it receives. Behind an
HTTPS front end that is plain http, and the front end may also change the
host, so the return address Kolibri sends to UnlockEd's sign-on wouldn't match
the one the platform provider service registered (the deployment's public
Kolibri address + /oidccallback/), and sign-on would refuse every resident.

With KOLIBRI_UNLOCKED_PUBLIC_URL set to that public address, the add-on builds
the return address from it, in both places the sign-on library does: the
sign-in request and the code exchange. Unset (a local test on a loopback
address), the request's address is used as before.

It also checks that interactive lessons can load behind that address
(check_content_server).
"""

from urllib.parse import urlsplit


def parse_origin(raw):
    """The public address as scheme://host[:port], or "" when unset. Raises
    ValueError unless it is https, or http on a loopback address, without a
    path."""
    raw = (raw or "").strip().rstrip("/")
    if not raw:
        return ""
    u = urlsplit(raw)
    loopback = u.hostname in ("localhost", "127.0.0.1", "::1")
    if (
        not u.hostname
        or u.path
        or u.query
        or u.fragment
        or u.username
        or u.password
        or not (u.scheme == "https" or (u.scheme == "http" and loopback))
    ):
        raise ValueError(
            "KOLIBRI_UNLOCKED_PUBLIC_URL must be the https address residents open "
            "Kolibri at, without a path (http only for a loopback address)"
        )
    return "%s://%s" % (u.scheme, u.netloc.lower())


def install(origin, modules):
    """Makes each sign-on library module build its return address from
    origin. Raises if the library has changed, so Kolibri doesn't start with
    a return address that can't match."""
    if not origin:
        return
    for module in modules:
        current = getattr(module, "absolutify", None)
        if current is None:
            raise RuntimeError(
                "kolibri_unlocked_signin: the sign-on library changed; "
                "the public sign-on return address can't be set"
            )
        if getattr(current, "_unlocked_public", False):
            continue

        def absolutify(request, path, _origin=origin):
            return _origin + path

        absolutify._unlocked_public = True
        module.absolutify = absolutify


def check_content_server(origin, zip_port, zip_origin):
    """Behind a public address, interactive lessons load from Kolibri's
    sandboxed content server at the same host name on a fixed port, which
    the front end publishes. Raises for settings that would break them: a
    random port (none set), which can't be published, or a separate content
    origin, which the browser wouldn't send the Kolibri sign-in cookie to, so
    the add-on would refuse every lesson. (A port as the content origin also
    makes Kolibri 0.19.5 fail every page.)"""
    if not origin:
        return
    if zip_origin:
        raise RuntimeError(
            "kolibri_unlocked_signin: leave KOLIBRI_ZIP_CONTENT_ORIGIN unset; publish "
            "KOLIBRI_ZIP_CONTENT_PORT on Kolibri's host name instead"
        )
    if not zip_port:
        raise RuntimeError(
            "kolibri_unlocked_signin: set KOLIBRI_ZIP_CONTENT_PORT to the port the "
            "front end publishes Kolibri's content server on"
        )


def install_for_kolibri():
    from kolibri.utils.conf import OPTIONS
    from mozilla_django_oidc import auth, views

    origin = parse_origin(OPTIONS["UnlockEdSignIn"]["PUBLIC_URL"])
    deployment = OPTIONS["Deployment"]
    check_content_server(origin, deployment["ZIP_CONTENT_PORT"], deployment["ZIP_CONTENT_ORIGIN"])
    install(origin, [views, auth])
