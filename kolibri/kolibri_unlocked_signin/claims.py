"""ID token checks, the account marker and who may use Kolibri, kept free of
Kolibri and Django so they can be tested on their own."""

import re

# The prefix the platform provider service writes before the resident's
# permanent UnlockEd sign-in ID in the Kolibri account's Identifier field.
# Canvas uses the same form for its SIS ID.
MARKER_PREFIX = "unlocked:"

_IDENTITY = re.compile(r"^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")

# Allowed clock difference between UnlockEd and Kolibri, in seconds.
LEEWAY = 60


class ClaimError(Exception):
    pass


def check_claims(payload, issuer, client_id, now):
    """Raises ClaimError unless the ID token was issued by UnlockEd's sign-on,
    for this client, and is still valid. The signature and nonce are checked
    before this is called."""
    if not issuer or not client_id:
        raise ClaimError("UnlockEd sign-in is not configured")
    if payload.get("iss") != issuer:
        raise ClaimError("wrong issuer")
    aud = payload.get("aud")
    audiences = [aud] if isinstance(aud, str) else aud
    if not isinstance(audiences, list) or client_id not in audiences:
        raise ClaimError("wrong audience")
    if len(audiences) > 1 and payload.get("azp") != client_id:
        raise ClaimError("wrong authorized party")
    exp, iat = payload.get("exp"), payload.get("iat")
    if not _number(exp) or now > exp + LEEWAY:
        raise ClaimError("expired")
    if not _number(iat) or iat > now + LEEWAY:
        raise ClaimError("issued in the future")


def marker_for(subject):
    """The Identifier value for the resident with this sign-in ID, or None if
    it isn't a permanent UnlockEd sign-in ID."""
    if not isinstance(subject, str) or not _IDENTITY.match(subject):
        return None
    return MARKER_PREFIX + subject


def may_use_kolibri(account, in_a_class):
    """Whether a signed-in account may use Kolibri. A resident's account (one
    carrying the UnlockEd marker) may only while it is a learner in at least
    one class: the platform provider service removes residents from every
    class when their access ends. Other accounts (Kolibri's administrators and
    coaches) are unaffected. in_a_class(account) answers the class question."""
    if not str(getattr(account, "id_number", "") or "").startswith(MARKER_PREFIX):
        return True
    return bool(in_a_class(account))


def _number(v):
    return isinstance(v, (int, float)) and not isinstance(v, bool)
