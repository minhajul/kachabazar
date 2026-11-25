# kachabazar logging lab. `make` (or `make help`) lists the targets.

SHELL       := bash
.SHELLFLAGS := -eu -o pipefail -c
MAKEFLAGS   += --no-print-directory

CLUSTER ?= kachabazar
IMAGE   ?= kachabazar:dev
TIMEOUT ?= 300s
N       ?= 10000# lines per chaos burst
RPS     ?=# optional chaos rate limit (lines/s); empty = as fast as possible
# Use an installed kind if present, otherwise run the pinned version via `go run`.
KIND    ?= $(or $(shell command -v kind 2>/dev/null),go run sigs.k8s.io/kind@v0.33.0)
# Always target the lab cluster, never whatever context happens to be current.
KUBECTL ?= kubectl --context kind-$(CLUSTER)
KUBECONFORM ?= go run github.com/yannh/kubeconform/cmd/kubeconform@v0.8.0

# rollout-status <namespace> <kind>: wait for every resource of that kind in the namespace.
rollout-status = $(KUBECTL) -n $(1) get $(2) -o name | \
	xargs -r -n1 $(KUBECTL) -n $(1) rollout status --timeout=$(TIMEOUT)

.DEFAULT_GOAL := help
.PHONY: help up cluster build load deploy-logging deploy-app reload ui chaos logs lag status test lint down clean purge

##@ Lifecycle

help: ## Show this help
	@awk 'BEGIN {FS = ":.*## "} /^##@/ {printf "\n%s\n", substr($$0, 5)} \
		/^[a-z-]+:.*## / {printf "  %-15s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

up: cluster build load deploy-logging deploy-app ## Everything, in order: cluster, image, logging stack, app
	@echo; echo "Ready. Run 'make ui' and open http://localhost:5080"

cluster: ## Create the kind cluster (1 control-plane + 2 workers); no-op if it exists
	@if $(KIND) get clusters 2>/dev/null | grep -qx '$(CLUSTER)'; then \
		echo "kind cluster '$(CLUSTER)' already exists"; \
	else \
		$(KIND) create cluster --name $(CLUSTER) --config deploy/kind-config.yaml; \
	fi

build: ## Build the app image
	docker build -t $(IMAGE) .

load: ## Load the app image into the kind nodes
	$(KIND) load docker-image $(IMAGE) --name $(CLUSTER)

deploy-logging: ## Deploy RustFS, OpenObserve, Kafka and Fluent Bit (namespace logging)
	$(KUBECTL) apply -k deploy/logging
	$(KUBECTL) -n logging wait --for=condition=complete --timeout=$(TIMEOUT) \
		job/rustfs-create-bucket job/kafka-create-topics
	$(call rollout-status,logging,statefulset)
	$(call rollout-status,logging,daemonset)
	$(call rollout-status,logging,deployment)

deploy-app: ## Deploy the four services (namespace kachabazar); also applies ConfigMap edits
	$(KUBECTL) apply -k deploy/app
	$(call rollout-status,kachabazar,deployment)

reload: build load ## Rebuild the image and restart the app pods on it
	$(KUBECTL) -n kachabazar rollout restart deployment
	$(call rollout-status,kachabazar,deployment)

down: ## Delete the kind cluster (keeps images)
	$(KIND) delete cluster --name $(CLUSTER)

clean: ## Remove everything this project created: port-forwards, cluster + volumes, app image
	-pkill -f 'kubectl --context kind-$(CLUSTER) .*port-forward'
	$(KIND) delete cluster --name $(CLUSTER)
	-docker image rm $(IMAGE)

purge: clean ## clean + the third-party images this lab uses + unused Docker build cache (shared)
	@{ kubectl kustomize deploy/logging | awk '$$1 == "image:" {print $$2}'; \
	   awk '/image: &node/ {print $$3}' deploy/kind-config.yaml | sed 's/:[^@]*@/@/'; \
	   awk '$$1 == "FROM" {for (i = 2; i <= NF; i++) if ($$i !~ /^--/) {print $$i; break}}' Dockerfile; \
	 } | sort -u | while read -r img; do \
		if docker image rm "$$img" >/dev/null 2>&1; then echo "removed     $$img"; \
		else echo "not present $$img"; fi; \
	done
	@echo "Pruning unused Docker build cache (shared with other projects; it is only a cache)"
	docker builder prune -f

##@ Use

ui: ## Port-forward OpenObserve (:5080) and the RustFS console (:9001); Ctrl-C to stop
	@echo "OpenObserve:    http://localhost:5080  (credentials: deploy/logging/secrets.example.yaml)"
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
	go test -race ./...

lint: ## Render both kustomizations and validate them with kubeconform
	@for d in deploy/app deploy/logging; do \
		printf '%-16s ' "$$d"; kubectl kustomize $$d | $(KUBECONFORM) -strict -summary -; \
	done
