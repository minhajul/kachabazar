# Beyond the lab

What the lab leaves out on purpose, and what to change for a real deployment. For a quick start,
see the [README](../README.md).

## Known limitations

- **Collector to Kafka is not fully durable.** Fluent Bit's Kafka output treats a chunk as
  delivered once librdkafka has queued it. Queued messages never time out, so they survive Kafka
  outages, and the queue is capped at 16 MiB (the rest waits in Fluent Bit's disk buffer). But
  messages in that in-memory queue are lost if a collector pod is killed.
- **Refunds rely on in-memory state.** When a charge's outcome is unknown (the caller went away
  mid-request), orders releases the stock and asks payments to refund, keyed by the order's
  `Idempotency-Key`.
  - Charge and refund records live only in each payments pod's memory, capped at 10,000 keys.
    After a restart or eviction a refund answers `refund not needed` for a charge that was
    really captured.
  - `sessionAffinity: ClientIP` pins each orders pod to one payments pod only while both live
    and the 3h affinity timeout holds. A refund that lands on the other pod, or fails itself
    (`refund failed`), leaves the customer charged.
  - A real system needs a durable, shared idempotency store plus reconciliation of
    `payment captured` against confirmed orders.
- **Lab-grade security.** NetworkPolicies limit who can talk to whom, but traffic inside the
  cluster is plaintext, and the collector runs as root (read-only root filesystem, no
  capabilities) to read root-owned container log files. The alert's webhook destination stores
  OpenObserve's root credentials.
- **Single replicas in the pipeline.** Kafka, OpenObserve, RustFS and the consumer run one pod
  each, without PodDisruptionBudgets; draining a node pauses them while Kafka and the consumer's
  buffer hold the data.

## Scaling beyond the lab

Recommendations for, say, 100+ services. They are not tested here; names and defaults were
checked against the pinned versions.

- **Kafka:**
  - 3 brokers plus a separate 3-node controller quorum (`process.roles=controller`). Kafka's
    docs advise against combined mode in critical deployments; 3 controllers survive 1 failure.
  - Create `logs.raw` with `--replication-factor 3 --config min.insync.replicas=2`. Drop the
    `KAFKA_*_REPLICATION_FACTOR` / `*_MIN_ISR` overrides of `1` in `kafka.yaml` so
    internal topics get Kafka's defaults (3 / 2). The image maps env vars to properties
    (`.` → `_`, `_` → `__`, `-` → `___`), e.g. `KAFKA_MIN_INSYNC_REPLICAS`.
  - Consumer parallelism is capped by the partition count. Partitions can be added later
    (`kafka-topics.sh --alter`), never removed.
  - Producer: librdkafka 2.15.0 (in Fluent Bit 5.2.1) defaults to `acks=all`, but
    `enable.idempotence` to `false`. Set `rdkafka.request.required.acks: -1` and
    `rdkafka.enable.idempotence: true` in `deploy/logging/files/collector.yaml`, so retries
    neither duplicate nor reorder messages in a partition.
- **Consumers:**
  - Raise the consumer StatefulSet's replicas. Each pod joins group `openobserve-sink` with its
    own buffer PVC; pods beyond the partition count sit idle. Give each its own `client_id`.
  - Order holds per partition only. The collector sends no message key, so one container's
    lines already spread over partitions; OpenObserve sorts by `_timestamp` anyway.
  - Each scale change triggers a short rebalance. Offsets are committed once records reach the
    disk buffer, so scale down only after a pod's buffer drains, or its chunks wait on the
    retained PVC until that pod returns.
- **OpenObserve cluster mode:** `ZO_LOCAL_MODE=false`, which v1.2.0 accepts only with:
  - NATS as coordinator and queue (`ZO_NATS_ADDR`)
  - Postgres for metadata (`ZO_META_STORE=postgres`, `ZO_META_POSTGRES_DSN`); SQLite is refused
    in cluster mode and MySQL is no longer supported
  - one workload per `ZO_NODE_ROLE` (`router`, `ingester`, `querier`, `compactor`,
    `alertmanager`), each scaled on its own

  The lab's brief left out NATS and Postgres, hence local mode with SQLite.
- **Storage:** RustFS in distributed mode (several nodes and drives, erasure-coded) or a managed
  S3; a single-drive RustFS can't be expanded in place. Keep tiers apart: Kafka holds raw data
  for replay (hours to days), OpenObserve holds searchable data
  (`ZO_COMPACT_DATA_RETENTION_DAYS`), and long-term archives belong in a
  separate bucket with its own lifecycle.
- **A central processing stage:** a processor tier (Vector, Logstash or a second Fluent Bit
  tier) consumes `logs.raw` and writes a parsed topic or straight to OpenObserve. Parsing rules
  then ship without rolling the DaemonSet, and after a parsing fix you replay `logs.raw`. The
  collector shrinks to tailing, CRI parsing, stack-trace joining and minimal metadata. The lab's
  brief excluded Vector and Logstash, which is why the collector parses today.
- **Security:** TLS and SASL on Kafka, TLS in front of OpenObserve, and an ingest-only user
  instead of root for the consumer and the alert webhook.
