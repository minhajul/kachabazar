# kachabazar: Kubernetes logging lab

A small, low-dependency lab for experimenting with a Kubernetes log pipeline.

- **kachabazar** is a fake e-commerce app: one Go binary (standard library only) deployed as
  four services. Together they produce realistic, varied logs: JSON, plain text, multi-line Go
  stack traces, 4xx/5xx errors, and one trace ID that follows each request across services.
- **The pipeline:** Fluent Bit DaemonSet → Kafka → Fluent Bit consumer → OpenObserve → RustFS.

## Architecture

```mermaid
flowchart LR
  subgraph app["namespace: kachabazar (2 replicas each)"]
    GW[gateway] -->|POST /orders| OR[orders]
    OR -->|POST /reserve| INV["inventory (plain-text logs)"]
    OR -->|POST /charge| PAY["payments (stack traces on stderr)"]
  end
  app -. "stdout / stderr" .-> FILES["/var/log/containers/*.log (each node)"]
  subgraph logging["namespace: logging"]
    FB["Fluent Bit DaemonSet<br/>cri + go multiline, kubernetes filter,<br/>filesystem buffer"]
    K[("Kafka 4.4, KRaft<br/>topic logs.raw, 6 partitions, 48h")]
    C["Fluent Bit consumer<br/>group openobserve-sink<br/>routes by namespace"]
    O2["OpenObserve, single node<br/>SQLite metadata, UI :5080"]
    S3[("RustFS<br/>bucket openobserve")]
    FB --> K --> C -->|"HTTP _json: streams kachabazar + kubernetes"| O2 -->|"S3, path-style"| S3
  end
  FILES --> FB
```

| Component | Image (pinned) | Notes |
|---|---|---|
| App | `kachabazar:dev` (built locally, distroless static, ~7 MB) | Go 1.23+, stdlib only |
| Kafka | `apache/kafka:4.4.0` | 1 node, KRaft combined mode, plain StatefulSet |
| Collector / consumer | `fluent/fluent-bit:5.2.1` | YAML config format |
| Search, UI, alerts | `public.ecr.aws/zinclabs/openobserve:v1.2.0` | `ZO_LOCAL_MODE=true`, `ZO_LOCAL_MODE_STORAGE=s3` |
| Object storage | `rustfs/rustfs:1.0.6` | single node, single volume |
| Bucket job / init | `peakcom/s5cmd:v2.3.0` | ~12 MB S3 CLI |

All third-party image tags are set once, in the `images:` block of `deploy/logging/kustomization.yaml`.
| Cluster | kind v0.33.0, `kindest/node:v1.37.0` | 1 control-plane + 2 workers |

Memory limits add up to about 3.5 GiB, and actual use is well below that. The stack runs
comfortably on an 8 GB laptop (give Docker Desktop or OrbStack at least 4 GB).

## Prerequisites

