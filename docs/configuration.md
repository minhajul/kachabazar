# Configuration reference

What to change where, and how the manifests fit together. For a quick start, see the
[README](../README.md).

## Changing something

Edit the manifest and run `make deploy-app` or `make deploy-logging`; `kubectl kustomize
deploy/app` prints the result first, and `make lint` validates it. For a variant you want to
switch to and back from, add an overlay next to
[`payments-errors`](../deploy/overlays/payments-errors/kustomization.yaml):

```sh
make deploy-app APP_DIR=deploy/overlays/payments-errors   # payments fails 40% of the time
make deploy-app                                           # back to the defaults
```

`LOGGING_DIR` does the same for `make deploy-logging`. Without `make`, `kubectl apply -k
deploy/app` works too, but uses the image `kachabazar:dev`; `make` substitutes the git-commit tag
it loaded.

`kubectl apply` never deletes what you remove or rename in the manifests: use `kubectl delete`,
or `make down` for a fresh cluster. `kubectl delete -k deploy/logging` removes that half,
including its namespace and data.

## The app: `deploy/app`

| What | Default | Where |
|---|---|---|
| `ERROR_RATE`, all services (see below) | `0.05` | `kustomization.yaml` |
| `LATENCY_MS`: simulated processing time | `200` | `kustomization.yaml` |
| `LOG_LEVEL`; `debug` adds cache and stock lookups | `info` | `kustomization.yaml` |
| Any of these for one service | unset | `env` in `<service>.yaml`, which wins over the shared value |
| `SELF_LOAD_RPS`: requests/s each gateway pod generates | `5` | `gateway.yaml` |
| Replicas, resources, probes, security context, drain time | 2 replicas, 20m/16Mi requests, 200m/64Mi limits, 5s sleep within a 20s grace period | `deployment-defaults.yaml`, a patch applied to all four Deployments; the memory limit also sets `GOMEMLIMIT` |
| Callers a service admits | anyone → gateway → orders → inventory and payments | NetworkPolicy in `<service>.yaml` |
| Pods kept up while a node drains | 1 per service | PodDisruptionBudget in `<service>.yaml` |

A new service needs its own file, listed under `resources` in `kustomization.yaml`; the shared
patch and labels apply to it automatically. Without a NetworkPolicy of its own it accepts no
traffic.

`ERROR_RATE` is the probability of each service's own failure mode:

| Service | Failure mode |
|---|---|
| gateway | 401 on user lookups |
| orders | 500 `db_write_timeout` |
| inventory | 409 out of stock |
| payments | 402 decline or 502 crash, 50/50 |

## The pipeline: `deploy/logging`

| What | Default | Where |
|---|---|---|
| Image tags | see the README | `image:` in each manifest; Fluent Bit, Kafka, s5cmd and curl appear twice |
| Resources, PVC sizes | 5Gi each, 2Gi for the consumer's buffer | each component's manifest |
| Log collection, parsing, stack-trace joining | | `files/collector.yaml` |
| Consumer group, routing to streams | `openobserve-sink`; `kachabazar` / `kubernetes` | `files/consumer.yaml` |
| Topic partitions and retention | 6, 48 hours | `kafka-create-topics-job.yaml`; only applied when the topic is created |
| Broker heap, default retention | 512 MB, 48 hours | `kafka.yaml` |
| OpenObserve retention, oldest event accepted, disk cache | 7 days, 48 hours, 512 MB | `openobserve.yaml`; see [Retention](#retention) |
| Payments alert | 5xx rate above 10% over 5 minutes | `files/openobserve/alert.json` |
| Error-volume alert | 400 ERROR lines per service in 5 minutes | `files/openobserve/alert-errors.json`; `"enabled": false` turns it off |
| Stream fired alerts are written to | `alerts_fired` | `files/openobserve/destination.json` |
| Dashboard | | `files/openobserve/dashboard.json` (OpenObserve's own format) |

Some values appear in several files. To find them all before changing one, search for it:
`grep -rn logs.raw deploy/logging`. The same goes for the namespaces, the streams and the bucket.

## Credentials

The defaults in `deploy/logging/secrets.yaml` are public, dev-only values. Change them there, or
drop the file from `kustomization.yaml` and create Secrets with the same names and keys yourself:

| Secret | Keys |
|---|---|
| `rustfs-credentials` | `access-key`, `secret-key` |
| `openobserve-root` | `ZO_ROOT_USER_EMAIL`, `ZO_ROOT_USER_PASSWORD` |

OpenObserve creates its root user on first start only, so set these before the first deploy.
Changing a Secret later doesn't restart the pods that use it.

## How the manifests fit together

- **ConfigMaps are generated**, with a hash of their content in the name, so changing a setting or
  a file rolls exactly the pods that use it. Old versions stay behind until you delete them.
- **Setup Jobs** (label `app.kubernetes.io/component=setup-job`) create the topic, the bucket and
  its lifecycle rule, and OpenObserve's stream, alerts and dashboard. Jobs are immutable, so
  `make deploy-logging` deletes them and runs them again; all three are idempotent.
  `openobserve-setup` updates objects in place, keeping their IDs, URLs and alert state, but
  overwrites edits made to them in the UI.
- **Startup order.** OpenObserve's init container waits for the bucket, and the Jobs wait for the
  service they configure, so everything can be applied at once.
- **Alert webhook.** OpenObserve's SSRF guard rejects cluster-internal webhook URLs;
  `ZO_SSRF_ALLOWED_HOSTS` allows exactly its own Service hostname so alerts can write back into
  `alerts_fired`.

## Retention

| Layer | Kept for | How |
|---|---|---|
| Kafka `logs.raw` | 48 hours | `retention.ms` in `kafka-create-topics-job.yaml`, set when the topic is created; the replay window after an outage |
| OpenObserve | 7 days | `ZO_COMPACT_DATA_RETENTION_DAYS` in `openobserve.yaml`; deletes data and metadata together |
| RustFS bucket | 14 days (OpenObserve's 7 + 7 of grace) | lifecycle rule in `rustfs-create-bucket-job.yaml` on `files/default/logs/` only; a backstop if OpenObserve stops deleting |

- OpenObserve deletes whole UTC days past the retention in an hourly job and removes the files
  2 hours later, so data lives about 7–8 days. It refuses retention below 3 days.
- The bucket rule only matters if OpenObserve's own deletion has stopped. Its file list would
  then still point at the expired objects, so queries over those days could fail. `_meta` files
  are never expired.
- The bucket rule counts from each object's write time: a per-stream retention set in the
  OpenObserve UI longer than 14 days would lose data to it, so raise the bucket rule too.
- `rustfs-create-bucket` applies the rule on every deploy. Nothing keeps the two numbers in step:
  change OpenObserve's retention and the bucket rule together. Keep OpenObserve's retention at or
  above `ZO_INGEST_ALLOWED_UPTO` (48 hours), or late events are deleted right after ingestion.
