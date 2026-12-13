# kachabazar: Kubernetes Log Pipeline

A small, low-dependency lab for experimenting with a Kubernetes log pipeline:

- **kachabazar** is a fake e-commerce app: one Go binary (standard library only), deployed as
  four services. Together they produce realistic, varied logs:
  - JSON and plain-text lines
  - multi-line Go stack traces
  - 4xx/5xx errors
  - a trace ID that follows each request across services
- **The pipeline:** Fluent Bit DaemonSet → Kafka → Fluent Bit consumer → OpenObserve → RustFS.

Each half is a Helm chart, installed as its own release:

| Chart | Release / namespace | Contents |
|---|---|---|
| `charts/kachabazar` | `kachabazar` | the four services |
| `charts/logging` | `logging` | Fluent Bit (collector + consumer), Kafka, OpenObserve, RustFS |

```mermaid
flowchart LR
  subgraph app["release kachabazar (2 replicas each)"]
    GW[gateway] -->|POST /orders| OR[orders]
    OR -->|"POST /reserve, /release"| INV["inventory (plain-text logs)"]
    OR -->|POST /charge| PAY["payments (stack traces on stderr)"]
  end
  app -. "stdout / stderr" .-> FILES["/var/log/containers/*.log (each node)"]
  subgraph logging["release logging"]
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
| Setup Jobs | `peakcom/s5cmd:v2.3.0`, `apache/kafka:4.4.0`, `curlimages/curl:8.23.0` | create the bucket, the topic, and OpenObserve's alert and dashboard |
| Cluster | kind v0.33.0, `kindest/node:v1.37.0` | 1 control-plane + 2 workers |

Resources: requests total ~1.3 GiB and limits ~4 GiB, plus ~17 GiB of PVCs on kind's local
disk. That fits an 8 GB laptop; give Docker Desktop or OrbStack at least 4 GB.

## Quick start

You need Docker, `kubectl`, Helm 4 (tested with 4.3.2; 3.14+ should work), `make`, `curl` and
Go 1.23+. The Makefile installs the pinned kind v0.33.0 and kubeconform into `bin/` on first use.

```sh
make up    # kind cluster → image → helm install logging → helm install kachabazar (~5 min first run)
make ui    # port-forwards; keep it running in its own terminal
```

| UI | URL | Login |
|---|---|---|
| OpenObserve | <http://localhost:5080> | `admin@kachabazar.local` / `Kachabazar-dev-123` |
| RustFS console | <http://localhost:9001> | `kachabazar-dev` / `kachabazar-dev-secret-CHANGE-ME` |

In OpenObserve, open **Logs** and pick stream **`kachabazar`**. Logs flow right away: each
gateway pod generates traffic at 5 requests/s. The install also creates:
- the **kachabazar overview** dashboard (requests and 5xx rate per service, stack traces, log
  levels)
- two alerts, whose events land in stream `alerts_fired`:
  - **kachabazar-payments-error-rate**: payments' 5xx rate above 10% over 5 minutes
  - **kachabazar-error-volume**: any service logging more than 400 ERROR lines in 5 minutes,
    plain-text inventory lines included

Parquet files appear in RustFS's `openobserve` bucket after about 10 minutes. Logs are kept for
7 days (see [Retention](#retention)).

> **Secrets:** those logins are the chart's public, dev-only defaults. See
> [Credentials](#credentials) before running this anywhere but your laptop.

Run `make` to list every target. The ones you'll use most:

| Target | Does |
|---|---|
| `make deploy-app` / `make deploy-logging` | `helm upgrade --install` one chart and wait until it's ready (`APP_ARGS` / `LOGGING_ARGS` add flags) |
| `make chaos N=50000 [RPS=5000]` | burst of N log lines from the gateway, tagged `burst_id` and `seq` (max 1,000,000 lines; max 2 bursts per pod at once) |
| `make logs` / `make status` / `make lag` | tail app logs / list pods / Kafka consumer lag (`GROUP=` to pick another group) |
| `make reload` | rebuild the image and roll the app onto it; the tag is the git commit, plus a hash of the diff when the tree is dirty |
| `make test` / `make lint` | Go checks and unit tests / `helm lint` and kubeconform on both charts |
| `make e2e` | end-to-end checks on the running cluster (~2–3 min, see [Automated checks](#automated-checks)) |
| `make down` | delete the cluster and its volumes; keep images for a fast `make up` |
| `make clean` | `down`, plus stop port-forwards and remove every `kachabazar` image tag |
| `make purge` | `clean`, plus the pinned third-party images, the tools in `bin/`, and unused Docker build cache (shared with other projects; `docker builder prune -a` clears all of it) |

## Configuring the charts

`make deploy-*` always starts from the chart's `values.yaml` (`--reset-values`), so an
override in `APP_ARGS` / `LOGGING_ARGS` lasts until the next plain deploy:

```sh
make deploy-app APP_ARGS='--set config.errorRate=0.2'                  # all services
make deploy-app APP_ARGS='--set serviceEnv.payments.ERROR_RATE=0.4'    # one service
make deploy-app APP_ARGS='-f my-values.yaml'                           # your own values file
make deploy-app                                                        # back to the defaults
```

Both charts ship a `values.schema.json`: a misspelt key (`serviceEnv.paymnets`,
`kafka.topic.partiton`) or an invalid value makes `helm` fail instead of being silently ignored.
A change to a config value rolls the affected pods automatically (`checksum/config` pod
annotations). Plain Helm works the same way (pass `--set-string image.tag=<tag>` for an image
you loaded yourself):

```sh
helm upgrade --install kachabazar charts/kachabazar -n kachabazar --create-namespace -f my-values.yaml
helm list -A                                  # releases and revisions
helm uninstall kachabazar -n kachabazar       # or: make down to drop the whole cluster
```

### `charts/kachabazar` values

| Key | Default | Meaning |
|---|---|---|
| `config.errorRate` | `"0.05"` | `ERROR_RATE` for all services (see the table below) |
| `config.latencyMs` | `"200"` | `LATENCY_MS`: simulated processing time |
| `config.logLevel` | `info` | `LOG_LEVEL`; `debug` adds cache and stock lookups |
| `serviceEnv.<service>.<VAR>` | `{}` | per-service env overrides, e.g. `serviceEnv.gateway.SELF_LOAD_RPS=20` |
| `services` | gateway, orders, inventory, payments | one Deployment + Service each; `env` sets extra variables (gateway: `SELF_LOAD_RPS: "5"`); `ingressFrom` lists the callers its NetworkPolicy admits; `sessionAffinity` (payments: `ClientIP`) |
| `replicas` | `2` | per service, spread across nodes |
| `resources` | 20m/16Mi requests, 200m/64Mi limits | per pod; the memory limit also sets `GOMEMLIMIT` |
| `image.repository` / `tag` / `pullPolicy` | `kachabazar` / `dev` / `IfNotPresent` | the locally built image; `make` passes the git-commit tag it loaded |
| `preStopSleepSeconds` / `terminationGracePeriodSeconds` | `5` / `20` | drain time on rollouts; the sleep must stay below the grace period |
| `podDisruptionBudget.enabled` / `minAvailable` | `true` / `1` | one PDB per service |
| `networkPolicy.enabled` | `true` | deny all ingress, then admit each service's `ingressFrom` |

The default `ingressFrom` values: anyone (`"*"`) → gateway, gateway → orders, orders → inventory
and payments. A service without `ingressFrom` accepts no traffic.

`ERROR_RATE` is the probability of each service's own failure mode:

| Service | Failure mode |
|---|---|
| gateway | 401 on user lookups |
| orders | 500 `db_write_timeout` |
| inventory | 409 out of stock |
| payments | 402 decline or 502 crash, 50/50 |

### `charts/logging` values

| Key | Default | Meaning |
|---|---|---|
| `images.<kafka\|fluentBit\|openobserve\|rustfs\|s5cmd\|curl>` | see the versions table | `repository` and `tag` for every third-party image |
| `pipeline.appNamespace` | `kachabazar` | namespace whose logs get JSON lifting, stack-trace joining and their own stream |
| `pipeline.appStream` / `pipeline.defaultStream` | `kachabazar` / `kubernetes` | OpenObserve streams for that namespace / everything else |
| `clusterDomain` | `cluster.local` | used in every in-cluster address |
| `credentials.*` | dev values | see [Credentials](#credentials) |
| `s3.bucket` / `s3.region` | `openobserve` / `us-east-1` | where OpenObserve stores its data |
| `kafka.topic.name` / `partitions` / `retentionHours` | `logs.raw` / `6` / `48` | the pipeline's topic |
| `kafka.retentionHours` / `kafka.heapOpts` / `kafka.clusterId` | `48` / 512 MB heap / fixed ID | broker settings |
| `openobserve.retentionDays` | `7` | how long OpenObserve keeps data (minimum 3); see [Retention](#retention) |
| `openobserve.ingestAllowedUptoHours` | `48` | how old an event may be when it arrives; matches Kafka retention so a long backlog can still be replayed; must not exceed `retentionDays × 24` |
| `openobserve.diskCacheMaxSizeMB` | `512` | local cache |
| `<rustfs\|openobserve\|kafka>.storage` | `5Gi` | PVC size |
| `rustfs.lifecycle.enabled` / `graceDays` | `true` / `7` | bucket rule that expires log objects after `retentionDays + graceDays` (minimum 3) as a backstop |
| `fluentBit.consumer.storage` / `groupId` | `2Gi` / `openobserve-sink` | consumer's on-disk buffer (a PVC) / Kafka consumer group |
| `openobserve.setup.enabled` | `true` | create the dashboard, the alert and its destination on every install/upgrade |
| `openobserve.setup.paymentsErrorRatePct` / `periodMinutes` | `10` / `5` | the payments alert fires when the 5xx rate exceeds this; the window both alerts use |
| `openobserve.setup.errorVolume.enabled` / `threshold` | `true` / `400` | the second alert: fires for any service logging more than `threshold` ERROR lines in the window; disabling it turns the alert off in OpenObserve |
| `openobserve.setup.alertEventsStream` | `alerts_fired` | where fired alerts are written |
| `networkPolicy.enabled` | `true` | pods in the namespace accept traffic only from each other |
| `<component>.resources`, `jobs.*.resources` | see `values.yaml` | requests and limits for every pod |
| `jobs.ttlSecondsAfterFinished` | `3600` | how long finished setup Jobs are kept |

### Credentials

The defaults in `charts/logging/values.yaml` are public, dev-only values. Either override them,
or create your own Secrets and point the chart at them. The chart then renders no Secret of its
own:

| Value | Secret keys it must contain |
|---|---|
| `credentials.rustfs.existingSecret` | `access-key`, `secret-key` |
| `credentials.openobserve.existingSecret` | `ZO_ROOT_USER_EMAIL`, `ZO_ROOT_USER_PASSWORD` |

OpenObserve creates its root user on first start only, so set these before the first install.

### How the charts are put together

- **Fixed resource names**, not prefixed with the release name. DNS names such as
  `kafka-0.kafka-headless.logging.svc`, the PVC names and the queries below depend on them. So,
  one release of each chart per namespace.
- **Setup Jobs.** `kafka-create-topics-<revision>` and `rustfs-create-bucket-<revision>` run on
  every install or upgrade. `openobserve-setup-<hash>` is named by a hash of its files and pod
  spec, so it runs only when the alerts, dashboard or Job change. All are idempotent: the
  OpenObserve objects are updated in place, keeping their IDs, URLs and alert state. On a fresh
  install the app's stream doesn't exist yet (the logging chart goes first), so the Job creates
  it, declaring only the columns the alerts use; OpenObserve rejects alerts on a missing stream.
  - They are regular resources, not Helm hooks: OpenObserve's init container waits for the
    bucket, which a post-install hook would only create after `--wait` gave up.
  - They are labelled `app.kubernetes.io/component=setup-job`.
- **Labels.** Helm's labels (`helm.sh/chart`, `app.kubernetes.io/managed-by`, `…/instance`,
  `…/version`) go on object metadata only. Selectors and pod labels never change, so a chart
  version bump doesn't restart pods.
- **Alert webhook.** OpenObserve's SSRF guard rejects localhost and cluster-internal webhook
  URLs; the chart allows exactly its own Service hostname (`ZO_SSRF_ALLOWED_HOSTS`) so the alert
  can write back into `alerts_fired`.

### Retention

| Layer | Kept for | How |
|---|---|---|
| Kafka `logs.raw` | 48 hours | topic retention; the replay window after an outage |
| OpenObserve | 7 days (`openobserve.retentionDays`) | `ZO_COMPACT_DATA_RETENTION_DAYS`; deletes data and its metadata together |
| RustFS bucket | 14 days (`retentionDays + rustfs.lifecycle.graceDays`) | lifecycle rule on `files/default/logs/` only; a backstop if OpenObserve stops deleting |

- OpenObserve deletes whole UTC days once they are past the retention, in an hourly job, and
  removes the files 2 hours later, so data lives about 7–8 days. It refuses retention below 3
  days, and so does the chart's schema.
- The bucket rule only acts if OpenObserve's own deletion has stopped. OpenObserve's file list
  would then still point at the expired objects, so queries over those days could fail.
  OpenObserve's `_meta` files are never expired.
- The bucket rule counts from each object's write time. A per-stream retention set in the
  OpenObserve UI that is longer than 14 days would lose data to it: raise `graceDays` too.
- The `rustfs-create-bucket-<revision>` Job applies the rule on every install or upgrade;
  `rustfs.lifecycle.enabled=false` removes the bucket's lifecycle configuration.

## What gets logged

| Service | Format | Highlights |
|---|---|---|
| gateway | JSON | proxies `POST /api/orders`; `GET /api/users/{id}` with debug `cache lookup` lines and random 401 `token expired`; `POST /chaos`; built-in traffic generator |
| orders | JSON | `order received` / `confirmed` / `rejected` (warn) / `failed` (error) with `order_id`, `sku`, `qty`, `amount`; `downstream call failed` on network errors; `stock released` when payment fails; `payment refund requested` → `payment refunded` / `refund not needed` / `refund failed` when a charge's outcome is unknown |
| inventory | **plain text** | `… INFO [inventory] trace=… sku=sku-rice qty=2 remaining=198 msg="stock reserved"`; random `out of stock` (409); `reservation released` |
| payments | JSON + stderr | failures are either a WARN `card declined` (402) or a real recovered nil-pointer panic: a Go stack trace on stderr plus an ERROR `payment processor crashed` (502); idempotent `/charge` (`duplicate charge ignored`) and `/refund` (`payment refunded`, `duplicate refund ignored`, `refund not needed`) keyed by `Idempotency-Key` |

Every service:
- writes one access line per request (`method`, `path`, `status`, `duration_ms`); 5xx logs at
  ERROR, 4xx at WARN
- propagates `X-Trace-Id` (the gateway mints it if missing)
- skips logging `GET /healthz`
- drains on SIGTERM

The pipeline then:

- **Collector (DaemonSet):**
  - reads `/var/log/containers`, skipping the `logging` namespace
  - the app-specific steps below apply to `pipeline.appNamespace` (default `kachabazar`)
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
make deploy-app APP_ARGS='--set serviceEnv.payments.ERROR_RATE=0.5'
```

