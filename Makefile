# The image is named after this folder, which is the repo's name.
IMAGE := $(notdir $(CURDIR))

.PHONY: run worker migrate test lint build

# The platform provider's routes live under /api/platform-provider, which
# core forwards to, so serve runs with no PATH_PREFIX.
run:
	go run ./cmd/app serve

worker:
	go run ./cmd/app worker

migrate:
	go run ./cmd/app migrate

# The database tests run when PLATFORM_PROVIDER_TEST_DSN names a Postgres
# server where they may create and drop databases; otherwise they skip.
test:
	go test -race ./...

# The same golangci-lint version CI runs, without installing it locally.
lint:
	docker run --rm -v $(CURDIR):/app -w /app golangci/golangci-lint:v2.14.0 golangci-lint run

build:
	docker build -t $(IMAGE) .
