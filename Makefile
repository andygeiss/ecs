# Copied from the baseline (stack/makefile.md). Adjust per its rule 5; record
# any other deviation in the README.

# Targets are alphabetical, so the default is named rather than first.
PKG = ./...
.DEFAULT_GOAL = check
.PHONY: check ci ci-full ci-plan fmt test

# Default. Every gate, in this order (operations/ci.md), against the working
# tree. Run before every commit.
check:
	test -z "$$(gofmt -l .)" || (gofmt -l . && exit 1)
	go vet ./...
	go fix -diff ./...
	go run honnef.co/go/tools/cmd/staticcheck@latest ./...
	go run golang.org/x/vuln/cmd/govulncheck@latest ./...
	go mod tidy -diff
	go run ./scripts/testscope.go test
	CGO_ENABLED=0 go build -trimpath ./...

# Record the tested commit only after the entire archive passes.
ci ci-full:
	@set -eu; h=$$(git rev-parse HEAD); t=$$(mktemp); d=$$(mktemp -d); trap 'rm -rf "$$t" "$$d"' EXIT; \
	git archive -o "$$t" "$$h"; tar -xf "$$t" -C "$$d"; go -C "$$d" version; \
	$(MAKE) -C "$$d" check TEST_REPO="$(CURDIR)" TEST_HEAD="$$h" TEST_SCOPE="$@" TEST_RESULT="$$t"; \
	TEST_REPO="$(CURDIR)" go -C "$$d" run ./scripts/testscope.go record "$$h" "$$t"

ci-plan:
	go run ./scripts/testscope.go plan

# goimports first: go fix type-checks, so a missing import would stop the
# recipe before goimports could add it. go fix manages the imports its own
# rewrites need.
fmt:
	go run golang.org/x/tools/cmd/goimports@latest -w .
	go fix ./...

# The inner loop.
test:
	go test -race -shuffle=on $(PKG)
