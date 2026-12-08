BIN_DIR := bin
EXT ?=
VERSION ?= 0.1.0
COMMIT := $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
BUILD_DATE := $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -s -w \
  -X github.com/dinoallo/sagax/internal/version.Version=$(VERSION) \
  -X github.com/dinoallo/sagax/internal/version.Commit=$(COMMIT) \
  -X github.com/dinoallo/sagax/internal/version.BuildDate=$(BUILD_DATE)
GOFLAGS := -mod=mod -buildvcs=false
HELM ?= helm

.PHONY: all build build-cli test vet clean certs docker-build docker-push helm-lint helm-template

all: build

build:
	mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 GOFLAGS="$(GOFLAGS)" go build -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/sagaxd ./cmd/sagaxd
	CGO_ENABLED=0 GOFLAGS="$(GOFLAGS)" go build -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/sagax-agent ./cmd/sagax-agent
	CGO_ENABLED=0 GOFLAGS="$(GOFLAGS)" go build -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/sagax ./cmd/sagax

build-cli:
	mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 GOFLAGS="$(GOFLAGS)" go build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/sagax$(EXT) ./cmd/sagax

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

helm-lint:
	$(HELM) lint deploy/helm/sagax-broker \
	  --set tls.ca=dummy --set tls.cert=dummy --set tls.key=dummy
	$(HELM) lint deploy/helm/sagax-agent \
	  --set broker.url=https://broker.example.com:8443 \
	  --set cluster.name=a --set cluster.uid=uid-a \
	  --set cluster.apiServer=https://192.0.2.10:6443 \
	  --set tls.ca=dummy --set tls.cert=dummy --set tls.key=dummy
	$(HELM) lint deploy/helm/sagax-agent \
	  --set credentials.mode=file --set credentials.kubeconfig=dummy \
	  --set broker.url=https://broker.example.com:8443 \
	  --set cluster.name=a --set cluster.uid=uid-a \
	  --set tls.ca=dummy --set tls.cert=dummy --set tls.key=dummy

helm-template:
	$(HELM) template sagax-broker deploy/helm/sagax-broker \
	  --set tls.ca=dummy --set tls.cert=dummy --set tls.key=dummy \
	  --set persistence.enabled=true \
	  --set service.type=NodePort --set service.nodePort=30443 > /dev/null
	$(HELM) template sagax-agent deploy/helm/sagax-agent \
	  --set broker.url=https://broker.example.com:8443 \
	  --set cluster.name=a --set cluster.uid=uid-a \
	  --set cluster.apiServer=https://192.0.2.10:6443 \
	  --set tls.ca=dummy --set tls.cert=dummy --set tls.key=dummy > /dev/null
	$(HELM) template sagax-agent deploy/helm/sagax-agent \
	  --set credentials.mode=file --set credentials.kubeconfig=dummy \
	  --set broker.url=https://broker.example.com:8443 \
	  --set cluster.name=a --set cluster.uid=uid-a \
	  --set tls.ca=dummy --set tls.cert=dummy --set tls.key=dummy > /dev/null
