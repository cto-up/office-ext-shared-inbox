.PHONY: test deploy

test:
	go vet ./... && go test ./...

deploy: ## 404Ville's own servers. For yours, see "On a server" in README.md
	@script=$$(glab api --hostname gitlab.com "projects/ctoup%2Foffice-extensions/repository/files/deploy%2Fship.sh/raw?ref=main") && bash -c "$$script"
