.PHONY: all build test race lint fmt vet check fuzz-short crash-test bench bench-ycsb compat hooks release-build clean
GO ?= go
CRASH_ITERATIONS ?= 1
PKG := github.com/Olyssara/IcoriaDB
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo 0.0.0-dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
LDFLAGS := -s -w -X $(PKG)/internal/version.Version=$(VERSION) -X $(PKG)/internal/version.Commit=$(COMMIT)

all: check build

build:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o bin/icoriadb ./cmd/icoriadb

test:
	$(GO) test ./... -count=1

race:
	$(GO) test ./... -race -count=1

fmt:
	gofmt -s -w .

vet:
	$(GO) vet ./...

lint:
	@test -z "$$(gofmt -s -l .)" || (echo "gofmt diperlukan: make fmt" && exit 1)
	@command -v golangci-lint >/dev/null && golangci-lint run || echo "golangci-lint tidak terpasang (dilewati lokal, wajib di CI)"

# Gerbang lokal sebelum push (lihat docs/GIT_WORKFLOW.md)
check: lint vet race fuzz-short

fuzz-short:
	@./scripts/fuzz-short.sh 30s

crash-test:
	$(GO) test ./internal/engine -run '^TestCrashSIGKILL_acknowledgedCommitsSurvive$$' -count=$(CRASH_ITERATIONS) -timeout=30m

bench:
	$(GO) test ./... -run '^$$' -bench . -benchmem

bench-ycsb:
	$(GO) test ./bench -run '^$$' -bench '^BenchmarkYCSB_' -benchtime=1000x -count=3 -benchmem

compat:
	@echo "TODO(Fase 5/6): uji kompatibilitas driver (tests/compat)"

hooks:
	git config core.hooksPath .githooks
	chmod +x .githooks/* scripts/*.sh
	@echo "git hooks aktif"

release-build:
	mkdir -p dist
	for t in linux/amd64 linux/arm64 darwin/arm64 darwin/amd64 windows/amd64; do \
	  os=$${t%/*}; arch=$${t#*/}; ext=""; [ $$os = windows ] && ext=".exe"; \
	  GOOS=$$os GOARCH=$$arch CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" \
	    -o dist/icoriadb_$(VERSION)_$${os}_$${arch}$$ext ./cmd/icoriadb || exit 1; \
	done

clean:
	rm -rf bin dist
