# Configuration reference

How to change the two charts, what every value does, and how the charts are built. For a quick
start, see the [README](../README.md).

## Overriding values

`make deploy-*` always starts from the chart's `values.yaml` (`--reset-values`), so an override
in `APP_ARGS` / `LOGGING_ARGS` lasts until the next plain deploy:

```sh
make deploy-app APP_ARGS='--set config.errorRate=0.2'                  # all services
make deploy-app APP_ARGS='--set serviceEnv.payments.ERROR_RATE=0.4'    # one service
make deploy-app APP_ARGS='-f my-values.yaml'                           # your own values file
make deploy-app                                                        # back to the defaults
```

Both charts ship a `values.schema.json`, so a misspelt key (`serviceEnv.paymnets`) or an invalid
value makes `helm` fail instead of being silently ignored. A config change rolls the affected
pods automatically (`checksum/config` annotations). Plain Helm works too; pass
`--set-string image.tag=<tag>` for an image you loaded yourself:

```sh
helm upgrade --install kachabazar charts/kachabazar -n kachabazar --create-namespace -f my-values.yaml
helm list -A
helm uninstall kachabazar -n kachabazar
```

## `charts/kachabazar` values

| Key | Default | Meaning |
|---|---|---|
| `config.errorRate` | `"0.05"` | `ERROR_RATE` for all services (see below) |
| `config.latencyMs` | `"200"` | `LATENCY_MS`: simulated processing time |
| `config.logLevel` | `info` | `LOG_LEVEL`; `debug` adds cache and stock lookups |
| `serviceEnv.<service>.<VAR>` | `{}` | per-service env overrides, e.g. `serviceEnv.gateway.SELF_LOAD_RPS=20` |
| `services` | gateway, orders, inventory, payments | one Deployment + Service each; `env` (gateway: `SELF_LOAD_RPS: "5"`), `ingressFrom` (callers its NetworkPolicy admits), `sessionAffinity` (payments: `ClientIP`) |
| `replicas` | `2` | per service, spread across nodes |
| `resources` | 20m/16Mi requests, 200m/64Mi limits | per pod; the memory limit also sets `GOMEMLIMIT` |
| `image.repository` / `tag` / `pullPolicy` | `kachabazar` / `dev` / `IfNotPresent` | `make` passes the git-commit tag it loaded |
| `preStopSleepSeconds` / `terminationGracePeriodSeconds` | `5` / `20` | drain time on rollouts; the sleep must stay below the grace period |
| `podDisruptionBudget.enabled` / `minAvailable` | `true` / `1` | one PDB per service |
| `networkPolicy.enabled` | `true` | deny all ingress, then admit each service's `ingressFrom` |

Default `ingressFrom`: anyone (`"*"`) → gateway → orders → inventory and payments. A service
without `ingressFrom` accepts no traffic.

`ERROR_RATE` is the probability of each service's own failure mode:

| Service | Failure mode |
|---|---|
| gateway | 401 on user lookups |
| orders | 500 `db_write_timeout` |
| inventory | 409 out of stock |
| payments | 402 decline or 502 crash, 50/50 |

## `charts/logging` values

