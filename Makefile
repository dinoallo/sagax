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
BROKER_RENDER := /tmp/sagax-helm-test-broker.yaml
AGENT_RENDER := /tmp/sagax-helm-test-agent.yaml

.PHONY: all build build-cli test vet clean certs docker-build docker-push helm-lint helm-template helm-test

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
	$(HELM) lint deploy/helm/sagax-broker \
	  --set insecure.enabled=true --set insecure.allowNonLoopback=true
	$(HELM) lint deploy/helm/sagax-broker \
	  --set tls.ca=dummy --set tls.caKey=dummy --set tls.cert=dummy --set tls.key=dummy \
	  --set enrollment.enabled=true --set enrollment.kubernetes.enabled=true \
	  --set enrollment.tokenSecret=enroll-tokens
	$(HELM) lint deploy/helm/sagax-agent \
	  --set broker.insecure=true --set broker.url=http://broker.example.com:8443 \
	  --set cluster.name=a --set cluster.uid=uid-a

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
	$(HELM) template sagax-broker deploy/helm/sagax-broker \
	  --set insecure.enabled=true --set insecure.allowNonLoopback=true > /dev/null
	$(HELM) template sagax-agent deploy/helm/sagax-agent \
	  --set broker.insecure=true --set broker.url=http://broker.example.com:8443 \
	  --set cluster.name=a --set cluster.uid=uid-a \
	  --set cluster.apiServer=https://192.0.2.10:6443 > /dev/null

