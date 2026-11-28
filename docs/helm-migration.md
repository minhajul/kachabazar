# Kustomize → Helm migration

Working notes for moving `deploy/app` and `deploy/logging` (Kustomize) to Helm charts.
Deleted, and folded into the README, once the migration is finished (phase 8).

## Phase 0: decisions

| Topic | Decision |
|---|---|
| Helm | v4 CLI (v4.3.2 tested); charts use `apiVersion: v2` |
| Charts | `charts/kachabazar` (namespace `kachabazar`) and `charts/logging` (namespace `logging`), released separately |
| Namespaces | not templated; `helm upgrade --install -n <ns> --create-namespace` |
| Resource names | **fixed, identical to today** (not prefixed with the release name). DNS names (`kafka-0.kafka-headless.logging.svc…`, `openobserve.logging.svc`), PVC names and the README queries depend on them. One release per namespace. |
| Namespace field | every namespaced object sets `namespace: {{ .Release.Namespace }}` |
| Labels | keep every existing label; add Helm's standard `helm.sh/chart`, `app.kubernetes.io/managed-by`, `app.kubernetes.io/instance` to `metadata.labels` only. Selectors stay exactly as they are (they are immutable). |
| Images | `values.yaml` holds each image's `repository` and `tag`, pinned to today's versions |
| Config changes | a `checksum/config` pod annotation replaces Kustomize's ConfigMap hash suffixes, so edits roll the pods (this now also covers the Fluent Bit configs, which Kustomize never rolled) |
| Secrets | dev defaults in values, plus `existingSecret` to use a secret created outside Helm |
| One-off Jobs | regular resources named `<job>-{{ .Release.Revision }}` with `ttlSecondsAfterFinished`, **not** Helm hooks. A post-install hook would deadlock `helm --wait`: OpenObserve's init container waits for the bucket that the hook creates. Revision suffixes also solve "Jobs are immutable" on upgrade. |
| Kustomize | `deploy/app` and `deploy/logging` stay until phase 7 passes |

## Phases

1. **Baseline:** `hack/baseline/*.yaml` is `kubectl kustomize` output at the start of the
   migration. `hack/compare-render.py` diffs a Helm render against it, ignoring only the
   differences listed in its docstring.
2. **Port 1:1:** templates reproduce the baseline (`compare-render.py` prints "equivalent").
3. **Values:** parameterise images, knobs, resources, storage and credentials; the four app
   Deployments become one template looping over a `services` list.
4. **Jobs:** revision-suffixed Jobs (see the table above).
5. **Makefile:** `deploy-*` use `helm upgrade --install`; `lint` adds `helm lint` and
   kubeconform on `helm template`.
6. **Cutover:** fresh kind cluster (`make clean && make up`).
7. **Verify:** trace across 4 services, stack trace = 1 event, no loss through an
   OpenObserve outage, parquet in RustFS.
8. **Cleanup:** remove `deploy/app`, `deploy/logging`, `hack/` and this file; update the README.

Checks for every chart change:

```sh
helm lint charts/<chart>
helm template <release> charts/<chart> -n <ns> | kubeconform -strict -summary -
hack/compare-render.py hack/baseline/<app|logging>.yaml <(helm template <release> charts/<chart> -n <ns>)
```
