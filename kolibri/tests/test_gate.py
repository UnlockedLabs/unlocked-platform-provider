"""Run with: python3 -m unittest discover -s kolibri/tests (no Kolibri needed)."""

import os
import sys
import unittest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "kolibri_unlocked_signin"))

from gate import REFUSED_BODY, SignedInOnly, needs_sign_in, normalize  # noqa: E402


class Paths(unittest.TestCase):
    def test_content_needs_sign_in(self):
        for p in [
            "/content/storage/a/b/ab12.mp4",
            "/content/databases/x.sqlite3",
            "/content/zipcontent/x.zip/index.html",
            "/api/content/channel/",
            "/api/content",
            "/api/content/contentnode/?parent=x",
            "/api/content/channel-thumbnail/abc/",
            "/api/public/v1/channels",
            "/api/public/v2/contentnode/",
            "/api/public/facilitysearchuser/",
            "/api/public/signup/",
            "/api/public",
            "//content/storage/x",
            "/api//content/channel/",
            "/static/../content/storage/x",
            "/./api/content/channel/",
            "/api/public/v1/facility/../channels",
        ]:
            with self.subTest(p):
                self.assertTrue(needs_sign_in(p), p)

    def test_open(self):
        for p in [
            "/",
            "/en/learn/",
            "/en/auth/",
            "/static/default_frontend/app.js",
            "/api/auth/session/",
            "/api/auth/facilityuser/",
            "/api/public/v1/facility/",
            "/api/public/v1/facility/abc/",
            "/api/public/info/",
            "/oidcauthenticate/",
            "/oidccallback/",
            "/contentish/",
            "/api/contentnode/",
        ]:
            with self.subTest(p):
                self.assertFalse(needs_sign_in(p), p)

    def test_prefix(self):
        self.assertTrue(needs_sign_in("/kolibri/content/storage/x", "/kolibri/"))
        self.assertTrue(needs_sign_in("/kolibri/api/content/channel/", "/kolibri/"))
        self.assertFalse(needs_sign_in("/kolibri/api/public/info/", "/kolibri/"))
        self.assertFalse(needs_sign_in("/content/storage/x", "/kolibri/"))

    def test_normalize(self):
        self.assertEqual(normalize("//a//b/"), "/a/b/")
        self.assertEqual(normalize("/a/./b/../c"), "/a/c")
        self.assertEqual(normalize("/a/b/.."), "/a/")
        self.assertEqual(normalize("a"), "/a")


def call(app, path):
    seen = {}

    def start_response(status, headers):
        seen["status"] = status

    body = b"".join(app({"PATH_INFO": path, "HTTP_COOKIE": "kolibri=x"}, start_response))
    return seen["status"], body


def inner(environ, start_response):
    start_response("200 OK", [])
    return [b"kolibri"]


class Wrapper(unittest.TestCase):
    def test_refuses_content_without_session(self):
        app = SignedInOnly(inner, signed_in=lambda e: False)
        self.assertEqual(call(app, "/api/content/channel/"), ("403 Forbidden", REFUSED_BODY))
        self.assertEqual(call(app, "/en/learn/"), ("200 OK", b"kolibri"))

    def test_allows_signed_in(self):
        app = SignedInOnly(inner, signed_in=lambda e: True)
        self.assertEqual(call(app, "/content/storage/x"), ("200 OK", b"kolibri"))

    def test_session_check_not_run_for_open_paths(self):
        def boom(environ):
            raise AssertionError("checked")

        self.assertEqual(call(SignedInOnly(inner, signed_in=boom), "/static/x.js"), ("200 OK", b"kolibri"))

    def test_fails_closed(self):
        def broken(environ):
            raise RuntimeError("database down")

        app = SignedInOnly(inner, signed_in=broken)
        with self.assertLogs("gate", level="ERROR"):
            self.assertEqual(call(app, "/content/storage/x")[0], "403 Forbidden")

    def test_every_path(self):
        app = SignedInOnly(inner, every_path=True, signed_in=lambda e: False)
        self.assertEqual(call(app, "/static/sandbox.html")[0], "403 Forbidden")
        self.assertEqual(call(SignedInOnly(inner, every_path=True, signed_in=lambda e: True), "/x")[0], "200 OK")

    def test_non_ascii_path(self):
        app = SignedInOnly(inner, signed_in=lambda e: False)
        path = "/content/storage/é.mp4".encode("utf-8").decode("iso-8859-1")
        self.assertEqual(call(app, path)[0], "403 Forbidden")


if __name__ == "__main__":
    unittest.main()