- Docker
- `kubectl`
- Go 1.23+ (for `make test`; it also runs kind via `go run` if `kind` isn't installed)
- `make` and `curl`
- Optional: `kind` v0.33.0

## Quick start

```sh
make up        # kind cluster → docker build → kind load → logging stack → app
make ui        # port-forwards; keep it running in its own terminal
```

- **OpenObserve:** <http://localhost:5080>. Log in as `admin@kachabazar.local` /
  `Kachabazar-dev-123`, then go to **Logs** and pick stream **`kachabazar`**.
- **RustFS console:** <http://localhost:9001>. Log in with `kachabazar-dev` /
  `kachabazar-dev-secret-CHANGE-ME`. The OpenObserve parquet files show up in the
  `openobserve` bucket a few minutes after ingestion starts.

The gateway generates its own traffic (`SELF_LOAD_RPS=5` per pod), so logs start flowing right away.

Other targets:

| Target | Does |
|---|---|
| `make chaos N=50000` | `POST /chaos?n=N` on the gateway: N log lines tagged with `burst_id` and `seq` (cap 1,000,000 lines, at most 2 bursts per pod at once; extra requests get 429) |
| `make logs` | tail all app pods |
| `make lag` | Kafka consumer-group lag for `openobserve-sink` |
| `make test` | gofmt check, `go vet`, unit tests |
| `make down` | delete the cluster |

> **Secrets:** every credential lives in `deploy/logging/secrets.example.yaml` and is a public,
> dev-only value. Change all of them before running this anywhere but your laptop.

## What the services log

Every service:

- writes an access log line per request with `method`, `path`, `status`, `duration_ms`.
  The level follows the status: 5xx is ERROR, 4xx is WARN.
- propagates `X-Trace-Id`. The gateway mints one if it's missing.
- does not log `GET /healthz`.
- shuts down gracefully on SIGTERM.

| Service | Format | Highlights |
|---|---|---|
| gateway | JSON | proxies `POST /api/orders`; `GET /api/users/{id}` with debug `cache lookup` lines and random 401 `token expired` warnings; `POST /chaos?n=`; built-in load generator |
| orders | JSON | `order received` / `order confirmed` / `order rejected` (warn) / `order failed` (error) with `order_id`, `sku`, `qty`, `amount`; `downstream call failed` on network errors; `stock released` when payment fails after stock was reserved |
| inventory | **plain text** | `2026-11-25T15:30:01Z INFO [inventory] trace=… sku=sku-rice qty=2 remaining=198 msg="stock reserved"`; random `out of stock` → 409; `POST /release` logs `reservation released` |
| payments | JSON + stderr | failures are either WARN `card declined` (402) or a real recovered nil-pointer panic: a multi-line Go stack trace on stderr plus an ERROR `payment processor crashed` (502) |

The pipeline then adds:

- **Collector:**
  - puts app stderr lines on their own tag, because the container runtime can interleave a
    stdout line into the middle of a stderr stack trace
  - joins stack traces into one event
  - merges JSON fields to the top level (the raw `log` field is dropped once merged)
  - adds `kubernetes.*` metadata
  - keeps the original timestamp in `_timestamp`
- **Consumer:** unwraps the Kafka envelope, adds `kafka_partition` / `kafka_offset`, and
  routes by namespace:
  - `kachabazar` namespace → stream **`kachabazar`**
  - everything else (kube-system, …) → stream **`kubernetes`**

  Unrelated workloads reuse field names with different types: etcd logs a numeric
  `trace_id`, the app a string one. Mixing them makes OpenObserve v1.2.0 fail searches over
  recent data with `concatenate arrays of different data types (Int64, Utf8)`. Two layers
  guard against this:
  - The collector lifts JSON fields to the top level only for the `kachabazar` namespace.
    Other workloads keep their JSON as a string in `log`, so the `kubernetes` stream holds
    only `log` plus metadata.
  - The app keeps every field type-stable: floats such as `duration_ms` always carry a
    decimal point, as in `12.0`. A unit test checks that no field changes type.

OpenObserve flattens nested fields with `_`, so you query e.g. `kubernetes_container_name`
and `kubernetes_namespace_name`.

## Example OpenObserve queries

Use the **Logs** page with SQL mode on and the stream set to `kachabazar`.

**1. Filter by service.** Container name works for every service, including the plain-text one:

```sql
SELECT _timestamp, level, msg, status, path, log
FROM "kachabazar"
WHERE kubernetes_namespace_name = 'kachabazar' AND kubernetes_container_name = 'orders'
ORDER BY _timestamp DESC
```

**2. Follow one trace.** Take any `trace_id` from a gateway line. JSON services have a
`trace_id` field; inventory only has `trace=<id>` inside its raw `log` text:

```sql
SELECT _timestamp, kubernetes_container_name, level, msg, log
FROM "kachabazar"
WHERE trace_id = '<id>' OR log LIKE '%trace=<id>%'
ORDER BY _timestamp
```

Shortcut: `match_all('<id>')` in the search bar works too, because `trace_id` is added to the
full-text fields (`ZO_FEATURE_FULLTEXT_EXTRA_FIELDS`).

**3. Error rate per service** (access-log lines only):

```sql
SELECT kubernetes_container_name AS service,
       count(*) AS requests,
       sum(CASE WHEN status >= 500 THEN 1 ELSE 0 END) AS errors,
       round(100.0 * sum(CASE WHEN status >= 500 THEN 1 ELSE 0 END) / count(*), 2) AS error_pct
FROM "kachabazar"
WHERE msg = 'http request'
GROUP BY kubernetes_container_name
ORDER BY error_pct DESC
```

Inventory's access lines are plain text, so they have no `msg` or `status` columns. Use
`log LIKE '%status=5%'` for that service.

**4. Find stack traces.** Each one is a single event:

```sql
SELECT _timestamp, kubernetes_pod_name, log
FROM "kachabazar"
WHERE kubernetes_container_name = 'payments' AND log LIKE 'panic:%'
ORDER BY _timestamp DESC
```

**5. Find the plain-text inventory logs:**

```sql
SELECT _timestamp, kubernetes_pod_name, log
FROM "kachabazar"
WHERE kubernetes_container_name = 'inventory' AND log LIKE '%out of stock%'
ORDER BY _timestamp DESC
```

## Tuning ERROR_RATE / LOG_LEVEL / traffic

Shared defaults live in the `configMapGenerator` in `deploy/app/kustomization.yaml`:

- `ERROR_RATE=0.05`
- `LATENCY_MS=200`
- `LOG_LEVEL=info` (`debug` shows the cache and stock lookups)

Edit them and run `make deploy-app` to roll every pod.

To override one service on the fly:

```sh
kubectl -n kachabazar set env deploy/payments ERROR_RATE=0.4     # override
kubectl -n kachabazar set env deploy/payments ERROR_RATE-        # back to the ConfigMap value
kubectl -n kachabazar set env deploy/gateway LOG_LEVEL=debug SELF_LOAD_RPS=20
```

Each service applies `ERROR_RATE` to its own failure mode:

| Service | Failure with probability `ERROR_RATE` |
|---|---|
| gateway | 401 on user lookups |
| orders | 500 `db_write_timeout` |
| inventory | 409 out of stock |
| payments | 402 decline or 502 crash, 50/50 |

## Test scenarios

### 1. Follow one trace_id across gateway → orders → inventory → payments

```sh
kubectl -n kachabazar port-forward svc/gateway 18080:8080 &
curl -si -X POST localhost:18080/api/orders -H 'X-Trace-Id: lab-trace-001' \
  -d '{"user_id":42,"sku":"sku-hilsa","qty":2}'
```

Run query 2 with `lab-trace-001`. You should see these lines, in time order:

- gateway: its access line (plus `proxying request` at `LOG_LEVEL=debug`)
- orders: `order received`
- inventory: the plain-text `stock reserved` line and its access line
- payments: `payment captured`
- orders: `order confirmed`

If the order is rejected (409 or 402), it's the random `ERROR_RATE`. Retry with a new ID.

### 2. A payments stack trace arrives as ONE event

```sh
kubectl -n kachabazar set env deploy/payments ERROR_RATE=0.5
```

Wait a minute, then run query 4. Each result is one event whose `log` field contains the
whole trace:

- `panic: runtime error: invalid memory address or nil pointer dereference [recovered]`
- the `[signal SIGSEGV …]` line
- the `goroutine N [running]:` block with every frame
- the closing `created by …` line

Compare `kubectl -n kachabazar logs deploy/payments`, where the same trace spans ~15 lines.
The unit test `TestPanicTraceIsOneGoMultilineEvent` replays Fluent Bit's `go` parser rules
against a real trace.

Reset with `kubectl -n kachabazar set env deploy/payments ERROR_RATE-`.

### 3. Alert: payments error rate > 10% over 5 minutes

1. **Create a destination.** In OpenObserve go to **Management → Alert Destinations** and add a
   webhook. For a self-contained lab, point it back at OpenObserve itself so fired alerts become
   log events:
   - URL: `http://localhost:5080/api/default/alerts_fired/_json`
   - Method: POST
   - Header: `Authorization: Basic <base64 of admin@kachabazar.local:Kachabazar-dev-123>`
   - Use any webhook template.
2. **Create the alert.** Under **Alerts → Add alert**, choose stream `kachabazar`, type
   *Scheduled*, SQL mode:
   ```sql
   SELECT round(100.0 * sum(CASE WHEN status >= 500 THEN 1 ELSE 0 END) / count(*), 2) AS error_pct
   FROM "kachabazar"
   WHERE kubernetes_container_name = 'payments' AND msg = 'http request'
   HAVING round(100.0 * sum(CASE WHEN status >= 500 THEN 1 ELSE 0 END) / count(*), 2) > 10
   ```
   Set period 5 minutes, frequency 1 minute, threshold `>= 1` row, and pick the destination.
3. **Trigger it.** Run `kubectl -n kachabazar set env deploy/payments ERROR_RATE=0.4`. That gives
   about 20% 502s (half of the failures are 402 declines). Within about 5 minutes the alert
   fires and an event lands in stream `alerts_fired`.
4. **Reset** with `kubectl -n kachabazar set env deploy/payments ERROR_RATE-`.

### 4. Kafka buffers an OpenObserve outage (no logs lost)

```sh
make chaos N=50000                 # note the burst_id it prints
kubectl -n logging scale statefulset/openobserve --replicas=0
make chaos N=50000                 # second burst while OpenObserve is down
make lag                           # LAG grows on logs.raw partitions
sleep 120
kubectl -n logging scale statefulset/openobserve --replicas=1
kubectl -n logging rollout status statefulset/openobserve
make lag                           # LAG drains back to ~0
```

Then, for each `burst_id`:

```sql
SELECT count(*) AS events, count(DISTINCT seq) AS unique_seq, min(seq), max(seq)
FROM "kachabazar" WHERE burst_id = '<burst_id>'
```

`unique_seq` should equal N. `events` is N + 2, because the `chaos burst started` and
`chaos burst finished` lines carry the `burst_id` too.

In a verification run (N=20000, OpenObserve at 0 replicas for about a minute during the second
burst), both bursts came back with `unique_seq` = 20000, `events` = 20002, and consumer lag back
at 0.

- **Why nothing is lost:** the consumer retries forever (`retry_limit: no_limits`), buffers on
  disk, and pauses its Kafka input when the buffer is full. The backlog waits in Kafka (48h
  retention), and events keep their original `_timestamp`.
- **Why `events` can exceed N:** delivery is at-least-once, so a request that timed out but was
  actually ingested gets retried and may show up as a duplicate.

## Repository layout

```
cmd/kachabazar/main.go     single binary; SERVICE=gateway|orders|inventory|payments
internal/config            env parsing (SERVICE, PORT, ERROR_RATE, LATENCY_MS, LOG_LEVEL, *_URL, SELF_LOAD_RPS)
internal/logx              slog JSON handler (+trace_id) and the plain-text handler
internal/httpx             access-log/trace middleware, trace-forwarding http.Client
internal/fault             ERROR_RATE / LATENCY_MS injection
internal/shop              the four services
deploy/kind-config.yaml    kind cluster (bigger container log rotation for chaos bursts)
deploy/app                 namespace kachabazar
deploy/logging             namespace logging
```

## Known limitations

- **Kafka output delivery:** Fluent Bit's Kafka output acknowledges a chunk once librdkafka has
  queued it, not once the broker confirms it.
  - The collector sets `rdkafka.message.timeout.ms: 0` so queued messages wait out Kafka
    outages and the topic-creation race instead of being dropped.
  - librdkafka's in-memory queue is capped at 16 MiB. A longer backlog stays in Fluent Bit's
    filesystem buffer.
  - Messages still in that in-memory queue are lost if a collector pod is killed.
- **No refunds when the caller disappears mid-payment:** payments can capture a charge just
  before the request that triggered it is canceled, for example when a gateway pod shuts down.
  - Orders then sees `context canceled`, logs `order failed` (`payments_unreachable`) and
    releases the stock, so the customer is charged for a failed order.
  - Follow such a trace with query 2: payments shows `payment captured` while orders shows
    `order failed`.
  - A real system would send an idempotency key with each charge and refund (or reconcile)
    payments whose order never completed.
- **Lab-grade transport and privileges:** Kafka, OpenObserve and RustFS talk plaintext HTTP
  or TCP inside the cluster with no TLS, and the collector runs as root (read-only root
  filesystem, all capabilities dropped) so it can read the root-owned container log files.
  Fine for kind; not a production setup.
- **Consumer buffer:** the consumer's filesystem buffer is an `emptyDir`. It survives container
  restarts but not pod deletion. Kafka still holds the data, but offsets are already committed
  for whatever sat in that buffer.

## Troubleshooting

- **Nothing in OpenObserve?** Check each hop in order:
  1. `kubectl -n logging logs ds/fluent-bit`
  2. `make lag`
  3. `kubectl -n logging logs deploy/fluent-bit-consumer`
  4. `kubectl -n logging logs openobserve-0`
- **Fluent Bit does not ship its own namespace.** Logs from the `logging` namespace are
  excluded on purpose, so use `kubectl logs` for those pods.
- **Huge chaos bursts.** `N` in the hundreds of thousands writes faster than the kubelet rotates
  files. The kind config raises `containerLogMaxSize` to 50Mi to keep up. Past that, add
  `rps` to throttle a burst: `curl -X POST 'localhost:18080/chaos?n=500000&rps=5000'`.
  `rps` must be between 0.01 and 1,000,000.
- **`make chaos` returns 429.** Each gateway pod runs at most 2 bursts at a time. Wait for one
  to finish (its `chaos burst finished` line), then retry.
