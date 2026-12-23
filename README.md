# kachabazar: Kubernetes Log Pipeline

A small, low-dependency lab for experimenting with a Kubernetes log pipeline:

- **kachabazar** is a fake e-commerce app: one Go binary (standard library only), deployed as
  four services that produce JSON and plain-text lines, multi-line Go stack traces, 4xx/5xx
  errors, and a trace ID that follows each request across services.
- **The pipeline:** Fluent Bit DaemonSet → Kafka → Fluent Bit consumer → OpenObserve → RustFS.

Each half is a set of plain Kubernetes manifests, built with Kustomize, in its own namespace:
`deploy/app` (the four services) and `deploy/logging` (everything else).

```mermaid
flowchart LR
  subgraph app["namespace kachabazar (2 replicas each)"]
    GW[gateway] -->|POST /orders| OR[orders]
    OR -->|"POST /reserve, /release"| INV["inventory (plain-text logs)"]
    OR -->|POST /charge| PAY["payments (stack traces on stderr)"]
  end
  app -. "stdout / stderr" .-> FILES["/var/log/containers/*.log (each node)"]
  subgraph logging["namespace logging"]
    FB["Fluent Bit DaemonSet<br/>multiline, k8s metadata, disk buffer"]
    K[("Kafka, KRaft<br/>logs.raw: 6 partitions, 48h")]
    C["Fluent Bit consumer<br/>group openobserve-sink"]
    O2["OpenObserve<br/>single node, UI :5080"]
    S3[("RustFS<br/>bucket openobserve")]
    FB --> K --> C -->|"streams: kachabazar, kubernetes"| O2 -->|"S3, path-style"| S3
  end
  FILES --> FB
```

| Component | Version | Notes |
|---|---|---|
| App | `kachabazar:<git commit>` | built locally; distroless static image, ~7 MB |
| Kafka | `apache/kafka:4.4.0` | 1 node, KRaft combined mode |
| Collector / consumer | `fluent/fluent-bit:5.2.1` | YAML config |
| Search, UI, alerts | `public.ecr.aws/zinclabs/openobserve:v1.2.0` | local mode (SQLite metadata), data in S3 |
| Object storage | `rustfs/rustfs:1.0.6` | single node, single volume |
| Setup Jobs | `peakcom/s5cmd:v2.3.0`, `apache/kafka:4.4.0`, `curlimages/curl:8.23.0` | bucket, topic, OpenObserve alerts and dashboard |
| Cluster | kind v0.33.0, `kindest/node:v1.37.0` | 1 control-plane + 2 workers |

Requests total ~1.3 GiB and limits ~4 GiB, plus ~17 GiB of PVCs: it fits an 8 GB laptop; give
Docker Desktop or OrbStack at least 4 GB.

More detail lives in [docs/configuration.md](docs/configuration.md) (what to change where,
credentials, retention, how the manifests fit together) and
[docs/production.md](docs/production.md)
(known limitations, scaling beyond the lab).

## Quick start

You need Docker, `kubectl` (its built-in Kustomize builds the manifests), `make`, `curl` and Go
1.23+. Kubernetes supports `kubectl` within one minor version of the cluster (v1.37 here). The
Makefile installs the pinned kind and kubeconform into `bin/` on first use.

```sh
make up    # kind cluster → image → deploy logging → deploy app (~5 min first run)
make ui    # port-forwards; keep it running in its own terminal
```

| UI | URL | Login |
|---|---|---|
| OpenObserve | <http://localhost:5080> | `admin@kachabazar.local` / `Kachabazar-dev-123` |
| RustFS console | <http://localhost:9001> | `kachabazar-dev` / `kachabazar-dev-secret-CHANGE-ME` |

