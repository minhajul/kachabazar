# kachabazar logging lab
#   make up      -> kind cluster + image + logging stack + app
#   make ui      -> OpenObserve on :5080, RustFS console on :9001
#   make chaos   -> burst of N log lines from the gateway (N=10000)

CLUSTER ?= kachabazar
IMAGE   ?= kachabazar:dev
N       ?= 10000
# Use an installed kind if present, otherwise run the pinned version via `go run`.
KIND    ?= $(shell command -v kind 2>/dev/null || echo go run sigs.k8s.io/kind@v0.33.0)
# Always target the lab cluster, never whatever context happens to be current.
KUBECTL ?= kubectl --context kind-$(CLUSTER)
TIMEOUT ?= 300s

.DEFAULT_GOAL := help
.PHONY: help cluster build load deploy-logging deploy-app up ui chaos logs lag down test

help: ## Show targets
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-15s %s\n", $$1, $$2}'

cluster: ## Create the kind cluster (1 control-plane + 2 workers)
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
	$(KUBECTL) -n logging wait --for=condition=complete job/rustfs-create-bucket job/kafka-create-topics --timeout=$(TIMEOUT)
	@for r in statefulset/rustfs statefulset/kafka statefulset/openobserve daemonset/fluent-bit deployment/fluent-bit-consumer; do \
		$(KUBECTL) -n logging rollout status $$r --timeout=$(TIMEOUT) || exit 1; \
	done

deploy-app: ## Deploy the four kachabazar services (namespace kachabazar)
	$(KUBECTL) apply -k deploy/app
	@for d in gateway orders inventory payments; do \
		$(KUBECTL) -n kachabazar rollout status deployment/$$d --timeout=$(TIMEOUT) || exit 1; \
	done

up: cluster build load deploy-logging deploy-app ## Everything, in order
	@echo; echo "Ready. Run 'make ui' and open http://localhost:5080"

ui: ## Port-forward OpenObserve (:5080) and the RustFS console (:9001); Ctrl-C to stop
	@echo "OpenObserve:    http://localhost:5080  (user/password: deploy/logging/secrets.example.yaml)"
	@echo "RustFS console: http://localhost:9001  (access/secret key: same file)"
	@trap 'kill 0' INT TERM EXIT; \
	$(KUBECTL) -n logging port-forward svc/openobserve 5080:5080 & \
	$(KUBECTL) -n logging port-forward svc/rustfs 9001:9001 & \
	wait

chaos: ## POST /chaos?n=$(N) to the gateway through a temporary port-forward
	@set -e; \
	$(KUBECTL) -n kachabazar port-forward svc/gateway 18080:8080 >/dev/null 2>&1 & pf=$$!; \
	trap "kill $$pf 2>/dev/null" EXIT; \
	for i in $$(seq 1 30); do curl -fs localhost:18080/healthz >/dev/null 2>&1 && break; sleep 0.5; done; \
	curl -fsS -X POST "localhost:18080/chaos?n=$(N)"; echo

logs: ## Tail app logs from all pods
	$(KUBECTL) -n kachabazar logs -f --prefix --tail=20 --max-log-requests=10 \
		-l app.kubernetes.io/name=kachabazar

lag: ## Show Kafka consumer-group lag for openobserve-sink
	$(KUBECTL) -n logging exec kafka-0 -- env KAFKA_HEAP_OPTS=-Xmx128m /opt/kafka/bin/kafka-consumer-groups.sh \
		--bootstrap-server localhost:9092 --describe --group openobserve-sink

down: ## Delete the kind cluster
	$(KIND) delete cluster --name $(CLUSTER)

test: ## gofmt check, go vet, unit tests
	@test -z "$$(gofmt -l .)" || { echo "gofmt needed:"; gofmt -l .; exit 1; }
	go vet ./...
	go test -race ./...
