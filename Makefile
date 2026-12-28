SHELL := /bin/bash
.DEFAULT_GOAL := help
.PHONY: help install run test test-race test-all

help: ## What you can run
	@awk -F':.*## ' '/^[a-z-]+:.*## / { printf "  make %-14s %s\n", $$1, $$2 }' $(MAKEFILE_LIST)

install: ## The packages
	go mod download

run: ## The service, for an Office on this computer. It needs DATABASE_URL and ENCRYPTION_KEY
	@[ -n "$$DATABASE_URL" ] && [ -n "$$ENCRYPTION_KEY" ] || { echo "Set DATABASE_URL and ENCRYPTION_KEY: see Run it in README.md"; exit 1; }
	OFFICE_URL="$${OFFICE_URL:-http://localhost:7001}" OFFICE_EXT_DEV=1 PORT="$${PORT:-7101}" go run .

test: ## The tests. OFFICE_EXT_TEST_DSN: a database to throw away, for those that need one
	go vet ./... && go test -count=1 ./...

test-race: ## The same with the race detector, which takes several times the memory
	go test -race -skip TestMemory ./...

test-all: test test-race ## Everything, before a push

.PHONY: deploy
deploy: ## 404Ville's own servers. For yours, see "On a server" in README.md
	@script=$$(glab api --hostname gitlab.com "projects/ctoup%2Foffice-extensions/repository/files/deploy%2Fship.sh/raw?ref=main") && bash -c "$$script"