After a minute, run query 4. Each row holds a whole trace, from
`panic: runtime error: invalid memory address …` through `[signal SIGSEGV …]`,
`goroutine N [running]:` and every frame down to `created by …`. With
`kubectl -n kachabazar logs deploy/payments`, the same trace spans ~18 lines.
`TestPanicTraceIsOneGoMultilineEvent` replays Fluent Bit's `go` parser rules against a real trace.

Reset with `make deploy-app`.

### 3. The alerts fire

The chart already created two alerts, both checked every minute over 5 minutes, and a webhook
destination that writes fired alerts into stream `alerts_fired`. Find them under **Alerts** in
OpenObserve:
- **kachabazar-payments-error-rate:** payments' 5xx rate above 10%
- **kachabazar-error-volume:** any service with more than 400 ERROR lines; at default load the
  busiest service (orders) logged about 220 in a test run, and about 720 with payments at 0.4

1. **Trigger:** `make deploy-app APP_ARGS='--set serviceEnv.payments.ERROR_RATE=0.4'` gives
   ~20% 502s (half the failures are 402 declines).
2. **Watch:** within a few minutes an event (`alert`, `stream`, `start_time`, `end_time`, …)
   lands in stream `alerts_fired`, and the dashboard's error-rate panel climbs. In a test run
   the first event arrived about 2.5 minutes after the trigger.