helm-test:
	$(HELM) template sagax-broker deploy/helm/sagax-broker \
	  --set tls.ca=dummy --set tls.cert=dummy --set tls.key=dummy \
	  --set persistence.enabled=true \
	  --set nodeSelector.disktype=ssd \
	  --set 'tolerations[0].key=node-role.kubernetes.io/control-plane' \
	  --set 'tolerations[0].operator=Exists' \
	  --set 'tolerations[0].effect=NoSchedule' \
	  --set 'affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution.nodeSelectorTerms[0].matchExpressions[0].key=kubernetes.io/os' \
	  --set 'affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution.nodeSelectorTerms[0].matchExpressions[0].operator=In' \
	  --set 'affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution.nodeSelectorTerms[0].matchExpressions[0].values[0]=linux' \
	  > $(BROKER_RENDER)
	@grep -q 'nodeSelector:' $(BROKER_RENDER)
	@grep -q 'tolerations:' $(BROKER_RENDER)
	@grep -q 'affinity:' $(BROKER_RENDER)
	@grep -q 'fsGroupChangePolicy: OnRootMismatch' $(BROKER_RENDER)
	$(HELM) template sagax-agent deploy/helm/sagax-agent \
	  --set broker.url=https://broker.example.com:8443 \
	  --set cluster.name=a --set cluster.uid=uid-a \
	  --set cluster.apiServer=https://192.0.2.10:6443 \
	  --set tls.ca=dummy --set tls.cert=dummy --set tls.key=dummy \
	  --set nodeSelector.disktype=ssd \
	  --set 'tolerations[0].key=node-role.kubernetes.io/control-plane' \
	  --set 'tolerations[0].operator=Exists' \
	  --set 'tolerations[0].effect=NoSchedule' \
	  --set 'affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution.nodeSelectorTerms[0].matchExpressions[0].key=kubernetes.io/os' \
	  --set 'affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution.nodeSelectorTerms[0].matchExpressions[0].operator=In' \
	  --set 'affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution.nodeSelectorTerms[0].matchExpressions[0].values[0]=linux' \
	  > $(AGENT_RENDER)
	@grep -q 'nodeSelector:' $(AGENT_RENDER)
	@grep -q 'tolerations:' $(AGENT_RENDER)
	@grep -q 'affinity:' $(AGENT_RENDER)
	@grep -q 'automountServiceAccountToken: true' $(AGENT_RENDER)
	@grep -q 'KUBECONFIG_RESEND_INTERVAL' $(AGENT_RENDER)
	$(HELM) template sagax-agent deploy/helm/sagax-agent \
	  --set broker.url=https://broker.example.com:8443 \
	  --set cluster.name=a --set cluster.uid=uid-a \
	  --set credentials.mode=file --set credentials.kubeconfig=dummy \
	  --set tls.ca=dummy --set tls.cert=dummy --set tls.key=dummy \
	  > $(AGENT_RENDER)
	@grep -q 'automountServiceAccountToken: false' $(AGENT_RENDER)
	@! $(HELM) template sagax-agent deploy/helm/sagax-agent \
	  --set broker.url=https://broker.example.com:8443 \
	  --set cluster.name=a --set cluster.uid=uid-a \
	  --set credentials.mode=file --set credentials.kubeconfig=dummy \
	  --set credentials.kubeconfigExistingSecret=existing \
	  --set tls.ca=dummy --set tls.cert=dummy --set tls.key=dummy > /dev/null 2>&1
	@! $(HELM) template sagax-agent deploy/helm/sagax-agent \
	  --set broker.url=https://broker.example.com:8443 \
	  --set cluster.name=a --set cluster.uid=uid-a \
	  --set credentials.mode=file \
	  --set credentials.kubeconfig='server: https://kubernetes.default.svc' \
	  --set tls.ca=dummy --set tls.cert=dummy --set tls.key=dummy > /dev/null 2>&1
	$(HELM) template sagax-broker deploy/helm/sagax-broker \
	  --set insecure.enabled=true --set insecure.allowNonLoopback=true \
	  > $(BROKER_RENDER)
	@grep -q -- '--insecure-allow-non-loopback' $(BROKER_RENDER)
	@grep -q 'targetPort: http' $(BROKER_RENDER)
	@! grep -q 'tls.key' $(BROKER_RENDER)
	@! grep -q '^kind: Secret' $(BROKER_RENDER)
	$(HELM) template sagax-agent deploy/helm/sagax-agent \
	  --set broker.insecure=true --set broker.url=http://broker.example.com:8443 \
	  --set cluster.name=a --set cluster.uid=uid-a \
	  --set cluster.apiServer=https://192.0.2.10:6443 \
	  > $(AGENT_RENDER)
	@grep -q 'name: INSECURE' $(AGENT_RENDER)
	@! grep -q 'CERT_FILE' $(AGENT_RENDER)
	@! grep -q '/etc/sagax/tls' $(AGENT_RENDER)
	@! grep -q 'volumes:' $(AGENT_RENDER)
	@! $(HELM) template sagax-broker deploy/helm/sagax-broker --set insecure.enabled=true > /dev/null 2>&1
	@! $(HELM) template sagax-broker deploy/helm/sagax-broker \
	  --set insecure.allowNonLoopback=true \
	  --set tls.ca=dummy --set tls.cert=dummy --set tls.key=dummy > /dev/null 2>&1
	@printf '%s' '{"rules":[{"subjects":["alice"],"targets":["*"],"principals":["root"]}]}' > /tmp/sagax-ssh-policy.json
	$(HELM) template sagax-broker deploy/helm/sagax-broker \
	  --set tls.ca=dummy --set tls.cert=dummy --set tls.key=dummy \
	  --set ssh.enabled=true --set ssh.userCA=dummy \
	  --set-file ssh.policy=/tmp/sagax-ssh-policy.json \
	  > $(BROKER_RENDER)
	@grep -q -- '--ssh' $(BROKER_RENDER)
	@grep -q 'user_ca' $(BROKER_RENDER)
	@grep -q 'kind: Secret' $(BROKER_RENDER)
	@grep -q 'kind: ConfigMap' $(BROKER_RENDER)
	@! $(HELM) template sagax-broker deploy/helm/sagax-broker \
	  --set tls.ca=dummy --set tls.cert=dummy --set tls.key=dummy \
	  --set ssh.enabled=true > /dev/null 2>&1
	$(HELM) template sagax-agent deploy/helm/sagax-agent \
	  --set broker.url=https://broker.example.com:8443 \
	  --set cluster.name=a --set cluster.uid=uid-a \
	  --set cluster.apiServer=https://192.0.2.10:6443 \
	  --set tls.ca=dummy --set tls.cert=dummy --set tls.key=dummy \
	  --set ssh.enabled=true > $(AGENT_RENDER)
	@grep -q 'kind: DaemonSet' $(AGENT_RENDER)
	@grep -q -- '--ssh-only' $(AGENT_RENDER)
	@grep -q 'ssh_host_ed25519_key.pub' $(AGENT_RENDER)
	@grep -q 'mountPath: /etc/sagax/ssh/host_key.pub' $(AGENT_RENDER)
	@! $(HELM) template sagax-agent deploy/helm/sagax-agent \
	  --set broker.url=http://broker.example.com:8443 \
	  --set cluster.name=a --set cluster.uid=uid-a \
	  --set tls.ca=dummy --set tls.cert=dummy --set tls.key=dummy > /dev/null 2>&1
	$(HELM) template sagax-broker deploy/helm/sagax-broker \
	  --set tls.ca=dummy --set tls.caKey=dummy --set tls.cert=dummy --set tls.key=dummy \
	  --set enrollment.enabled=true --set enrollment.kubernetes.enabled=true \
	  --set 'enrollment.kubernetes.issuerGroups[0]=team-leads' \
	  --set enrollment.tokenSecret=enroll-tokens \
	  --set persistence.enabled=true > $(BROKER_RENDER)
	@grep -q -- '--enroll' $(BROKER_RENDER)
	@grep -q -- '--ca-key' $(BROKER_RENDER)
	@grep -q -- '--enroll-kubernetes' $(BROKER_RENDER)
	@grep -q -- '--enroll-token-file' $(BROKER_RENDER)
	@grep -q -- '--enroll-state-file' $(BROKER_RENDER)
	@grep -q 'kind: ClusterRole' $(BROKER_RENDER)
	@grep -q 'tokenreviews' $(BROKER_RENDER)
	@grep -q 'serviceaccounts/token' $(BROKER_RENDER)
	@grep -q 'team-leads' $(BROKER_RENDER)
	@grep -q 'kind: RoleBinding' $(BROKER_RENDER)
	@grep -q 'automountServiceAccountToken: true' $(BROKER_RENDER)
	@grep -q 'name: enroll' $(BROKER_RENDER)
	@! $(HELM) template sagax-broker deploy/helm/sagax-broker \
	  --set tls.ca=dummy --set tls.cert=dummy --set tls.key=dummy \
	  --set enrollment.enabled=true > /dev/null 2>&1
	@! $(HELM) template sagax-broker deploy/helm/sagax-broker \
	  --set tls.ca=dummy --set tls.caKey=dummy --set tls.cert=dummy --set tls.key=dummy \
	  --set enrollment.enabled=true > /dev/null 2>&1
	@echo "helm-test: PASS"
