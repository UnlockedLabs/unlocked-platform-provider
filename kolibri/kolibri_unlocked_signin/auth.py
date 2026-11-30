import logging
import time

from kolibri.core.auth.models import FacilityUser
from mozilla_django_oidc.auth import OIDCAuthenticationBackend
from mozilla_django_oidc.auth import SuspiciousOperation

from .claims import ClaimError
from .claims import check_claims
from .claims import marker_for
from .claims import may_use_kolibri
from .gate import in_a_class

logger = logging.getLogger(__name__)


class UnlockEdBackend(OIDCAuthenticationBackend):
    """Signs a resident in to the Kolibri account the platform provider
    service created for them, and to nothing else."""

    def verify_token(self, token, **kwargs):
        # The library checks the signature and nonce, not the issuer,
        # audience or expiry.
        payload = super().verify_token(token, **kwargs)
        try:
            check_claims(payload, self.get_settings("UNLOCKED_ISSUER", ""), self.OIDC_RP_CLIENT_ID, time.time())
        except ClaimError as e:
            raise SuspiciousOperation("UnlockEd ID token refused: %s" % e)
        return payload

    def get_or_create_user(self, access_token, id_token, payload):
        marker = marker_for(payload.get("sub"))
        if marker is None:
            logger.warning("UnlockEd sign-in refused: the sign-in ID isn't a permanent UnlockEd ID")
            return None
        users = list(FacilityUser.objects.filter(id_number=marker, date_deleted__isnull=True)[:2])
        if len(users) != 1:
            logger.warning(
                "UnlockEd sign-in refused: %s Kolibri accounts carry this resident's UnlockEd ID",
                "no" if not users else "several",
            )
            return None
        user = users[0]
        if user.is_superuser or user.roles.exists():
            logger.warning("UnlockEd sign-in refused: Kolibri account %s has an admin or coach role", user.id)
            return None
        if not may_use_kolibri(user, in_a_class):
            logger.warning(
                "UnlockEd sign-in refused: Kolibri account %s is in no class; the resident's access has ended "
                "or they aren't enrolled in a Kolibri course",
                user.id,
            )
            return None
        return user

    def get_userinfo(self, access_token, id_token, payload):
        raise SuspiciousOperation("UnlockEd sign-in doesn't use the userinfo endpoint")
