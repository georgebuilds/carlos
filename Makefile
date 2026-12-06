.PHONY: build test vet web-test web-build clean tree-bootstrap tree-teardown

GO ?= go
NPM ?= npm

build:
	CGO_ENABLED=0 $(GO) build ./cmd/carlos

test:
	$(GO) test -count=1 ./...

vet:
	$(GO) vet ./...

web-test:
	$(NPM) --prefix web test

web-build:
	$(NPM) --prefix web run build

clean: tree-teardown

tree-bootstrap:
	@./scripts/tree-bootstrap.sh

tree-teardown:
	@./scripts/tree-teardown.sh
