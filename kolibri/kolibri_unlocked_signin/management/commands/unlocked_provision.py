"""Sets up this deployment's Kolibri for UnlockEd, before Kolibri starts.

On a new Kolibri it provisions the device with one facility
(KOLIBRI_FACILITY_NAME, "UnlockEd" if unset) and the platform provider
service's account (KOLIBRI_ADMIN_USERNAME and KOLIBRI_ADMIN_PASSWORD, from the
deployment's kolibri-admin secret, which the service reads too). On every
later start it keeps that account's password in line with the secret, so a
rotated secret takes effect when Kolibri and the service restart.

The service then adds this Kolibri to UnlockEd's Learning Platforms itself and
applies the resident restrictions. Without the two settings nothing is done.
"""

import logging
import os

from django.core.management.base import BaseCommand, CommandError
from django.db import transaction

logger = logging.getLogger(__name__)

DEFAULT_FACILITY_NAME = "UnlockEd"


class Command(BaseCommand):
    help = "Provisions Kolibri with one facility and the platform provider service's account."

    def handle(self, *args, **options):
        username = os.environ.get("KOLIBRI_ADMIN_USERNAME", "")
        password = os.environ.get("KOLIBRI_ADMIN_PASSWORD", "")
        if not username and not password:
            logger.info("KOLIBRI_ADMIN_USERNAME and KOLIBRI_ADMIN_PASSWORD not set; not provisioning")
            return
        if not username or not password:
            raise CommandError("KOLIBRI_ADMIN_USERNAME and KOLIBRI_ADMIN_PASSWORD must be set together")
        # The platform provider service refuses the same values, so the
        # account made here is always the one it signs in as.
        if any(c.isspace() for c in username):
            raise CommandError("KOLIBRI_ADMIN_USERNAME can't contain spaces or line breaks")
        if "\r" in password or "\n" in password:
            raise CommandError("KOLIBRI_ADMIN_PASSWORD can't contain line breaks")

        from kolibri.core.auth.models import Facility, FacilityUser
        from kolibri.core.device.models import DevicePermissions
        from kolibri.core.device.utils import device_provisioned, setup_device_and_facility

        if not device_provisioned():
            name = os.environ.get("KOLIBRI_FACILITY_NAME", "").strip() or DEFAULT_FACILITY_NAME
            setup_device_and_facility(None, name, "formal", {}, {"language_id": "en"}, username, password)
            logger.info("Provisioned Kolibri with facility %r and the service's account", name)
            return

        facility = Facility.get_default_facility()
        if facility is None:
            raise CommandError("Kolibri is provisioned but has no default facility")
        with transaction.atomic():
            user = FacilityUser.objects.filter(facility=facility, username__iexact=username).first()
            if user is None:
                FacilityUser.objects.create_superuser(username, password, facility=facility)
                logger.info("Created the service's account in facility %r", facility.name)
                return
            if not user.check_password(password):
                user.set_password(password)
                user.save()
                logger.info("Updated the service's account password from the deployment secret")
            if not user.is_superuser:
                DevicePermissions.objects.update_or_create(
                    user=user, defaults={"is_superuser": True, "can_manage_content": True}
                )
                logger.info("Gave the service's account Kolibri's device permissions")
