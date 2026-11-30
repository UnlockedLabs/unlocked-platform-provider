"""Run with: python3 -m unittest discover -s kolibri/tests (no Kolibri needed)."""

import os
import sys
import unittest
from types import SimpleNamespace

sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "kolibri_unlocked_signin"))

from claims import MARKER_PREFIX, ClaimError, check_claims, marker_for, may_use_kolibri  # noqa: E402

ISS, CID, NOW = "https://unlocked.example", "client-1", 1_800_000_000
SUB = "0b9d3c1e-6a0f-4c1a-9a55-2f5f8f9b7e21"


def token(**over):
    p = {"iss": ISS, "aud": [CID], "exp": NOW + 300, "iat": NOW - 5, "sub": SUB}
    p.update(over)
    return {k: v for k, v in p.items() if v is not None}


class CheckClaims(unittest.TestCase):
    def test_valid(self):
        check_claims(token(), ISS, CID, NOW)
        check_claims(token(aud=CID), ISS, CID, NOW)
        check_claims(token(aud=[CID, "other"], azp=CID), ISS, CID, NOW)
        check_claims(token(exp=NOW - 30), ISS, CID, NOW)  # within leeway

    def test_refused(self):
        cases = {
            "issuer": token(iss="https://evil.example"),
            "no issuer": token(iss=None),
            "audience": token(aud=["other"]),
            "audience string": token(aud="other"),
            "no audience": token(aud=None),
            "audience not list": token(aud={"x": CID}),
            "azp missing with several audiences": token(aud=[CID, "other"]),
            "azp wrong": token(aud=[CID, "other"], azp="other"),
            "expired": token(exp=NOW - 61),
            "no exp": token(exp=None),
            "exp string": token(exp=str(NOW + 300)),
            "exp bool": token(exp=True),
            "future iat": token(iat=NOW + 61),
            "no iat": token(iat=None),
        }
        for name, p in cases.items():
            with self.subTest(name), self.assertRaises(ClaimError):
                check_claims(p, ISS, CID, NOW)

    def test_unconfigured(self):
        for iss, cid in (("", CID), (ISS, ""), (None, CID)):
            with self.assertRaises(ClaimError):
                check_claims(token(), iss, cid, NOW)
        # A token whose empty claims match the empty settings is still refused.
        with self.assertRaises(ClaimError):
            check_claims(token(iss="", aud=[""]), "", "", NOW)


class Marker(unittest.TestCase):
    def test_marker(self):
        self.assertEqual(marker_for(SUB), "unlocked:" + SUB)

    def test_not_an_unlocked_id(self):
        for sub in (None, "", "lilly.gislason305", SUB.upper(), SUB + "x", " " + SUB, "unlocked:" + SUB, 42):
            with self.subTest(sub=sub):
                self.assertIsNone(marker_for(sub))


if __name__ == "__main__":
    unittest.main()


class MayUseKolibri(unittest.TestCase):
    def test_resident_needs_a_class(self):
        resident = SimpleNamespace(id_number=MARKER_PREFIX + "1b4e28ba-2fa1-11d2-883f-0016d3cca427")
        self.assertTrue(may_use_kolibri(resident, lambda a: True))
        self.assertFalse(may_use_kolibri(resident, lambda a: False))

    def test_other_accounts_unaffected(self):
        for id_number in ("", None, "staff-7", "UNLOCKED:x"):
            with self.subTest(id_number):
                self.assertTrue(may_use_kolibri(SimpleNamespace(id_number=id_number), lambda a: False))
        self.assertTrue(may_use_kolibri(SimpleNamespace(), lambda a: False))
