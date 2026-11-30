# Kolibri with UnlockEd sign-in. Build from the repository root:
#   docker build -f kolibri/Dockerfile -t unlockedlabs.org/kolibri:latest .
# Replaces UnlockEdv2's config/kolibri.Dockerfile, whose Debian 11 base can no
# longer install packages, and Learning Equality's 2023 sign-on add-on.
FROM python:3.11-slim-bookworm

# Kolibri lists the device's network addresses with `ip`.
RUN apt-get update \
  && apt-get install -y --no-install-recommends iproute2 \
  && rm -rf /var/lib/apt/lists/*

WORKDIR /kolibri
RUN python3 -m venv .
ENV PATH="/kolibri/bin:$PATH"
# mozilla-django-oidc is installed without its dependencies so pip doesn't add
# a second Django beside the one Kolibri bundles (3.2).
RUN pip install --no-cache-dir --upgrade pip setuptools \
  && pip install --no-cache-dir psycopg2-binary==2.9.9 kolibri==0.19.5 \
     josepy==2.3.0 requests==2.34.2 cryptography==50.0.2 \
  && pip install --no-cache-dir --no-deps mozilla-django-oidc==4.0.1

COPY kolibri/pyproject.toml /src/
COPY kolibri/kolibri_unlocked_signin /src/kolibri_unlocked_signin
RUN pip install --no-cache-dir --no-deps /src

ENV KOLIBRI_HOME=/kolibrihome
ENV KOLIBRI_RUN_MODE=production
ENV KOLIBRI_HTTP_PORT=8000
# The sandboxed content server (interactive lessons) on a fixed port, which the
# HTTPS front end publishes as the same port on Kolibri's host name. Kolibri
# tells browsers this port; its default (a random port) can't be published.
ENV KOLIBRI_ZIP_CONTENT_PORT=8443
ENV KOLIBRI_DATABASE_ENGINE=postgres
ENV KOLIBRI_DATABASE_NAME=kolibri
ENV KOLIBRI_DATABASE_USER=kolibri
ENV KOLIBRI_DATABASE_HOST=postgres
EXPOSE 8000 8443
# Enables the add-on in KOLIBRI_HOME on every start, so a KOLIBRI_HOME kept on
# a volume (which hides anything written there when the image was built)
# still signs residents in through UnlockEd and keeps content to signed-in
# residents. Then provisions the device and the platform provider service's
# account from the deployment's kolibri-admin secret (unlocked_provision),
# and starts Kolibri.
CMD ["sh", "-c", "kolibri plugin enable kolibri_unlocked_signin && kolibri manage unlocked_provision && exec kolibri start --foreground"]
