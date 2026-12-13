.PHONY: test build build-linux build-release testnet-up testnet-down testnet-test

GO ?= go
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
TARGET_ARCH ?= $(shell uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')

test:
	$(GO) test -v -race ./...

build:
	CGO_ENABLED=0 $(GO) build -ldflags="-X main.version=$(VERSION)" -o bin/tarpn-threads ./cmd/tarpn-threads
	CGO_ENABLED=0 $(GO) build -o bin/rfsim ./cmd/rfsim

build-linux:
	mkdir -p dist
	CGO_ENABLED=0 GOOS=linux GOARCH=$(TARGET_ARCH) $(GO) build -trimpath -ldflags="-s -w -X main.version=$(VERSION)" -o dist/tarpn-threads-linux-$(TARGET_ARCH) ./cmd/tarpn-threads
	CGO_ENABLED=0 GOOS=linux GOARCH=$(TARGET_ARCH) $(GO) build -trimpath -ldflags="-s -w" -o dist/rfsim-linux-$(TARGET_ARCH) ./cmd/rfsim

build-release:
	bash deploy/build-release.sh "$(VERSION)"

testnet-up: build-linux
	cd docker-testnet && docker compose up -d --build

testnet-down:
	cd docker-testnet && docker compose down -v

testnet-test:
	python3 -u docker-testnet/run_tests.py
