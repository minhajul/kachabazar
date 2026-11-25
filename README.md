# kachabazar: Kubernetes logging lab

A small, low-dependency lab for experimenting with a Kubernetes log pipeline:

- **kachabazar** is a fake e-commerce app: one Go binary (standard library only), deployed as
  four services. Together they produce realistic, varied logs:
  - JSON and plain-text lines
  - multi-line Go stack traces
  - 4xx/5xx errors
  - a trace ID that follows each request across services
- **The pipeline:** Fluent Bit DaemonSet → Kafka → Fluent Bit consumer → OpenObserve → RustFS.

```mermaid
flowchart LR
  subgraph app["namespace: kachabazar (2 replicas each)"]
    GW[gateway] -->|POST /orders| OR[orders]
    OR -->|"POST /reserve, /release"| INV["inventory (plain-text logs)"]
    OR -->|POST /charge| PAY["payments (stack traces on stderr)"]
  end
  app -. "stdout / stderr" .-> FILES["/var/log/containers/*.log (each node)"]
  subgraph logging["namespace: logging"]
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
| App | `kachabazar:dev` | built locally; distroless static image, ~7 MB |
| Kafka | `apache/kafka:4.4.0` | 1 node, KRaft combined mode, plain StatefulSet |
| Collector / consumer | `fluent/fluent-bit:5.2.1` | YAML config |
| Search, UI, alerts | `public.ecr.aws/zinclabs/openobserve:v1.2.0` | local mode (SQLite metadata), data in S3 |
| Object storage | `rustfs/rustfs:1.0.6` | single node, single volume |
| Bucket job / init | `peakcom/s5cmd:v2.3.0` | ~12 MB S3 CLI |
| Cluster | kind v0.33.0, `kindest/node:v1.37.0` | 1 control-plane + 2 workers |

Third-party tags are pinned once, in the `images:` block of `deploy/logging/kustomization.yaml`.

Resources: requests total ~1.3 GiB and limits ~4 GiB. That fits an 8 GB laptop; give Docker
Desktop or OrbStack at least 4 GB.

## Quick start

You need Docker, `kubectl`, `make`, `curl` and Go 1.23+. `kind` is optional; without it, the
Makefile runs the pinned v0.33.0 via `go run`.

```sh
make up    # kind cluster → image build → kind load → logging stack → app (~5 min on first run)
make ui    # port-forwards; keep it running in its own terminal
```

| UI | URL | Login |
|---|---|---|
| OpenObserve | <http://localhost:5080> | `admin@kachabazar.local` / `Kachabazar-dev-123` |
| RustFS console | <http://localhost:9001> | `kachabazar-dev` / `kachabazar-dev-secret-CHANGE-ME` |

In OpenObserve, open **Logs** and pick stream **`kachabazar`**. Logs flow right away, because
each gateway pod generates traffic at 5 requests/s (`SELF_LOAD_RPS`). Parquet files appear in
RustFS's `openobserve` bucket after about 10 minutes.

> **Secrets:** every credential is in `deploy/logging/secrets.example.yaml`. They are public,
> dev-only values: change them before running this anywhere but your laptop.

Run `make` to list every target. The ones you'll use most:

| Target | Does |
|---|---|
| `make chaos N=50000 [RPS=5000]` | burst of N log lines from the gateway, tagged `burst_id` and `seq` (max 1,000,000 lines; max 2 bursts per pod at once) |
| `make logs` / `make status` | tail app logs / list pods in both namespaces |
| `make lag` | Kafka consumer lag for `openobserve-sink` |
| `make reload` | rebuild the image and restart the app on it |
| `make test` / `make lint` | Go checks and unit tests / kubeconform on both kustomizations |
| `make down` | delete the cluster (with its volumes); keep images for a fast `make up` |
| `make clean` | remove everything this project created: port-forwards, cluster + volumes, app image |
| `make purge` | `clean` plus the pinned third-party images (kind node, Kafka, Fluent Bit, OpenObserve, RustFS, s5cmd, Go/distroless bases) and unused Docker build cache; Docker's build cache is shared with other projects, and `docker builder prune -a` clears all of it |

## What gets logged

| Service | Format | Highlights |
|---|---|---|
| gateway | JSON | proxies `POST /api/orders`; `GET /api/users/{id}` with debug `cache lookup` lines and random 401 `token expired`; `POST /chaos`; built-in traffic generator |
| orders | JSON | `order received` / `confirmed` / `rejected` (warn) / `failed` (error) with `order_id`, `sku`, `qty`, `amount`; `downstream call failed` on network errors; `stock released` when payment fails |
| inventory | **plain text** | `… INFO [inventory] trace=… sku=sku-rice qty=2 remaining=198 msg="stock reserved"`; random `out of stock` (409); `reservation released` |
| payments | JSON + stderr | failures are either a WARN `card declined` (402) or a real recovered nil-pointer panic: a Go stack trace on stderr plus an ERROR `payment processor crashed` (502) |

Every service:
- writes one access line per request (`method`, `path`, `status`, `duration_ms`); 5xx logs at
  ERROR, 4xx at WARN
- propagates `X-Trace-Id` (the gateway mints it if missing)
- skips logging `GET /healthz`
- drains on SIGTERM

The pipeline then:

- **Collector (DaemonSet):**
  - reads `/var/log/containers`, skipping the `logging` namespace
  - joins each Go stack trace into one event; app stderr gets its own tag first, because the
    container runtime can interleave a stdout line into a trace
  - adds `kubernetes.*` metadata and lifts JSON fields to the top level, for the `kachabazar`
    namespace only
  - keeps the original time in `_timestamp`
- **Consumer:** unwraps the Kafka envelope (adding `kafka_partition` and `kafka_offset`) and
  routes the `kachabazar` namespace to stream **`kachabazar`**, everything else to
  **`kubernetes`**

**Why split JSON merging and streams?** Workloads reuse field names with different types: etcd
logs a numeric `trace_id`, the app a string one. When one stream mixes the two, OpenObserve
v1.2.0 fails searches over recent data with `concatenate arrays of different data types`. For
the same reason, the app keeps every field type-stable (floats always carry a decimal point,
e.g. `12.0`), and a unit test enforces it.

OpenObserve flattens nested fields with `_`, so you query `kubernetes_container_name`,
`kubernetes_namespace_name` and so on.

## Example queries

On the **Logs** page, with SQL mode on:

```sql
-- 1. One service (container name works for the plain-text service too)
SELECT _timestamp, level, msg, status, log FROM "kachabazar"
WHERE kubernetes_container_name = 'orders' ORDER BY _timestamp DESC