3. **Reset:** `make deploy-app`

The same trigger fires both alerts: raising payments' error rate also raises ERROR lines in
payments and orders. A 10,000-line `make chaos` burst also fires the error-volume alert for the
gateway (5% of burst lines are ERROR). Tune them with `openobserve.setup.paymentsErrorRatePct`,
`openobserve.setup.errorVolume.threshold` and `openobserve.setup.periodMinutes`. The error-volume
threshold is an absolute count, so scale it with the load (`SELF_LOAD_RPS`, replicas, real
traffic).

### 4. Kafka buffers an OpenObserve outage

```sh
make chaos N=50000                                          # note the burst_id
kubectl -n logging scale statefulset/openobserve --replicas=0
make chaos N=50000                                          # second burst while it's down
make lag                                                    # backlog, if the consumer's buffer filled
sleep 60                                                    # let the outage last a while
kubectl -n logging scale statefulset/openobserve --replicas=1   # or: make deploy-logging
kubectl -n logging rollout status statefulset/openobserve
make lag                                                    # LAG back to 0
```

The `kubectl scale` is a temporary change behind Helm's back; the next `make deploy-logging`
sets OpenObserve back to 1 replica anyway.

Then, for each `burst_id`:

```sql
SELECT count(*) AS events, count(DISTINCT seq) AS unique_seq FROM "kachabazar"
WHERE burst_id = '<burst_id>'
```

