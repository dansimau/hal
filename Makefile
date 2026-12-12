SHELL := /bin/bash

# Keep GO_TEST_COVERAGE_VERSION in sync with the go-test-coverage action
# version in .github/workflows/checks.yaml.
GO_TEST_COVERAGE_VERSION := v2.23.1

# golangci-lint is a Go tool pinned in go.mod (tool directive).
.PHONY: lint
lint:
	go tool golangci-lint run

.PHONY: test
test:
	set -o pipefail; go test -race -v ./... -coverprofile=./cover.out -covermode=atomic -coverpkg=./... -json | python3 testutil/colourise-go-test-output.py >/dev/null
	go run github.com/vladopajic/go-test-coverage/v2@$(GO_TEST_COVERAGE_VERSION) --config=./.testcoverage.yaml
