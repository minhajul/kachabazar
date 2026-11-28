SHELL       := bash
.SHELLFLAGS := -eu -o pipefail -c
MAKEFLAGS   += --no-print-directory

CLUSTER ?= kachabazar
IMAGE_REPO ?= kachabazar
ifeq ($(origin TAG),undefined)
TAG := $(shell git describe --always --dirty 2>/dev/null || echo dev)
endif
IMAGE := $(IMAGE_REPO):$(TAG)
BIN   := $(CURDIR)/bin
LOADED_TAG_FILE := $(BIN)/.loaded-tag
TIMEOUT ?= 10m
APP_ARGS     ?=
LOGGING_ARGS ?=
N       ?= 10000
RPS     ?=
KIND_VERSION        := v0.33.0
KUBECONFORM_VERSION := v0.8.0
KIND_BIN    := $(BIN)/kind-$(KIND_VERSION)
KUBECONFORM := $(BIN)/kubeconform-$(KUBECONFORM_VERSION)
KIND    ?= $(or $(shell command -v kind 2>/dev/null),$(KIND_BIN))
KIND_DEP := $(filter $(BIN)/%,$(KIND))
KUBECTL ?= kubectl --context kind-$(CLUSTER)
HELM    ?= helm --kube-context kind-$(CLUSTER)
HELM_UPGRADE = $(HELM) upgrade --install --create-namespace --reset-values --wait --wait-for-jobs --timeout $(TIMEOUT)

rollout-status = $(KUBECTL) -n $(1) get $(2) -o name | \
	xargs -r -n1 $(KUBECTL) -n $(1) rollout status --timeout=$(TIMEOUT)

.DEFAULT_GOAL := help
.PHONY: help up cluster build load deploy-logging deploy-app reload ui chaos logs lag status test e2e lint down clean purge

##@ Lifecycle

help: ## Show this help
	@awk 'BEGIN {FS = ":.*## "} /^##@/ {printf "\n%s\n", substr($$0, 5)} \
		/^[a-z0-9-]+:.*## / {printf "  %-15s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

up: cluster build load deploy-logging deploy-app ## Everything, in order: cluster, image, logging stack, app
	@echo; echo "Ready. Run 'make ui' and open http://localhost:5080"

cluster: $(KIND_DEP) ## Create the kind cluster (1 control-plane + 2 workers); no-op if it exists
	@if $(KIND) get clusters 2>/dev/null | grep -qx '$(CLUSTER)'; then \
		echo "kind cluster '$(CLUSTER)' already exists"; \
	else \
		$(KIND) create cluster --name $(CLUSTER) --config deploy/kind-config.yaml; \
	fi

build: ## Build the app image, tagged with the git commit (and :dev)
	docker build -t $(IMAGE) -t $(IMAGE_REPO):dev .

load: $(KIND_DEP) ## Load the app image into the kind nodes
	$(KIND) load docker-image $(IMAGE) $(IMAGE_REPO):dev --name $(CLUSTER)
	@mkdir -p $(BIN) && echo '$(TAG)' > $(LOADED_TAG_FILE)

deploy-logging: ## Install/upgrade the logging chart: RustFS, OpenObserve, Kafka, Fluent Bit (namespace logging)
	$(HELM_UPGRADE) logging charts/logging -n logging $(LOGGING_ARGS)

deploy-app: ## Install/upgrade the kachabazar chart: the four services (namespace kachabazar)
	$(HELM_UPGRADE) kachabazar charts/kachabazar -n kachabazar \
		--set-string image.tag=$$(cat $(LOADED_TAG_FILE) 2>/dev/null || echo dev) $(APP_ARGS)

reload: build load deploy-app ## Rebuild the image and roll the app onto it
	@case '$(TAG)' in *dirty*) $(KUBECTL) -n kachabazar rollout restart deployment && \
		$(call rollout-status,kachabazar,deployment);; esac

down: $(KIND_DEP) ## Delete the kind cluster (keeps images)
	$(KIND) delete cluster --name $(CLUSTER)
	@rm -f $(LOADED_TAG_FILE)

clean: down ## Remove everything this project created: port-forwards, cluster + volumes, app images
	-pkill -f 'kubectl --context kind-$(CLUSTER) .*port-forward'
	@docker image ls --format '{{.Repository}}:{{.Tag}}' $(IMAGE_REPO) | xargs -r docker image rm