Expect `unique_seq` = N (nothing lost) and `events` = N + 2 (the `chaos burst started` and
`finished` lines carry the `burst_id` too). Anything above N + 2 is an at-least-once duplicate.

How it survives the outage:
- The consumer retries forever and buffers on a 2 GiB PersistentVolume.
- When that buffer is full, it pauses its Kafka input, and the backlog waits in Kafka (48h).
- Events keep their original `_timestamp`.

Verified on the Helm deployment: two 20,000-line bursts, one sent while OpenObserve was down,
both came back as 20000 / 20002. Small bursts fit in the consumer's buffer, so lag can stay at 0.

## Scaling beyond the lab

What to change for a real deployment, say 100+ services. These are recommendations, not tested
here; names and defaults were checked against the pinned versions.

- **Kafka:**
  - 3 brokers plus a separate 3-node controller quorum (`process.roles=controller`). Kafka's
    docs advise against combined mode in critical deployments; 3 controllers survive 1 failure.
  - Create `logs.raw` with `--replication-factor 3 --config min.insync.replicas=2` (the broker
    default is 1). Drop the chart's `KAFKA_*_REPLICATION_FACTOR` / `*_MIN_ISR` overrides of `1`
    so internal topics get Kafka's defaults (3 / 2). The image maps `KAFKA_*` env vars to
    properties (`.` → `_`, `_` → `__`, `-` → `___`): `KAFKA_MIN_INSYNC_REPLICAS`.
  - Add partitions as throughput grows: consumer parallelism is capped by the partition count.
    Partitions can be added later (`kafka-topics.sh --alter`), never removed.
  - Producer: librdkafka 2.15.0 (bundled in Fluent Bit 5.2.1) defaults to `acks=all`, and Fluent
    Bit doesn't override it, but `enable.idempotence` defaults to `false`. Set
    `rdkafka.request.required.acks: -1` and `rdkafka.enable.idempotence: true` in
    `files/collector.yaml`, so retries neither duplicate nor reorder messages in a partition.
