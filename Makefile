SHELL       := bash
.SHELLFLAGS := -eu -o pipefail -c

CLUSTER    ?= kachabazar
IMAGE_REPO ?= kachabazar
ifeq ($(origin TAG),undefined)
TAG := $(shell t=$$(git describe --always --dirty 2>/dev/null || echo dev); [ "$${t%-dirty}" = "$$t" ] || t=$$t-$$(git diff HEAD | shasum | cut -c1-8); echo $$t)
endif
IMAGE := $(IMAGE_REPO):$(TAG)

TIMEOUT      ?= 10m
APP_DIR      ?= deploy/app
LOGGING_DIR  ?= deploy/logging
N            ?= 10000
RPS          ?=
GROUP        ?= openobserve-sink

KIND_VERSION        := v0.33.0
KUBECONFORM_VERSION := v0.8.0
BIN                 := $(CURDIR)/bin
KIND                := $(BIN)/kind-$(KIND_VERSION)
KUBECONFORM         := $(BIN)/kubeconform-$(KUBECONFORM_VERSION)
LOADED_TAG_FILE     := $(BIN)/.loaded-tag-$(CLUSTER)

KUBE_CONTEXT ?= kind-$(CLUSTER)
KUBECTL      ?= kubectl --context $(KUBE_CONTEXT)
LOGGING_IMAGES = kubectl kustomize $(LOGGING_DIR) | sed -n 's/^[- ]*image: //p'
SETUP_JOBS    := -l app.kubernetes.io/component=setup-job

go-install = GOBIN=$(BIN) go install $(1)@$(2) && mv $(BIN)/$(notdir $(1)) $@

.DEFAULT_GOAL := help
.PHONY: help up cluster build load deploy-logging deploy-app reload ui chaos logs lag status test e2e lint down clean purge

##@ Lifecycle

help: ## Show this help
	@awk 'BEGIN {FS = ":.*## "} /^##@/ {printf "\n%s\n", substr($$0, 5)} \
		/^[a-z0-9-]+:.*## / {printf "  %-15s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

up: cluster build load deploy-logging deploy-app ## Everything, in order: cluster, image, logging stack, app
	@echo; echo "Ready. Run 'make ui' and open http://localhost:5080"

cluster: $(KIND) ## Create the kind cluster (1 control-plane + 2 workers); no-op if it exists
	@if $(KIND) get clusters 2>/dev/null | grep -qx '$(CLUSTER)'; then \
		echo "kind cluster '$(CLUSTER)' already exists"; \
	else \
		$(KIND) create cluster --name $(CLUSTER) --config deploy/kind-config.yaml; \
	fi

build: ## Build the app image, tagged with the git commit (and :dev)
	docker build -t $(IMAGE) -t $(IMAGE_REPO):dev .

load: $(KIND) ## Load the app image into the kind nodes
	$(KIND) load docker-image $(IMAGE) $(IMAGE_REPO):dev --name $(CLUSTER)
	@mkdir -p $(BIN) && echo '$(TAG)' > $(LOADED_TAG_FILE)

# Jobs are immutable, so the (idempotent) setup Jobs are deleted and run again on every deploy.
deploy-logging: ## Apply deploy/logging and wait: RustFS, OpenObserve, Kafka, Fluent Bit (LOGGING_DIR=... for an overlay)
	$(KUBECTL) -n logging delete job $(SETUP_JOBS) --ignore-not-found --cascade=foreground
	$(KUBECTL) apply -k $(LOGGING_DIR)
	$(KUBECTL) -n logging rollout status statefulset,daemonset --timeout=$(TIMEOUT)
	$(KUBECTL) -n logging wait job $(SETUP_JOBS) --for=condition=Complete --timeout=$(TIMEOUT)

deploy-app: ## Apply deploy/app with the loaded image and wait: the four services (APP_DIR=... for an overlay)
	tag=$$(cat $(LOADED_TAG_FILE) 2>/dev/null || echo dev); \
	$(KUBECTL) kustomize $(APP_DIR) \
		| sed "s|image: kachabazar:dev$$|image: $(IMAGE_REPO):$$tag|" \
		| $(KUBECTL) apply -f -
	$(KUBECTL) -n kachabazar rollout status deployment --timeout=$(TIMEOUT)

reload: build load deploy-app ## Rebuild the image and roll the app onto it

down: $(KIND) ## Delete the kind cluster (keeps images)
	$(KIND) delete cluster --name $(CLUSTER)
	@rm -f $(LOADED_TAG_FILE)

clean: down ## Remove everything this project created: port-forwards, cluster + volumes, app images
	-pkill -f 'kubectl --context $(KUBE_CONTEXT) .*port-forward'
	@docker image ls --format '{{.Repository}}:{{.Tag}}' $(IMAGE_REPO) | xargs -r docker image rm

purge: clean ## clean + the third-party images this lab uses + unused Docker build cache (shared)
	@{ $(LOGGING_IMAGES); \
	   awk '/image: &node/ {print $$3}' deploy/kind-config.yaml | sed 's/:[^@]*@/@/'; \
	   awk '$$1 == "FROM" {for (i = 2; i <= NF; i++) if ($$i !~ /^--/) {print $$i; break}}' Dockerfile; \
	 } | sort -u | while read -r img; do \
		if docker image rm "$$img" >/dev/null 2>&1; then echo "removed     $$img"; \
		else echo "not present $$img"; fi; \
	done
	@echo "Pruning unused Docker build cache (shared with other projects; it is only a cache)"
	docker builder prune -f
	rm -rf $(KIND) $(KUBECONFORM) $(BIN)/schemas

##@ Use

ui: ## Port-forward OpenObserve (:5080) and the RustFS console (:9001); Ctrl-C to stop
	@echo "OpenObserve:    http://localhost:5080  (credentials: deploy/logging/secrets.yaml)"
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

lag: ## Kafka consumer-group lag (GROUP=openobserve-sink)
	$(KUBECTL) -n logging exec kafka-0 -- env KAFKA_HEAP_OPTS=-Xmx128m \
		/opt/kafka/bin/kafka-consumer-groups.sh --bootstrap-server localhost:9092 \
		--describe --group $(GROUP)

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
	E2E_KUBE_CONTEXT=$(KUBE_CONTEXT) \
	E2E_PROBE_IMAGE=$$($(LOGGING_IMAGES) | grep -m1 /curl:) \
		go test -tags e2e -count=1 -v -timeout 20m ./e2e

lint: $(KUBECONFORM) ## Build every kustomization and validate the manifests with kubeconform
	@mkdir -p $(BIN)/schemas; \
	for k in $$(find deploy -name kustomization.yaml | sort); do d=$${k%/*}; \
		printf '%-32s ' "$$d"; kubectl kustomize $$d | $(KUBECONFORM) -cache $(BIN)/schemas -strict -summary -; \
	done

$(KIND):
	$(call go-install,sigs.k8s.io/kind,$(KIND_VERSION))

$(KUBECONFORM):
	$(call go-install,github.com/yannh/kubeconform/cmd/kubeconform,$(KUBECONFORM_VERSION))
