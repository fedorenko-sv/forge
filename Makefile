# Forge dev entrypoints. Windows note: no make on this box — targets are
# documented one-liners; docs/PLAN.md acceptance criteria always use raw
# commands that run in plain git-bash.
GO ?= go

.PHONY: build vet test fmt lint compose-up compose-up-full run-worker run-api run-webui run-mockllm temporal-dev

build:
	$(GO) build ./...

vet:
	$(GO) vet ./...

test:
	$(GO) test ./...

fmt:
	gofmt -w ./cmd ./internal

lint:
	golangci-lint run ./...

compose-up:
	docker compose up -d postgres temporal temporal-ui prometheus chromium

compose-up-full:
	docker compose -f docker-compose.yml -f docker-compose.app.yml up --build

run-worker:
	$(GO) run ./cmd/worker

run-api:
	$(GO) run ./cmd/api

run-webui:
	$(GO) run ./cmd/webui

run-mockllm:
	$(GO) run ./cmd/mockllm

# Native Temporal dev server (no Docker): winget install Temporal.TemporalCLI
temporal-dev:
	temporal server start-dev --db-filename "$${LOCALAPPDATA:-.}/temporal-dev.db"