Those logins are public, dev-only defaults; see
[Credentials](docs/configuration.md#credentials) before running this anywhere else.

In OpenObserve, open **Logs** and pick stream **`kachabazar`**: each gateway pod generates
5 requests/s, so logs flow right away. The install also creates the **kachabazar overview**
dashboard and two alerts, whose events land in stream `alerts_fired`:
- **kachabazar-payments-error-rate:** payments' 5xx rate above 10% over 5 minutes
- **kachabazar-error-volume:** any service logging more than 400 ERROR lines in 5 minutes

Parquet files appear in RustFS's `openobserve` bucket after about 10 minutes. Logs are kept for
7 days ([Retention](docs/configuration.md#retention)).

Run `make` to list every target. The ones you'll use most:

| Target | Does |
|---|---|
| `make deploy-app` / `make deploy-logging` | `kubectl apply` one half and wait; `APP_DIR` / `LOGGING_DIR` pick another kustomization, e.g. `APP_DIR=deploy/overlays/payments-errors` |
| `make chaos N=50000 [RPS=5000]` | burst of N log lines from the gateway, tagged `burst_id` and `seq` (max 1,000,000; 2 bursts per pod at once) |
| `make logs` / `status` / `lag` | tail app logs / list pods / Kafka consumer lag (`GROUP=` for another group) |
| `make reload` | rebuild the image and roll the app onto it |
| `make test` / `lint` / `e2e` | Go checks and unit tests / build every kustomization and validate it with kubeconform / end-to-end tests on the running cluster (~2–3 min) |
| `make down` / `clean` / `purge` | delete the cluster / also stop port-forwards and remove app images / also remove pinned images, `bin/` tools and unused Docker build cache |

## What gets logged

| Service | Format | Highlights |
|---|---|---|
| gateway | JSON | proxies `POST /api/orders`; `GET /api/users/{id}` (debug `cache lookup`, random 401 `token expired`); `POST /chaos`; built-in traffic generator |
| orders | JSON | `order received` / `confirmed` / `rejected` / `failed` with `order_id`, `sku`, `qty`, `amount`; releases stock and requests refunds when a payment fails or its outcome is unknown |
| inventory | **plain text** | `… INFO [inventory] trace=… sku=sku-rice qty=2 remaining=198 msg="stock reserved"`; random 409 `out of stock` |
| payments | JSON + stderr | WARN `card declined` (402) or a recovered nil-pointer panic: a Go stack trace on stderr plus ERROR `payment processor crashed` (502); idempotent `/charge` and `/refund` |

Every service writes one access line per request (`method`, `path`, `status`, `duration_ms`;
5xx at ERROR, 4xx at WARN), propagates `X-Trace-Id`, skips `GET /healthz` and drains on SIGTERM.

The **collector** reads `/var/log/containers` (skipping the `logging` namespace), joins each Go
stack trace into one event, keeps the original time in `_timestamp`, and for the `kachabazar`
namespace only adds `kubernetes.*` metadata and lifts JSON fields to the top level. The
**consumer** unwraps the Kafka envelope (adding `kafka_partition`, `kafka_offset`) and routes
that namespace to stream **`kachabazar`**, everything else to **`kubernetes`**.

Why separate streams? Workloads reuse field names with different types (etcd logs a numeric
`trace_id`, the app a string), and OpenObserve v1.2.0 fails searches over a stream that mixes
them. For the same reason the app keeps every field type-stable (floats always carry a decimal
point), enforced by a unit test. OpenObserve flattens nested fields with `_`, so you query
`kubernetes_container_name` and so on.

## Example queries

On the **Logs** page, with SQL mode on:

```sql
-- 1. One service (container name works for the plain-text service too)
SELECT _timestamp, level, msg, status, log FROM "kachabazar"
WHERE kubernetes_container_name = 'orders' ORDER BY _timestamp DESC

-- 2. Follow one trace. Inventory only has "trace=<id>" inside its raw line.
--    Shortcut: match_all('<id>').
SELECT _timestamp, kubernetes_container_name, level, msg, log FROM "kachabazar"
WHERE trace_id = '<id>' OR log LIKE '%trace=<id>%' ORDER BY _timestamp

-- 3. Error rate per service (JSON access lines)
SELECT kubernetes_container_name AS service, count(*) AS requests,
       round(100.0 * sum(CASE WHEN status >= 500 THEN 1 ELSE 0 END) / count(*), 2) AS error_pct
FROM "kachabazar" WHERE msg = 'http request'
GROUP BY kubernetes_container_name ORDER BY error_pct DESC

-- 4. Stack traces: each is a single event
SELECT _timestamp, kubernetes_pod_name, log FROM "kachabazar"
WHERE kubernetes_container_name = 'payments' AND log LIKE 'panic:%' ORDER BY _timestamp DESC
```

## Test scenarios

### 1. Follow one trace across all four services

```sh
kubectl -n kachabazar port-forward svc/gateway 18080:8080 &
curl -si -X POST localhost:18080/api/orders -H 'X-Trace-Id: lab-trace-001' \
  -d '{"user_id":42,"sku":"sku-hilsa","qty":2}'
```

Query 2 with `lab-trace-001` shows, in order: orders `order received`, inventory's plain-text
`stock reserved`, payments `payment captured`, orders `order confirmed`, plus each access line.
A 409 or 402 is the random `ERROR_RATE`; retry with a new ID.

### 2. A stack trace arrives as one event

Run `make deploy-app APP_DIR=deploy/overlays/payments-errors` (payments fails 40% of the time),
wait a minute, then run query 4. Each row holds a whole trace, from `panic: runtime error: …` to
`created by …`, where `kubectl -n kachabazar logs deploy/payments` shows ~18 lines. Reset with
`make deploy-app`.

### 3. The alerts fire

1. **Trigger:** `make deploy-app APP_DIR=deploy/overlays/payments-errors` (~20% 502s).
2. **Watch:** within a few minutes (about 2.5 in a test run) an event lands in stream
   `alerts_fired`, and the dashboard's error-rate panel climbs. Both alerts fire: orders logged
   about 220 ERROR lines per 5 minutes at default load and about 720 here.
3. **Reset:** `make deploy-app`

A 10,000-line `make chaos` burst also fires the error-volume alert for the gateway. Tune both in
`deploy/logging/files/openobserve/alert*.json`; the error-volume threshold is an absolute count,
so scale it with the load.

### 4. Kafka buffers an OpenObserve outage

```sh
make chaos N=50000                                              # note the burst_id
kubectl -n logging scale statefulset/openobserve --replicas=0
make chaos N=50000                                              # second burst while it's down
sleep 60
kubectl -n logging scale statefulset/openobserve --replicas=1   # or: make deploy-logging
kubectl -n logging rollout status statefulset/openobserve
make lag                                                        # LAG back to 0
```

Then, for each `burst_id`:

```sql
SELECT count(*) AS events, count(DISTINCT seq) AS unique_seq FROM "kachabazar"
WHERE burst_id = '<burst_id>'
```

Expect `unique_seq` = N (nothing lost) and `events` = N + 2 (the start and finish lines carry
the `burst_id` too); more is an at-least-once duplicate. The consumer retries forever and
buffers on a 2 GiB PVC; once that is full it pauses, and the backlog waits in Kafka (48h).
Events keep their original `_timestamp`.

## Troubleshooting

- **Nothing in OpenObserve?** Check each hop: `kubectl -n logging logs ds/fluent-bit`,
  `make lag`, `kubectl -n logging logs sts/fluent-bit-consumer`,
  `kubectl -n logging logs openobserve-0`. The `logging` namespace is never shipped.
- **`make deploy-*` times out:** check `make status` and the setup Jobs
  (`kubectl -n logging get jobs -l app.kubernetes.io/component=setup-job`). OpenObserve only
  starts once `rustfs-create-bucket` has created its bucket.
- **`make chaos` returns 429:** each gateway pod runs at most 2 bursts at a time.
- **`make e2e` fails on the outage test:** a burst may still be running, or OpenObserve took
  over 5 minutes to catch up; check `make lag` and rerun.
- **Very large bursts** can outrun kubelet log rotation (raised to 50Mi in the kind config).
  Throttle with `RPS`, e.g. `make chaos N=500000 RPS=5000`.

## Automated checks

- `make test`: gofmt, `go vet`, unit tests with the race detector
- `make lint`: builds every kustomization and validates the manifests with kubeconform
- `make e2e` (Go tests in `e2e/`, build tag `e2e`): a trace reaches all four services, payments
  stack traces arrive whole, two chaos bursts (one during an OpenObserve outage) arrive
  complete, and the NetworkPolicies allow and block what they should
- Dependabot proposes weekly, grouped updates for base images, the kind node image, the
  pipeline images and Go

## Repository layout

```
cmd/kachabazar/main.go    single binary; SERVICE=gateway|orders|inventory|payments
internal/                 config, logx (slog handlers), httpx (middleware), fault, shop (services)
e2e/                      end-to-end tests (make e2e)
deploy/app                manifests: the four services
deploy/logging            manifests: Fluent Bit, Kafka, OpenObserve, RustFS
  files/                  Fluent Bit configs; openobserve/ holds the alerts, dashboard and setup script
deploy/overlays           variants of the above; payments-errors makes payments fail 40% of the time
deploy/kind-config.yaml   kind cluster (larger container log rotation for bursts)
docs/                     configuration reference; limitations and scaling
```