-- 2. Follow one trace. JSON services have a trace_id field; inventory only has
--    "trace=<id>" inside its raw log line. Shortcut: match_all('<id>').
SELECT _timestamp, kubernetes_container_name, level, msg, log FROM "kachabazar"
WHERE trace_id = '<id>' OR log LIKE '%trace=<id>%' ORDER BY _timestamp

-- 3. Error rate per service (JSON access lines; for inventory use log LIKE '%status=5%')
SELECT kubernetes_container_name AS service, count(*) AS requests,
       round(100.0 * sum(CASE WHEN status >= 500 THEN 1 ELSE 0 END) / count(*), 2) AS error_pct
FROM "kachabazar" WHERE msg = 'http request'
GROUP BY kubernetes_container_name ORDER BY error_pct DESC

-- 4. Stack traces: each is a single event
SELECT _timestamp, kubernetes_pod_name, log FROM "kachabazar"
WHERE kubernetes_container_name = 'payments' AND log LIKE 'panic:%' ORDER BY _timestamp DESC

-- 5. Plain-text inventory lines
SELECT _timestamp, kubernetes_pod_name, log FROM "kachabazar"
WHERE kubernetes_container_name = 'inventory' AND log LIKE '%out of stock%' ORDER BY _timestamp DESC
```

## Tuning

The shared knobs are in `deploy/app/kustomization.yaml`:

- `ERROR_RATE=0.05`
- `LATENCY_MS=200`
- `LOG_LEVEL=info` (`debug` adds the cache and stock lookups)

Edit them and run `make deploy-app` to roll every pod. To change one service on the fly:

```sh
kubectl -n kachabazar set env deploy/payments ERROR_RATE=0.4   # override
kubectl -n kachabazar set env deploy/payments ERROR_RATE-      # back to the shared value
kubectl -n kachabazar set env deploy/gateway LOG_LEVEL=debug SELF_LOAD_RPS=20
```

`ERROR_RATE` is the probability of each service's own failure mode:

| Service | Failure mode |
|---|---|
| gateway | 401 on user lookups |
| orders | 500 `db_write_timeout` |
| inventory | 409 out of stock |
| payments | 402 decline or 502 crash, 50/50 |

## Test scenarios

### 1. Follow one trace across all four services

```sh
kubectl -n kachabazar port-forward svc/gateway 18080:8080 &
curl -si -X POST localhost:18080/api/orders -H 'X-Trace-Id: lab-trace-001' \
  -d '{"user_id":42,"sku":"sku-hilsa","qty":2}'
```

Run query 2 with `lab-trace-001`. In time order you should see:

1. orders: `order received`
2. inventory: plain-text `stock reserved`
3. payments: `payment captured`
4. orders: `order confirmed`

Each service also logs its access line. A 409 or 402 response is the random `ERROR_RATE`; retry
with a new ID.

### 2. A stack trace arrives as one event

```sh
kubectl -n kachabazar set env deploy/payments ERROR_RATE=0.5
```

After a minute, run query 4. Each row holds a whole trace, from
`panic: runtime error: invalid memory address …` through `[signal SIGSEGV …]`,
`goroutine N [running]:` and every frame down to `created by …`. With
`kubectl -n kachabazar logs deploy/payments`, the same trace spans ~18 lines.
`TestPanicTraceIsOneGoMultilineEvent` replays Fluent Bit's `go` parser rules against a real trace.

Reset with `kubectl -n kachabazar set env deploy/payments ERROR_RATE-`.

### 3. Alert when the payments error rate is > 10% over 5 minutes

1. **Destination:** in **Management → Alert Destinations**, add a webhook that points back at
   OpenObserve, so fired alerts become log events:
   - URL: `http://localhost:5080/api/default/alerts_fired/_json`, method POST
   - header `Authorization: Basic <base64 of admin@kachabazar.local:Kachabazar-dev-123>`
