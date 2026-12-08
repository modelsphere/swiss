# Swiss architecture

Swiss is a deploy control plane for the sglang and vllm charts. It composes a
model release from a public catalog, a site profile and deploy-time settings,
then hands it to helm. It feeds the existing charts, `helmfile.yaml` and the
`Makefile` targets rather than replacing them.

- **Built:** the catalog, `swiss` (CLI), `swissd` (HTTP server with an embedded
  web UI, write path behind `server.allowDeploy`).
- **Not built:** preflight, `emit`, auth.

## Components

| piece | artifact | runtime |
| --- | --- | --- |
| **swiss-catalog** | published static files, data only | none |
| **core** | Go module, `internal/` | library |
| **`swiss`** | binary | CLI, stateless |
| **`swissd`** | binary | HTTP server |
| **web UI** | React + TypeScript | embedded into `swissd` |

Three things are deployed: the catalog, `swissd`, and the engine charts in the
helm repo (`https://modelsphere.github.io/helm-charts` by default). The catalog
is its own project: [model-catalog](https://github.com/modelsphere/model-catalog).

```mermaid
flowchart LR
  catalog[(swiss-catalog)] --> core
  profile[(site profile)] --> core
  cli[swiss CLI] --> core
  ui[web UI] --> swissd --> core
  core[core: compose, diff, apply] --> helm[helm / helmfile]
  core --> llmsvc[LLMService]
  helm --> charts[sglang / vllm charts]
```

## Layers

Composition is a few inputs with key sets and strict precedence. Later layer overrides.

| layer | owns |
| --- | --- |
| helm chart defaults | things defaults in sglang/vllm chart values.yaml |
| **site defaults** (`defaults`) | the site's preferences, config it in `defaults.features` in the profile, the `cart`, `serviceMonitor`, `sloRequirement` and `scaler` `enabled` flags, unset on |
| **catalog variant** | model deployment recipes define in [model-catalog](https://github.com/modelsphere/model-catalog) and how it parallelizes: `model.*`, `extraArgs`, `lws.*`, `env`, `image.repository` |
| **site profile** | what makes it work here: the registry mirror, cache paths, route ConfigMaps, namespace, the `model.localPath` template, the default scheduler and priority class |
| **derived** | swiss's rules, above the variant: a section the form filled in is switched on, `cache.maxSlotsPerNode`, `model.gpuResource` and the `requires.gpuProduct` node affinity (see [GPU placement](#gpu-placement)) |
| **user form** | how much, where, how routed: `serviceId`, `replicaCount`, `scaler.*`, `modelRoute.*`, scheduling |
| **plan editor** | the escape hatch, applied last — any key, exempt from ownership, labelled `edit` |

## Site profile

The site profile layer above, as one YAML document swissd owns.

- Stored in a ConfigMap (`cluster.profile.configMap`, the in-cluster case) or a file (`cluster.profile.file`); swissd writes the ConfigMap, never the file.
- Saved through `PUT /api/profile` and parsed strictly: a profile that does not parse is refused, not stored.

### Migration

swissd migrates the stored profile once, when it starts: each step fills in a field a profile from before it lacks. Today there is one step.

- A changed profile is written back, comments kept.
- A profile from a file, or one swissd cannot write, is not migrated: swissd logs the migrated profile to save by hand.

#### `nodes.gpus`

A profile from before `nodes.gpus` gets it once, when swissd starts. New profiles start from the same entries.

| `nodes.gpus` at start | swissd |
| --- | --- |
| missing or `null` | adds the entries below |
| anything else (`[]`, `{}`, wrong type, bad entry) | leaves it; an invalid value is an error until fixed by hand |


Default values supplied:
```yaml
nodes:
  gpus:
    - vendor: nvidia
      resource: nvidia.com/gpu
      labelKey: nvidia.com/gpu.product
    - vendor: ascend
      resource: huawei.com/Ascend910
      labelKey: accelerator/huawei-ascend910
    - vendor: ascend
      resource: volcano.sh/Ascend910B4-1
      labelKey: volcano.sh/npu-name
      products:
        - product: Ascend-910B4
          values: [Ascend910B4-1]
    - vendor: cambricon
      resource: cambricon.com/mlu
      labelKey: cambricon.com/mlu.product
    - vendor: hygon
      resource: hygon.com/dcu
      labelKey: hygon.com/dcu.product
    - vendor: amd
      resource: amd.com/gpu
      labelKey: amd.com/gpu.device-id
```

## GPU placement

Placement bridges the catalog's hardware intent (`vendor`, canonical `gpuProduct`, `gpus`) to the cluster's Kubernetes extended resource (`model.gpuResource`) and node label affinity.

### Concepts

| Concept | Source | Role |
| --- | --- | --- |
| Hardware contract | catalog variant `requires` (`vendor`, empty = `nvidia`; `gpuProduct`; `gpus`) | canonical vendor and product names; never carries K8s resource or label names |
| GPU spec table (`gpus`) | site profile `nodes.gpus`, required | two-level array: Level 1 `(vendor, resource, labelKey)`, Level 2 optional `products` (`product` + extra label `values`) |
| Dynamic cluster inventory | `/api/nodes` (`Kube.Nodes` + `gpus` table) | scans live nodes via `(vendor, resource, labelKey)` to build available canonical products on the cluster |
| Deploy override | request `gpuProducts` / `forceGpuProducts` | narrows `requires.gpuProduct`, or forces another cluster product on the same resource |

### Two-level `gpus` table

The site profile's `nodes.gpus` is the only GPU table; swiss has no defaults of its own.

- A vendor's first entry is its default resource.
- `vendor`, `resource` and `labelKey` are required; a resource is listed once, and a label value names one product under it.
- `[]` is a site without GPU resources. A catalog vendor the table does not list is refused at plan time.
- The old `server.gpuProductLabels` and `nodes.gpuProductAliases` are read and ignored, with a warning.
- A profile from before `nodes.gpus` gets it by [migration](#migration).

```yaml
nodes:
  gpus:
    # Level 1: per (vendor, resource); labelKey is the node label that tells SKUs apart under that resource
    - vendor: nvidia
      resource: nvidia.com/gpu
      labelKey: nvidia.com/gpu.product

    - vendor: ascend
      resource: huawei.com/Ascend910
      labelKey: accelerator/huawei-ascend910
      # Level 2 (only when nodes label a product by another name): extra values that also mean `product`
      products:
        - product: Ascend-910B3
          values: [module-910b-8]

    # Same vendor, different resource name on this cluster:
    - vendor: ascend
      resource: volcano.sh/Ascend910B3
      labelKey: volcano.sh/npu-name
      products:
        - product: Ascend-910B3
          values: [Ascend910B3]
```

### Workflow

```mermaid
flowchart TD
  def["profile nodes.gpus"]
  k8s["Live K8s Nodes (allocatable + labels)"]
  inv["Dynamic Cluster Inventory: node GPUResource + canonical GPUProduct"]
  req["Variant requires + request gpuProducts / forceGpuProducts"]
  res["Resolve single GPUResource (inventory match or vendor default)"]
  gpuRes["model.gpuResource (when gpus > 0 and != nvidia.com/gpu)"]
  aff["Required nodeAffinity: labelKey In (values)"]

  def --> inv
  k8s --> inv
  inv --> res
  req --> res
  res --> gpuRes
  res --> aff
```

### Out of scope

- Tolerations are not derived here.
- General placement capacity and taint simulation are not part of GPU product matching.

## Model availability placement

Model-store labels nodes that hold ready weights; swiss uses the same path encoding to keep hostPath workloads near those weights.

| Input | Meaning |
| --- | --- |
| profile `model.affinity` | Empty or `off` preserves existing placement; `required` enforces availability; `preferred` adds weight 100. |
| request `modelAffinity` | Empty inherits the profile; `off`, `required` or `preferred` overrides it. Unknown modes fail validation. |
| profile `model.labelPrefix` | Defaults to `model.modelsphere.dev`, matching model-store. |
| profile `model.rootDirs` | Model-store roots; omitted uses the static parent before the first `{{` in `pathTemplate`. Explicit roots support irregular paths and multiple disks. |

```text
request localPath -> overrides model.localPath -> profile LocalPath
                              |
                 longest matching model root
                              |
              modelkey.FromLocalPath -> <prefix>/<encoded-relative-path> In [ready]
                              |
       required: AND effective catalog/site/GPU/form terms
       preferred: append to effective preferred terms, weight 100
                              |
          plan -> Kubernetes scheduler; manual edits remain the final layer
```

- `internal/modelkey` shares model-store's encoding, including the hash for nested or invalid label names. The template's model id alone is not the label key.
- Enabled affinity rejects paths outside the configured roots. `off` permits an intentional manual placement instead.
- Plan creation with a Kubernetes client lists model-ready Nodes and counts only Ready, schedulable nodes matching applicable GPU product labels, including profile aliases. Fewer than `requires.nodes` (default 1), zero matches or a list failure adds a warning. This is an availability hint, not a capacity or taint simulation.
- Plans record generated rule ownership as optional `modelPlacement` metadata; Helm plan files preserve it, and LLMServices carry it in `swiss.modelsphere.dev/model-affinity` and `swiss.modelsphere.dev/model-label` annotations. Recomposing removes the prior generated pin from carried or echoed form rules before applying the new mode/path, preserving other constraints.
- Offline composition emits affinity without querying nodes. `reuseSource` keeps its existing live-source behavior; it does not regenerate placement.

### Configure and verify

1. Set `model.affinity: required` and roots matching model-store in the site profile.
2. Submit `POST /api/plans` with `{ "model": "<catalog-model>", "modelAffinity": "preferred" }` to prefer ready weights for that plan.
3. Inspect the response's values layers for `affinity.nodeAffinity.preferredDuringSchedulingIgnoredDuringExecution` and `warnings` for availability. A missing label or failed Nodes list leaves the plan usable with a warning; restore ready weights or node-list permissions and compose again to refresh the check.

Verify encoding, profile roots, rule composition and preflight with `go test ./internal/modelkey ./internal/site ./internal/compose ./internal/server -run 'Test(Model|Encode|FromLocalPath|SplitFullKey)'`.

## Catalog

Catalog files (`index.json`, a v1 entry, `index-v2.json`, a v2 variant file, `history.json`) may be published for a newer swissd.

- Unknown fields are ignored, and the file still loads. Deploy uses only the fields this swissd knows.
- The values tree stays strict, with the structural rules: chart, requires, `lws.size` against `requires.nodes`, ids, defaults. A failure there refuses that entry or variant.
- The digest is sha256 of the full raw bytes, including ignored fields. A mismatch refuses the file.
- An input this swissd cannot use is dropped, with a warning. The rest of the variant loads. The API and a deploy see only the inputs that remain.

An input is dropped when its key is empty or `model.localPath` (swiss answers that from the site profile), it repeats a key already kept, its title is empty, its type is not string, integer or boolean, its pattern is on a non-string or does not compile, or its example or default is missing or does not match.

Site profiles, swissd config and API request bodies are parsed strictly. This rule is for catalog files.

## Pipeline

```
catalog entry ─┐
site profile  ─┼─► compose ─► Plan ─► diff ─► apply | install ─► helm or LLMService
form / flags  ─┘             (hash)     ↓
                                   expectRevision lock
```

`applyWith` on the site profile picks the backend for a new install: `helm` (default) or `llmsvc` (LLMService). A release already in the cluster stays on the backend that owns it.

An LLMService swiss wrote carries `swiss.modelsphere.dev/plan-hash`. The live spec is the plan swiss reads:

- A `kubectl edit` leaves that annotation behind. Reads recompute the hash over the live spec and set `editedInPlace` on the deployment row and on status. It is not drift.
- An upgrade without overrides keeps the form and edit layers. With overrides, the request overrides are the form layer as-is (no merge), the edit layer is the request's edits, and serviceId comes from the deployed plan. Catalog, site, derived and autoscale layers are recomposed, so an edit there is overwritten.
- Rollback reads the ControllerRevision first and does not check the hash, so a revision that ran edited is accepted. The plan Secret fallback still checks the hash and refuses a mismatch.

| endpoint | |
| --- | --- |
| `POST /api/plans` | compose; returns the plan and stores it by hash |
| `POST /api/diff` | diff a stored plan against the live release |
| `POST /api/apply` | upgrade, asserting `expectRevision` when supplied (helm revision, or LLMService generation) |
| `POST /api/install` | create |
| `DELETE /api/releases/{ns}/{release}` | uninstall |
| `POST /api/releases/{ns}/{release}/chat` | health check: one real inference request |
| `GET /api/runs`, `GET /api/runs/{id}` | the operation log; output is per row, not in the list |
| `GET /api/nodes` | the GPU inventory: type, allocatable, in use, and what holds it |
| `GET /api/profile` | the site profile as parsed, after defaults |
| `GET /api/autoscaling`, `GET /api/releases/{ns}/{release}/autoscaling` | the autoscale loop's last pass per PD release with the form SLO on; in memory only, lost on restart |
