from django.apps import AppConfig


class UnlockEdSignInConfig(AppConfig):
    name = "kolibri_unlocked_signin"

    def ready(self):
        from . import gate, public_address

        gate.install()
        public_address.install_for_kolibri()
