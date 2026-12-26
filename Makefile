STATICCHECK := honnef.co/go/tools/cmd/staticcheck@v0.8.2
GOVULNCHECK := golang.org/x/vuln/cmd/govulncheck@v1.11.0
GOSEC := github.com/securego/gosec/v2/cmd/gosec@v2.31.0
FOUNDRY := ghcr.io/foundry-rs/foundry:v1.11.0
DEV := docker compose -f compose.yml -f compose.dev.yml
TEST_DB_PORT ?= 55432
LG_TEST_DATABASE_URL ?= postgres://lg:lg@127.0.0.1:$(TEST_DB_PORT)/lg?sslmode=disable

.PHONY: env dev down observe test test-db contracts fmt-check lint vuln sec image ci load

env:
	./scripts/make-env.sh

dev:
	$(DEV) up -d --build

observe:
	OTEL_EXPORTER_OTLP_ENDPOINT=http://jaeger:4318 $(DEV) --profile observability up -d --build

down:
	$(DEV) --profile observability down

test-db:
	docker run -d --rm --name lg-test-pg -e POSTGRES_USER=lg -e POSTGRES_PASSWORD=lg -e POSTGRES_DB=lg \
		-p 127.0.0.1:$(TEST_DB_PORT):5432 postgres:19-alpine

test:
	LG_TEST_DATABASE_URL='$(LG_TEST_DATABASE_URL)' go test -p 2 -count=1 ./...

contracts:
	docker run --rm --user "$$(id -u):$$(id -g)" -e HOME=/tmp -v "$(CURDIR)/contracts:/c" -w /c \
		--entrypoint forge $(FOUNDRY) test

fmt-check:
	@test -z "$$(gofmt -l .)" || { gofmt -l .; exit 1; }

lint:
	go vet ./...
	go run $(STATICCHECK) ./...

vuln:
	go run $(GOVULNCHECK) ./...

sec:
	# G115 flags every integer conversion; here they are block numbers and bounded amounts.
	go run $(GOSEC) -quiet -exclude=G115 ./...

image:
	docker build -t ledgergate:local .

ci: fmt-check lint test contracts vuln sec image

load:
	k6 run load/payments.js