purge: clean ## clean + the third-party images this lab uses + unused Docker build cache (shared)
	@{ helm template logging charts/logging -n logging | awk '$$1 == "image:" {gsub(/"/, "", $$2); print $$2}'; \
	   awk '/image: &node/ {print $$3}' deploy/kind-config.yaml | sed 's/:[^@]*@/@/'; \
	   awk '$$1 == "FROM" {for (i = 2; i <= NF; i++) if ($$i !~ /^--/) {print $$i; break}}' Dockerfile; \
	 } | sort -u | while read -r img; do \
		if docker image rm "$$img" >/dev/null 2>&1; then echo "removed     $$img"; \
		else echo "not present $$img"; fi; \
	done
	@echo "Pruning unused Docker build cache (shared with other projects; it is only a cache)"
	docker builder prune -f
	rm -f $(KIND_BIN) $(KUBECONFORM)

##@ Use

ui: ## Port-forward OpenObserve (:5080) and the RustFS console (:9001); Ctrl-C to stop
	@echo "OpenObserve:    http://localhost:5080  (credentials: charts/logging/values.yaml)"
	@echo "RustFS console: http://localhost:9001"
	@trap 'kill 0' INT TERM EXIT; \
	$(KUBECTL) -n logging port-forward svc/openobserve 5080:5080 & \
	$(KUBECTL) -n logging port-forward svc/rustfs 9001:9001 & \
	wait

chaos: ## Burst of N log lines from the gateway (N=10000, optional RPS=...)
	@$(KUBECTL) -n kachabazar port-forward svc/gateway 18080:8080 >/dev/null 2>&1 & pf=$$!; \
	trap "kill $$pf 2>/dev/null" EXIT; \
	for _ in $$(seq 1 30); do curl -fs localhost:18080/healthz >/dev/null && break; sleep 0.5; done; \
	curl -sS -X POST "localhost:18080/chaos?n=$(N)$(if $(RPS),&rps=$(RPS))"

logs: ## Tail logs from all app pods
	$(KUBECTL) -n kachabazar logs -f --prefix --tail=20 --max-log-requests=10 \
		-l app.kubernetes.io/name=kachabazar

lag: ## Kafka consumer-group lag for openobserve-sink
	$(KUBECTL) -n logging exec kafka-0 -- env KAFKA_HEAP_OPTS=-Xmx128m \
		/opt/kafka/bin/kafka-consumer-groups.sh --bootstrap-server localhost:9092 \
		--describe --group openobserve-sink

status: ## Pods in both namespaces
	$(KUBECTL) get pods -n logging -o wide
	@echo
	$(KUBECTL) get pods -n kachabazar -o wide

##@ Checks

test: ## gofmt check, go vet, unit tests (race detector)
	@test -z "$$(gofmt -l .)" || { echo "gofmt needed:"; gofmt -l .; exit 1; }
	go vet ./...
	go vet -tags e2e ./e2e
	go test -race ./...

e2e: ## End-to-end checks on the running cluster: trace, stack traces, outage without loss, NetworkPolicies (~2-3 min)
	$(MAKE) deploy-app APP_ARGS='--set serviceEnv.payments.ERROR_RATE=0.5'
	@status=0; E2E_KUBE_CONTEXT=kind-$(CLUSTER) go test -tags e2e -count=1 -v -timeout 20m ./e2e || status=$$?; \
	$(MAKE) deploy-app >/dev/null; exit $$status

lint: $(KUBECONFORM) ## helm lint both charts and validate their rendered manifests with kubeconform
	@for c in kachabazar logging; do \
		helm lint --quiet charts/$$c; \
		printf '%-18s ' "charts/$$c"; helm template $$c charts/$$c -n $$c | $(KUBECONFORM) -strict -summary -; \
	done

$(KIND_BIN):
	GOBIN=$(BIN) go install sigs.k8s.io/kind@$(KIND_VERSION) && mv $(BIN)/kind $@

$(KUBECONFORM):
	GOBIN=$(BIN) go install github.com/yannh/kubeconform/cmd/kubeconform@$(KUBECONFORM_VERSION) && mv $(BIN)/kubeconform $@