- **Consumers:**
  - Raise the consumer StatefulSet's replicas. Every pod joins group `openobserve-sink` and gets
    its own buffer PVC; pods beyond the partition count sit idle. Give each its own `client_id`.
  - Order holds per partition only. The collector sends no message key, so one container's
    lines already spread over partitions; OpenObserve sorts by `_timestamp` anyway.
  - Each scale change triggers a rebalance (a short pause). Offsets are committed once records
    reach the disk buffer, so scale down only after a pod's buffer drains; otherwise its chunks
    wait on the retained PVC until that pod comes back.
- **OpenObserve cluster mode:** `ZO_LOCAL_MODE=false`, which v1.2.0 accepts only with:
  - NATS as coordinator and queue (`ZO_NATS_ADDR`; `ZO_CLUSTER_COORDINATOR` and
    `ZO_QUEUE_STORE` default to `nats` in cluster mode)
  - Postgres for metadata (`ZO_META_STORE=postgres`, `ZO_META_POSTGRES_DSN`); SQLite is refused
    in cluster mode and MySQL is no longer supported
  - one workload per `ZO_NODE_ROLE` (`router`, `ingester`, `querier`, `compactor`,
    `alertmanager`, an alias of `scheduler`), each scaled on its own

  The lab's brief deliberately left out NATS and Postgres, hence local mode with SQLite.