| Key | Default | Meaning |
|---|---|---|
| `images.<kafka\|fluentBit\|openobserve\|rustfs\|s5cmd\|curl>` | see the README | `repository` and `tag` of every third-party image |
| `pipeline.appNamespace` | `kachabazar` | namespace whose logs get JSON lifting, stack-trace joining and their own stream |
| `pipeline.appStream` / `defaultStream` | `kachabazar` / `kubernetes` | OpenObserve streams for that namespace / everything else |
| `clusterDomain` | `cluster.local` | used in every in-cluster address |
| `credentials.*` | dev values | see [Credentials](#credentials) |
| `s3.bucket` / `s3.region` | `openobserve` / `us-east-1` | where OpenObserve stores its data |
| `kafka.topic.name` / `partitions` / `retentionHours` | `logs.raw` / `6` / `48` | the pipeline's topic |
| `kafka.retentionHours` / `heapOpts` / `clusterId` | `48` / 512 MB heap / fixed ID | broker settings |
| `openobserve.retentionDays` | `7` | how long OpenObserve keeps data (minimum 3); see [Retention](#retention) |
| `openobserve.ingestAllowedUptoHours` | `48` | oldest event accepted; matches Kafka retention so a backlog can be replayed; at most `retentionDays × 24` |
| `openobserve.diskCacheMaxSizeMB` | `512` | local cache |
| `<rustfs\|openobserve\|kafka>.storage` | `5Gi` | PVC size |
| `rustfs.lifecycle.enabled` / `graceDays` | `true` / `7` | expire log objects after `retentionDays + graceDays` as a backstop |
| `fluentBit.consumer.storage` / `groupId` | `2Gi` / `openobserve-sink` | consumer's on-disk buffer / Kafka consumer group |
| `openobserve.setup.enabled` | `true` | create the dashboard, alerts and destination on every install/upgrade |
| `openobserve.setup.paymentsErrorRatePct` / `periodMinutes` | `10` / `5` | payments 5xx threshold; the window both alerts use |
| `openobserve.setup.errorVolume.enabled` / `threshold` | `true` / `400` | ERROR lines per service per window; `false` turns the alert off in OpenObserve |
| `openobserve.setup.alertEventsStream` | `alerts_fired` | where fired alerts are written |
| `networkPolicy.enabled` | `true` | pods in the namespace accept traffic only from each other |
| `<component>.resources`, `jobs.*.resources` | see `values.yaml` | requests and limits for every pod |
| `jobs.ttlSecondsAfterFinished` | `3600` | how long finished setup Jobs are kept |

## Credentials

The defaults in `charts/logging/values.yaml` are public, dev-only values. Override them, or
create your own Secrets and point the chart at them; the chart then renders no Secret of its own:

| Value | Secret keys it must contain |
|---|---|
| `credentials.rustfs.existingSecret` | `access-key`, `secret-key` |
| `credentials.openobserve.existingSecret` | `ZO_ROOT_USER_EMAIL`, `ZO_ROOT_USER_PASSWORD` |

OpenObserve creates its root user on first start only, so set these before the first install.

## How the charts are put together

- **Fixed resource names**, not prefixed with the release name: DNS names such as
  `kafka-0.kafka-headless.logging.svc`, the PVC names and the example queries depend on them. So,
  one release of each chart per namespace.
- **Setup Jobs** (label `app.kubernetes.io/component=setup-job`), all idempotent:
  - `kafka-create-topics-<revision>` and `rustfs-create-bucket-<revision>` run on every install
    or upgrade.
  - `openobserve-setup-<hash>` is named by a hash of its files and pod spec, so it runs only
    when the alerts, dashboard or Job change. It updates OpenObserve objects in place, keeping
    their IDs, URLs and alert state. On a fresh install it first creates the app's stream,
    because OpenObserve rejects alerts on a missing stream.
  - They are regular resources, not Helm hooks: OpenObserve's init container waits for the
    bucket, which a post-install hook would only create after `--wait` gave up.
- **Labels.** Helm's labels (`helm.sh/chart`, `app.kubernetes.io/managed-by`, `…/instance`,
  `…/version`) go on object metadata only, so a chart version bump doesn't restart pods.
- **Alert webhook.** OpenObserve's SSRF guard rejects cluster-internal webhook URLs; the chart
  allows exactly its own Service hostname (`ZO_SSRF_ALLOWED_HOSTS`) so alerts can write back
  into `alerts_fired`.

## Retention

| Layer | Kept for | How |
|---|---|---|
| Kafka `logs.raw` | 48 hours | topic retention; the replay window after an outage |
| OpenObserve | 7 days (`openobserve.retentionDays`) | `ZO_COMPACT_DATA_RETENTION_DAYS`; deletes data and metadata together |
| RustFS bucket | 14 days (`retentionDays + rustfs.lifecycle.graceDays`) | lifecycle rule on `files/default/logs/` only; a backstop if OpenObserve stops deleting |

- OpenObserve deletes whole UTC days past the retention in an hourly job and removes the files
  2 hours later, so data lives about 7–8 days. It refuses retention below 3 days, and so does
  the schema.
- The bucket rule only matters if OpenObserve's own deletion has stopped. Its file list would
  then still point at the expired objects, so queries over those days could fail. `_meta` files
  are never expired.
- The bucket rule counts from each object's write time: a per-stream retention set in the
  OpenObserve UI longer than 14 days would lose data to it, so raise `graceDays` too.
- `rustfs-create-bucket-<revision>` applies the rule on every install or upgrade;
  `rustfs.lifecycle.enabled=false` removes it.
