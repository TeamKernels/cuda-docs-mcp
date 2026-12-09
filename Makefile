VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
FLAGS = -trimpath -ldflags "-s -w -X main.version=$(VERSION)"
export CGO_ENABLED = 0

build:
	go build $(FLAGS) -o dist/cuda-docs-mcp ./cmd/cuda-docs-mcp

build-all:
	GOOS=linux GOARCH=amd64 go build $(FLAGS) -o dist/cuda-docs-mcp-linux-amd64 ./cmd/cuda-docs-mcp
	GOOS=windows GOARCH=amd64 go build $(FLAGS) -o dist/cuda-docs-mcp-windows-amd64.exe ./cmd/cuda-docs-mcp

test:
	go test ./...

test-integration:
	CUDA_DOCS_FIXTURE=$(CURDIR)/CUDA_12.6.0_docs go test ./... -count=1

test-docker:
	CUDA_DOCS_DOCKER=1 go test ./test/... -count=1

fixtures:
	./scripts/make-fixtures.sh

lint:
	go vet ./...
	@command -v staticcheck >/dev/null && staticcheck ./... || echo "staticcheck not installed; skipped"

.PHONY: build build-all test test-integration test-docker fixtures lint
