# swiss

[![publish](https://github.com/modelsphere/swiss/actions/workflows/publish.yml/badge.svg)](https://github.com/modelsphere/swiss/actions/workflows/publish.yml)
[![version](https://img.shields.io/badge/dynamic/yaml?url=https%3A%2F%2Fraw.githubusercontent.com%2Fmodelsphere%2Fswiss%2Fmaster%2Fhelm%2Fswiss%2FChart.yaml&query=%24.appVersion&label=version&color=blue)](helm/swiss/Chart.yaml)
[![image](https://img.shields.io/badge/image-ghcr.io%2Fmodelsphere%2Fswissd-2496ED?logo=docker&logoColor=white)](https://github.com/modelsphere/swiss/pkgs/container/swissd)
[![docker hub](https://img.shields.io/badge/docker%20hub-4pdosc%2Fswissd-2496ED?logo=docker&logoColor=white)](https://hub.docker.com/r/4pdosc/swissd)
[![chart](https://img.shields.io/badge/chart-oci%3A%2F%2Fghcr.io%2Fmodelsphere%2Fcharts%2Fswiss-0F1689?logo=helm&logoColor=white)](https://github.com/modelsphere/swiss/pkgs/container/charts%2Fswiss)
[![catalog](https://img.shields.io/badge/catalog-modelsphere.github.io%2Fmodel--catalog-6E40C9)](https://modelsphere.github.io/model-catalog/)
[![go](https://img.shields.io/github/go-mod/go-version/modelsphere/swiss/master?logo=go)](go.mod)
[![license](https://img.shields.io/github/license/modelsphere/swiss)](LICENSE)
[![stars](https://img.shields.io/github/stars/modelsphere/swiss?style=flat&logo=github)](https://github.com/modelsphere/swiss/stargazers)

A deploy control plane for the sglang and vllm charts. Design and rationale:
[`docs/architecture.md`](docs/architecture.md). Building and testing: [`DEVELOPMENT.md`](DEVELOPMENT.md).

## Scope

`swiss` (`swissd`) is a single-cluster deploy control plane for inference releases.

### What swiss does

- **Catalog & plan composition:** Reads configured model catalogs (v1/v2), resolves model versions, variants and chart versions against the cluster's site profile and GPU inventory, and composes layered deployment plans (`defaults`, `catalog`, `site`, `derived`, `form`, `edit`, `autoscale`).
- **Release lifecycle (`helm` and `llmsvc`):** Diffs, installs, upgrades, rolls back and uninstalls releases through Helm/helmfile or `LLMService` CRs (reconciled by `llm-operator`), with generation/revision concurrency locks, observed-identity (`uid`/`resourceVersion`) delete preconditions, plan history and an audit log.
- **Status, observability & PD autoscaling:** Serves deployment lists, release status (pods, routes, drift, operator phases), node GPU inventory, and drives the disaggregated PD autoscale loop against an external decision server.
- **Generic extension boundary:** Reads arbitrary layers from `LLMService.spec.layers` without blocking unknown layers; preserves existing non-Swiss layers and `swiss.modelsphere.dev/ext.*` annotations untouched when updating an `LLMService`; and passes opaque `swiss.modelsphere.dev/ext.*` annotations through on deployment and status responses for external plugins.

### What swiss does not do

- **No experiment, canary or traffic-splitting semantics:** Does not interpret `LLMCanary` CRs, ownership, assignment, arm roles or experiment policies. Higher-level workflows live in dedicated operators and plugins (e.g. `llm-canary-operator`, `console-canary-plugin`).
- **No third-party layer authoring or CRD reconciliation:** Swiss's compose/write path authors only Swiss's own 7 layers (`defaults` through `autoscale`) and does not manage or reconcile external controllers' resources.
- **No raw Kubernetes metadata proxy:** Does not dump arbitrary Kubernetes `labels`, `annotations` or `ownerReferences` on its HTTP API — only Swiss's domain fields and opaque `swiss.modelsphere.dev/ext.*` extension annotations.
- **No multi-cluster control plane:** Each `swissd` instance manages only the cluster it runs in.

## Configure

Found via `--config`, `$SWISS_CONFIG`, `./swiss.yaml`, `~/.config/swiss/swiss.yaml`.

```yaml
catalog: https://modelsphere.github.io/model-catalog/   # the default when left out
cluster:
  name: prod
  profile:
    file: ./examples/site-prod.yaml   # or configMap: swiss/site-profile
server:
  addr: ":8080"
  allowDeploy: false
```

## Server

```sh
cd web && npm install && npm run build && cd ..
go build -o swissd ./cmd/swissd
./swissd --config examples/swiss.yaml
```

```
POST /api/login /api/logout        GET /api/session      (open)
GET  /api/cluster /api/sites /api/catalog /api/catalog/{model}
GET  /api/releases /api/nodes /api/deployments /api/runs
PUT  /api/profile
POST /api/plans /api/diff /api/apply /api/install     (allowDeploy only)
```

`applyWith` on the site profile chooses the backend for a new install: `helm` (the default when the field is omitted) or `llmsvc` when the LLMService CRD is served. A release already in the cluster stays on the backend that owns it. `llmsvc` requires the plan's `source.schema` to be v2; empty means v1 and is rejected with 400 and nothing is written. Helm accepts v1 and v2. See [docs/architecture.md](docs/architecture.md).

## Deploy

CI publishes the image to `ghcr.io/modelsphere/swissd` and
`4pdosc/swissd` on Docker Hub, and the chart to
`oci://ghcr.io/modelsphere/charts/swiss`, at one version. The OCI chart pulls the
GHCR image; charts in the [modelsphere helm repo](https://github.com/modelsphere/helm-charts)
are the other channel and pull from Docker Hub.

```sh
helm install swiss oci://ghcr.io/modelsphere/charts/swiss -n swiss --create-namespace \
  --set 'rbac.namespaces={models,kimi}'
```

From a checkout:

```sh
docker build -t ghcr.io/modelsphere/swissd:$(./hack/bump.sh) .
helm install swiss ./helm/swiss -n swiss --create-namespace \
  --set 'rbac.namespaces={models,kimi}'
```

`rbac.namespaces` is rendered into both the Roles and `cluster.namespaces`, so
swissd lists only namespaces it was granted — a Role cannot authorise a
cluster-wide list. `rbac.scope: cluster` drops the list and reads everything.
`rbac.applyWith` is `helm` (today's grant), `both` (that grant plus
LLMService), or `llmsvc` (LLMService writes and the read grants, without Secret,
Role or workload writes). Anything else is refused. The new-install backend is
`applyWith` on the site profile, which an operator edits without a helm upgrade.

Deploy mode recommends a volume, and runs one replica. The database holds the
audit log (who applied or upgraded what, with the output) and the stored plans
(the release -> plan history used to roll back or revert to an earlier plan).
Neither is cluster state: each applied plan is also written beside its release,
so what is deployed stays visible and upgradable without the database. The chart
defaults to a PVC. With persistence off and no existingClaim, the database is an
emptyDir, and a pod restart or reschedule loses it. Use a volume in production.
One replica either way: sqlite is a single writer.

One instance per cluster, inside the cluster it manages. Read the RBAC section of
the design doc before installing: `rbac.scope` decides whether swissd can read
every Secret in the cluster.

## End-to-end test

`make test-e2e` builds swissd, installs it on a kind cluster with llm-operator
and the CRDs the vllm chart renders, and deploys the catalog's CPU-only `mock-llm`
through both backends. Needs Go, docker, kind, kubectl and helm; no GPU.

```sh
make test-e2e                  # KEEP_CLUSTER=1 to leave the cluster up
make test-e2e E2E_ARGS='-ginkgo.label-filter=helm'
```

What is real and what is mocked, and every setting: [docs/e2e.md](docs/e2e.md).