- **Storage:** RustFS in distributed mode (several nodes and drives, erasure-coded) or a managed
  S3. A single-node, single-drive RustFS can't be expanded in place; migrate through S3. Keep
  tiers apart: Kafka holds raw data for replay (hours to days), OpenObserve holds searchable
  data (`openobserve.retentionDays`, or a per-stream retention), and long-term archives belong
  in a separate bucket with its own lifecycle (see [Retention](#retention)).
- **A central processing stage:** a processor tier (Vector, Logstash or a second Fluent Bit
  tier) consumes `logs.raw` and writes a parsed topic or straight to OpenObserve. Parsing and
  enrichment rules then ship without rolling the DaemonSet on every node, and after a parsing
  fix you replay `logs.raw` from Kafka's retention. The collector shrinks to tail, CRI parsing,
  stack-trace joining (one trace's lines can land on different partitions) and minimal
  metadata. The lab's brief excluded Vector and Logstash, which is why the collector parses today.
- **Security:** TLS and SASL on Kafka, TLS in front of OpenObserve, and an ingest-only user
  instead of root for the consumer and the alert webhook (see
  [Known limitations](#known-limitations)).

## Known limitations

- **Collector to Kafka is not fully durable.** Fluent Bit's Kafka output treats a chunk as
  delivered once librdkafka has queued it.
  - Queued messages never time out, so they survive Kafka outages.
  - The queue is capped at 16 MiB; beyond that, the backlog stays in Fluent Bit's disk buffer.
  - Messages still in that in-memory queue are lost if a collector pod is killed.
- **Refunds rely on in-memory state.** When a charge's outcome is unknown (the caller went away
  mid-request), orders releases the stock and asks payments to refund, keyed by the order's
  `Idempotency-Key`.
  - Charge and refund records live only in each payments pod's memory, capped at 10,000 keys.
    A restart, reschedule or eviction loses them, and a refund then answers `refund not
    needed` for a charge that was really captured.
  - `sessionAffinity: ClientIP` pins each orders pod to one payments pod only while both pods
    live and the affinity timeout (3h) holds. A refund that lands on the other pod, or that
    fails itself (`refund failed`), leaves the customer charged.
  - A real system needs a durable, shared idempotency store plus reconciliation of
    `payment captured` against confirmed orders.
- **Lab-grade security.** NetworkPolicies limit who can talk to whom, but all traffic inside the
  cluster is plaintext (no TLS), and the collector runs as root (read-only root filesystem, no
  capabilities) to read the root-owned container log files. The alert's webhook destination
  stores OpenObserve's root credentials; a real setup would give it an ingest-only user.
- **Single replicas in the pipeline.** Kafka, OpenObserve, RustFS and the consumer run one pod
  each, so they have no PodDisruptionBudgets; draining a node pauses them (Kafka and the
  consumer's PersistentVolume buffer hold the data meanwhile).

## Troubleshooting

- **Nothing in OpenObserve?** Check each hop in order:
  1. `kubectl -n logging logs ds/fluent-bit`
  2. `make lag`
  3. `kubectl -n logging logs sts/fluent-bit-consumer`
  4. `kubectl -n logging logs openobserve-0`

  Pods in the `logging` namespace are never shipped, so read their logs with `kubectl`.
- **`make deploy-*` times out:** run `helm status <release> -n <namespace>` and `make status`.
  The setup Jobs (`kubectl -n logging get jobs -l app.kubernetes.io/component=setup-job`) must
  complete before OpenObserve gets ready.
- **`make chaos` returns 429:** each gateway pod runs at most 2 bursts at a time. Wait for a
  `chaos burst finished` line.
- **`make e2e` fails on the outage test:** another burst may still be running (429), or
  OpenObserve took longer than 5 minutes to catch up; check `make lag` and rerun.
- **Very large bursts:** hundreds of thousands of lines can outrun kubelet log rotation (the
  kind config raises it to 50Mi). Throttle with `RPS`, e.g. `make chaos N=500000 RPS=5000`
  (valid range 0.01 to 1,000,000).

## Automated checks

| Command | Checks |
|---|---|
| `make test` | gofmt, `go vet`, unit tests with the race detector |
| `make lint` | `helm lint` (including the values schemas) and kubeconform on both charts |
| `make e2e` | against the running cluster, ~2–3 min; changes nothing but a temporary OpenObserve outage |

`make e2e` runs the Go tests in `e2e/` (build tag `e2e`):
- a trace reaches all four services
- payments stack traces arrive whole, with no fragments
- two chaos bursts, one sent while OpenObserve is scaled to 0, arrive complete
- the NetworkPolicies allow and block what they should

Dependabot (`.github/dependabot.yml`) proposes weekly, grouped updates for the base images, the
kind node image, the images pinned in both charts, and Go.

## Repository layout

```
cmd/kachabazar/main.go    single binary; SERVICE=gateway|orders|inventory|payments
internal/config           env parsing and validation
internal/logx             JSON (trace_id, stable types) and plain-text slog handlers
internal/httpx            access-log/trace middleware, trace-forwarding HTTP client
internal/fault            ERROR_RATE / LATENCY_MS injection
internal/shop             the four services (incl. idempotent payments and refunds)
e2e/                      end-to-end tests (make e2e)
charts/kachabazar         Helm chart: the four services
charts/logging            Helm chart: Fluent Bit, Kafka, OpenObserve, RustFS
  files/                  Fluent Bit collector and consumer configs
  files/openobserve/      alert, destination, template, dashboard spec and the setup script
deploy/kind-config.yaml   kind cluster (larger container log rotation for bursts)
.github/dependabot.yml    weekly dependency updates
```
