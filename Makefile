# index-watcher build targets. The daemon targets Linux; `make build` on
# another OS cross-compiles for linux/$(GOARCH) by default.

BINARY   ?= index-watcher
OUT      ?= bin/$(BINARY)
PKG      := github.com/daropotter/index-watcher
VERSION  ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
GOOS     ?= linux
GOARCH   ?= $(shell go env GOARCH)
LDFLAGS  := -s -w -X $(PKG)/internal/cli.Version=$(VERSION)

GO_IMAGE ?= golang:1.26-bookworm
DOCKER_RUN = docker run --rm --privileged \
	-v "$(CURDIR)":/src \
	-v "$(shell go env GOMODCACHE)":/go/pkg/mod \
	-v iw-gocache:/root/.cache/go-build \
	-w /src $(GO_IMAGE)

.PHONY: all build test test-linux e2e vet fmt fmt-check clean

all: vet test build

## build: static binary in bin/ (CGO_ENABLED=0, trimmed paths, version from git describe)
build:
	CGO_ENABLED=0 GOOS=$(GOOS) GOARCH=$(GOARCH) go build -trimpath -ldflags '$(LDFLAGS)' -o $(OUT) ./cmd/index-watcher

## test: unit tests on the host (Linux-only tests skip or are excluded elsewhere)
test:
	go test -race -count=1 ./...

## test-linux: all unit tests in a privileged Linux container (as root)
test-linux:
	$(DOCKER_RUN) go test -race -count=1 ./...

## e2e: end-to-end suite in a privileged Linux container
e2e:
	./test/e2e/run.sh

## vet: go vet for the host and for Linux (incl. the e2e suite)
vet:
	go vet ./...
	GOOS=linux go vet ./...
	GOOS=linux go vet -tags e2e ./test/e2e/

## fmt: format all Go files
fmt:
	gofmt -s -w $$(find . -name '*.go' -not -path './vendor/*')

## fmt-check: fail if any file needs formatting
fmt-check:
	@out=$$(gofmt -s -l $$(find . -name '*.go' -not -path './vendor/*')); \
	if [ -n "$$out" ]; then echo "needs gofmt:"; echo "$$out"; exit 1; fi

clean:
	rm -rf bin dist
