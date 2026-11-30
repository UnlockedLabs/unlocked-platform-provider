from django.urls import re_path
from mozilla_django_oidc.views import OIDCAuthenticationCallbackView
from mozilla_django_oidc.views import OIDCAuthenticationRequestView

# The same addresses the platform provider service registers for Kolibri.
app_name = "unlocked_signin"
urlpatterns = [
    re_path(r"^oidcauthenticate/$", OIDCAuthenticationRequestView.as_view(), name="start"),
    re_path(r"^oidccallback/$", OIDCAuthenticationCallbackView.as_view(), name="callback"),
]
