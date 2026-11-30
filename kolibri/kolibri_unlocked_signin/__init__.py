"""UnlockEd sign-in for Kolibri.

Residents reach Kolibri only through UnlockEd's sign-on (OpenID Connect).
The add-on signs a resident in to the one Kolibri account the platform
provider service created for them, found by the permanent UnlockEd sign-in ID
the service writes in the account's Identifier field ("unlocked:<id>"). It
never creates accounts, never matches by username, and never signs in an
account with an admin or coach role. It also refuses Kolibri's content to
anyone who isn't signed in (see gate.py).
"""

__version__ = "0.1.0"
