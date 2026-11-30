# Static build; the runtime image has no shell, package manager or provider code.
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/unlocked-platform-provider ./cmd/unlocked-platform-provider

FROM gcr.io/distroless/static-debian12:nonroot
# Reported by /api/version. CI passes the release version (or sha-<short>),
# the commit and the branch; "unknown" for anyone who builds without them.
ARG APP_VERSION=unknown
ARG GIT_COMMIT=unknown
ARG GIT_BRANCH=unknown
ENV APP_VERSION=$APP_VERSION
ENV GIT_COMMIT=$GIT_COMMIT
ENV GIT_BRANCH=$GIT_BRANCH
COPY --from=build /out/unlocked-platform-provider /unlocked-platform-provider
# 4320: signed /v1 API (TLS). 8080: internal /api/platform-provider, reached through UnlockEd core.
EXPOSE 4320 8080
ENV UNLOCKED_PLATFORM_PROVIDER_LISTEN=:4320
ENTRYPOINT ["/unlocked-platform-provider"]
