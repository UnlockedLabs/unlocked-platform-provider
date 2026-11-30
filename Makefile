# The image is named after this folder, which is the repo's name.
IMAGE := $(notdir $(CURDIR))

.PHONY: test lint build kolibri

# The database tests run when PLATFORM_PROVIDER_TEST_DSN names a Postgres
# server where they may create and drop databases; otherwise they skip.
test:
	go test -race ./...
	python3 -m unittest discover -s kolibri/tests

# The same golangci-lint version CI runs, without installing it locally.
lint:
	docker run --rm -v $(CURDIR):/app -w /app golangci/golangci-lint:v2.14.0 golangci-lint run

build:
	docker build -t $(IMAGE) .

# UnlockEd's Kolibri, with the sign-in add-on.
kolibri:
	docker build -f kolibri/Dockerfile -t unlockedlabs.org/kolibri:latest .
