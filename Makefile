BIN_DIR := bin
VERSION := 0.1.0
COMMIT := $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
BUILD_DATE := $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -s -w \
  -X github.com/sagax/sagax/internal/version.Version=$(VERSION) \
  -X github.com/sagax/sagax/internal/version.Commit=$(COMMIT) \
  -X github.com/sagax/sagax/internal/version.BuildDate=$(BUILD_DATE)
GOFLAGS := -mod=mod -buildvcs=false

.PHONY: all build test vet clean certs docker-build docker-push

all: build

build:
	mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 GOFLAGS="$(GOFLAGS)" go build -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/sagaxd ./cmd/sagaxd
	CGO_ENABLED=0 GOFLAGS="$(GOFLAGS)" go build -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/sagax-agent ./cmd/sagax-agent
	CGO_ENABLED=0 GOFLAGS="$(GOFLAGS)" go build -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/sagax ./cmd/sagax

test:
	GOFLAGS="$(GOFLAGS)" go test ./... -count=1

vet:
	GOFLAGS="$(GOFLAGS)" go vet ./...

clean:
	rm -rf $(BIN_DIR) deploy/certs/out

certs:
	./deploy/certs/gen-certs.sh deploy/certs/out

docker-build:
	docker build -f deploy/docker/agent.Dockerfile -t $(IMAGE) .

docker-push:
	docker push $(IMAGE)
