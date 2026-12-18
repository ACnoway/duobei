VERSION ?= 0.1.0-dev
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo dev)
BUILD_TIME ?= $(shell date -u +"%Y-%m-%dT%H:%M:%SZ" 2>/dev/null || echo unknown)
LDFLAGS := -s -w -X github.com/ACnoway/duobei/internal/version.Version=$(VERSION) \
           -X github.com/ACnoway/duobei/internal/version.Commit=$(COMMIT) \
           -X github.com/ACnoway/duobei/internal/version.BuildTime=$(BUILD_TIME)

.PHONY: all build web backend test check-docs clean

all: build

build: web
	$(MAKE) backend

web:
	cd web && npm ci && npm run build

backend:
	go build -ldflags "$(LDFLAGS)" -o bin/duobei ./cmd/duobei

test:
	go test -v ./...

check-docs:
	python3 docs/reference/check.py

clean:
	rm -rf bin/ web/dist/*