2. **Alert:** in **Alerts → Add alert**, choose stream `kachabazar`, type *Scheduled*, SQL:
   ```sql
   SELECT round(100.0 * sum(CASE WHEN status >= 500 THEN 1 ELSE 0 END) / count(*), 2) AS error_pct
   FROM "kachabazar" WHERE kubernetes_container_name = 'payments' AND msg = 'http request'
   HAVING round(100.0 * sum(CASE WHEN status >= 500 THEN 1 ELSE 0 END) / count(*), 2) > 10
   ```
   Set period 5 min, frequency 1 min, threshold `>= 1` row, and the destination above.
3. **Trigger:** `kubectl -n kachabazar set env deploy/payments ERROR_RATE=0.4` gives ~20% 502s
   (half the failures are 402 declines). Within ~5 minutes an event lands in stream
   `alerts_fired`.
4. **Reset:** `kubectl -n kachabazar set env deploy/payments ERROR_RATE-`

### 4. Kafka buffers an OpenObserve outage

```sh
make chaos N=50000                                         # note the burst_id
kubectl -n logging scale statefulset/openobserve --replicas=0
make chaos N=50000                                         # second burst while it's down
make lag                                                   # LAG grows
sleep 60                                                   # let the outage last a while
kubectl -n logging scale statefulset/openobserve --replicas=1
kubectl -n logging rollout status statefulset/openobserve
make lag                                                   # LAG drains to 0
```

Then, for each `burst_id`:

```sql
SELECT count(*) AS events, count(DISTINCT seq) AS unique_seq FROM "kachabazar"
WHERE burst_id = '<burst_id>'
```

Expect `unique_seq` = N (nothing lost) and `events` = N + 2 (the `chaos burst started` and
`finished` lines carry the `burst_id` too). Anything above N + 2 is an at-least-once
duplicate. A verification run with N=20000 and OpenObserve down for a minute returned exactly
20000 / 20002 for both bursts.

This works because the consumer retries forever, buffers on disk, and pauses its Kafka input
when the buffer is full. The backlog waits in Kafka (48h retention), and events keep their
original `_timestamp`.

## Known limitations

- **Collector to Kafka is not fully durable.** Fluent Bit's Kafka output treats a chunk as
  delivered once librdkafka has queued it.
  - Queued messages never time out, so they survive Kafka outages.
  - The queue is capped at 16 MiB; beyond that, the backlog stays in Fluent Bit's disk buffer.
  - Messages still in that in-memory queue are lost if a collector pod is killed.
- **Charged but failed orders.** If the caller goes away mid-request (e.g. a gateway pod shuts
  down), payments can capture a charge whose order then fails with `payments_unreachable`. The
  stock is released, but nothing refunds the payment. Query 2 shows `payment captured` next to
  `order failed`. A real system needs idempotency keys plus refunds or reconciliation.
- **Lab-grade security.** All traffic inside the cluster is plaintext (no TLS), and the
  collector runs as root (read-only root filesystem, no capabilities) to read the root-owned
  container log files.
- **Consumer buffer is an `emptyDir`.** It survives container restarts but not pod deletion.
  Kafka offsets are already committed for whatever was in that buffer.

## Troubleshooting

- **Nothing in OpenObserve?** Check each hop in order:
  1. `kubectl -n logging logs ds/fluent-bit`
  2. `make lag`
  3. `kubectl -n logging logs deploy/fluent-bit-consumer`
  4. `kubectl -n logging logs openobserve-0`

  Pods in the `logging` namespace are never shipped, so read their logs with `kubectl`.
- **`make chaos` returns 429:** each gateway pod runs at most 2 bursts at a time. Wait for a
  `chaos burst finished` line.
- **Very large bursts:** hundreds of thousands of lines can outrun kubelet log rotation (the
  kind config raises it to 50Mi). Throttle with `RPS`, e.g. `make chaos N=500000 RPS=5000`
  (valid range 0.01 to 1,000,000).

## Repository layout

```
cmd/kachabazar/main.go    single binary; SERVICE=gateway|orders|inventory|payments
internal/config           env parsing and validation
internal/logx             JSON (trace_id, stable types) and plain-text slog handlers
internal/httpx            access-log/trace middleware, trace-forwarding HTTP client
internal/fault            ERROR_RATE / LATENCY_MS injection
internal/shop             the four services
deploy/kind-config.yaml   kind cluster (larger container log rotation for bursts)
deploy/app                namespace kachabazar (Kustomize)
deploy/logging            namespace logging (Kustomize)
```
