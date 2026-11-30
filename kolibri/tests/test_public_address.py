"""Run with: python3 -m unittest discover -s kolibri/tests (no Kolibri needed)."""

import os
import sys
import types
import unittest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "kolibri_unlocked_signin"))

from public_address import check_content_server, install, parse_origin  # noqa: E402


class Origin(unittest.TestCase):
    def test_accepted(self):
        self.assertEqual(parse_origin(""), "")
        self.assertEqual(parse_origin(None), "")
        self.assertEqual(parse_origin("https://Kolibri.State.Example/"), "https://kolibri.state.example")
        self.assertEqual(parse_origin("https://kolibri.example:8443"), "https://kolibri.example:8443")
        self.assertEqual(parse_origin("http://127.0.0.1:8000"), "http://127.0.0.1:8000")

    def test_refused(self):
        for raw in [
            "http://kolibri.example",
            "https://kolibri.example/learn",
            "https://kolibri.example/?x=1",
            "https://user:pw@kolibri.example",
            "ftp://kolibri.example",
            "kolibri.example",
        ]:
            with self.assertRaises(ValueError, msg=raw):
                parse_origin(raw)


class Install(unittest.TestCase):
    def library(self):
        m = types.ModuleType("fake")
        m.absolutify = lambda request, path: "http://internal:8000" + path
        return m

    def test_return_address_from_public_origin(self):
        views, auth = self.library(), self.library()
        install("https://kolibri.example", [views, auth])
        install("https://kolibri.example", [views, auth])  # idempotent
        for m in (views, auth):
            self.assertEqual(m.absolutify(object(), "/oidccallback/"), "https://kolibri.example/oidccallback/")

    def test_unset_keeps_request_address(self):
        views = self.library()
        install("", [views])
        self.assertEqual(views.absolutify(None, "/oidccallback/"), "http://internal:8000/oidccallback/")

    def test_changed_library_refused(self):
        with self.assertRaises(RuntimeError):
            install("https://kolibri.example", [types.ModuleType("changed")])


class ContentServer(unittest.TestCase):
    def test_fixed_port_on_the_same_host(self):
        check_content_server("https://kolibri.example", 8443, "")
        check_content_server("", 0, "")  # local test without a public address

    def test_refused(self):
        for port, origin in [(0, ""), (8443, "https://content.example"), (8443, 8443)]:
            with self.assertRaises(RuntimeError, msg=(port, origin)):
                check_content_server("https://kolibri.example", port, origin)


if __name__ == "__main__":
    unittest.main()
