# osrm-operator

[![Go Gates](https://github.com/juliorenner/osrm-operator/actions/workflows/go-gates.yml/badge.svg?branch=main)](https://github.com/juliorenner/osrm-operator/actions/workflows/go-gates.yml)
[![codecov](https://codecov.io/gh/juliorenner/osrm-operator/branch/main/graph/badge.svg)](https://codecov.io/gh/juliorenner/osrm-operator)

A Kubernetes operator that manages the full lifecycle of [OSRM](https://github.com/Project-OSRM/osrm-backend)
(Open Source Routing Machine) servers: map-data download and compilation, storage provisioning,
serving, zero-downtime dataset upgrades, and garbage collection.

> **Status: both controllers are live.** The `OSRMDataset` controller runs the full build pipeline
> end-to-end (build volume → compile Job → VolumeSnapshot → cleanup), and the `OSRMDeployment`
> controller serves compiled datasets (Deployment + Service, plus an optional autoscaler and
> disruption budget) with **create-and-swap upgrades**: edit
> the spec and a new dataset builds in the background while the old one keeps serving, then traffic
> swaps over and superseded datasets are garbage-collected. Upgrades are a `sourceDate` or
> `backendVersion` edit, or automatic on an opt-in `spec.upgrade.schedule` when `sourceDate` is
> left unset (a set date pins the deployment and the schedule stays inert). Not there yet:
> one-step rollback (rolling back rebuilds the previous dataset). See the
> [status checklist](#status).

## What it does

You create a single `OSRMDeployment` custom resource — region, profile, `sourceDate`,
`backendVersion`, replicas — and the operator handles everything else: downloading and compiling the
OSM extract, provisioning storage, rolling out the `osrm-routed` servers behind a stable ClusterIP
Service, swapping to a new dataset when you edit the spec, and cleaning up old data. Internally an
`OSRMDataset` custom resource represents each immutable build of the map data, identified by its
Geofabrik **`sourceDate`** (a dated `YYMMDD` snapshot); editing any dataset-identity field mints a
new one and swaps to it once built. Two knobs pick the serving model per deployment:
`spec.dataset.algorithm` (`ch`, the default, or `mld`; a rebuild + swap) and `spec.serving.loadMode`
(`heap`, the default, or `mmap`, which maps the data files instead of loading them into memory; rolls
in place). Other `osrm-routed` arguments pass through `spec.serving.extraArgs` (for example
`--max-table-size`), with the flags the operator owns rejected at admission. Exposure beyond the
ClusterIP Service (Ingress/Gateway, DNS, TLS) is deliberately left to your platform (ADR-0010).

```mermaid
flowchart TD
    User([user])

    Deploy["<b>OSRMDeployment (CR)</b> — user-facing<br/><br/>dataset: region, profile, sourceDate, backendVersion<br/>serving: replicas, scheduling · storage"]

    Dataset["<b>OSRMDataset (CR)</b> — internal, immutable<br/><br/>region, profile, sourceDate, backendVersion"]

    Snapshot["<b>VolumeSnapshot</b><br/>durable artifact — snapshot-per-pod restore"]
    Build["<b>Compile Job</b> + build PVC<br/>transient — reclaimed after snapshot"]

    Serving["<b>Serving resources</b><br/>Deployment + ClusterIP Service (port 80 → 5000)<br/>optional HPA + PodDisruptionBudget"]

    User -->|edits| Deploy
    Deploy -->|creates on spec change,<br/>swaps when built| Dataset
    Deploy -->|points served dataset| Serving
    Dataset -->|owns, transient| Build
    Dataset -->|produces| Snapshot
    Serving -->|restores per-pod from| Snapshot
```

## Install with Helm

The chart installs the CRDs, RBAC, the manager and its metrics Service. Install the snapshot stack
first (see the quickstart below): the chart does not include it.

```bash
helm install osrm-operator oci://ghcr.io/juliorenner/charts/osrm-operator --version <version> \
  --namespace osrm-operator-system --create-namespace
```

`<version>` is a [release](https://github.com/juliorenner/osrm-operator/releases) without its `v`
(release `v0.2.0` is chart `0.2.0`). The chart runs the manager image of the same version,
`ghcr.io/juliorenner/osrm-operator:<version>`. Set `watchNamespace=<ns>` to reconcile one namespace
only. `helm uninstall` keeps the CRDs and your resources. The
[chart README](./charts/chart/README.md) lists the values, the upgrade and uninstall behaviour, how
to install from a checkout of [`charts/chart`](./charts/chart), and how to cut a release.

## Quickstart (local Kind)

Prerequisites: [kind](https://kind.sigs.k8s.io/), Docker, and `kubectl`.

```bash
# 1. A Kind cluster (skip if you already have one; note its name).
kind create cluster --name osrm-dev

# 2. Install the snapshot stack — REQUIRED. The operator snapshots the compiled data via the
#    external-snapshotter VolumeSnapshot API, which isn't in a stock cluster (and the default
#    local-path StorageClass can't snapshot). This installs external-snapshotter + a
#    snapshot-capable CSI driver (csi-driver-host-path), plus a StorageClass (csi-hostpath-sc)
#    and VolumeSnapshotClass (csi-hostpath-snapclass) for it.
make kind-install-snapshot DEV_KIND_CLUSTER=osrm-dev

# 3. Build the manager image, load it into the cluster, install the CRDs, and deploy the operator.
#    DEV_KIND_CLUSTER defaults to "kind" — override it with your cluster's name.
make kind-deploy DEV_KIND_CLUSTER=osrm-dev

# 4. Apply an OSRMDeployment pinned to a Geofabrik dated snapshot (`sourceDate`, YYMMDD; daily
#    files stay about a week, first-of-month files a few months); use a recent one — see
#    https://download.geofabrik.de/europe/monaco.html. Alternative, not shown here: leave
#    `sourceDate` unset and add `spec.upgrade.schedule` to follow upstream automatically
#    (the manager then needs outbound HTTPS to download.geofabrik.de; see docs/local-testing.md 4d).
cat <<'EOF' | kubectl apply -f -
apiVersion: osrm.juliorenner/v1alpha1
kind: OSRMDeployment
metadata:
  name: monaco
  namespace: default
spec:
  dataset:
    region: "europe/monaco"                 # tiny region — compiles in seconds
    profile: "car"
    backendVersion: "v6.0.0"                # pinned image tag ("latest" is rejected)
    sourceDate: "260830"                    # ← update to a recent snapshot date
  serving:
    replicas: 1
  storage:
    storageClassName: csi-hostpath-sc       # snapshot-capable CSI driver (from step 2)
    snapshotClassName: csi-hostpath-snapclass
    size: 2Gi
EOF

# 5. Watch it go: the operator mints an OSRMDataset (build PVC → compile Job → VolumeSnapshot →
#    cleanup), then rolls out osrm-routed pods restoring from the snapshot. Ready=True means
#    serving traffic; status shows which dataset is served.
kubectl get osrmdeployment monaco -w
kubectl get osrmdataset                       # the generated <name>-<hash> build
kubectl get osrmdeployment monaco -o jsonpath='{.status.servedDataset}{"\n"}'

# 6. Route something through it (the Service carries the CR's name; see status.serviceName).
kubectl port-forward svc/monaco 8080:80 &
curl 'http://localhost:8080/route/v1/driving/7.4197,43.7307;7.4283,43.7420'

# Upgrade = edit the dataset identity (e.g. bump sourceDate): a new dataset builds while the old
# one keeps serving, traffic swaps when it's ready, and the old dataset is garbage-collected.

# Teardown
kubectl delete osrmdeployment monaco
make kind-undeploy DEV_KIND_CLUSTER=osrm-dev
```

For a large region (e.g. a full continent), the compile needs far more memory than a Kind node has —
start with a tiny region like `europe/monaco`.
The **snapshot stack is a hard prerequisite.** The controller sets up a watch on `VolumeSnapshot`
(`Owns(&VolumeSnapshot{})`), so if the external-snapshotter CRDs (`snapshot.storage.k8s.io`) aren't
installed the watch informer can't sync and the manager exits — the operator will crash-loop until the
snapshot stack is present. Install it with `make kind-install-snapshot` (step 2 above) before deploying.

Both pod flavors also take optional `nodeSelector`/`tolerations` and CPU/memory
`resources` (build pods under `spec.dataset.job`, serving pods under `spec.serving`) — see
[the sample](./config/samples/osrm_v1alpha1_osrmdeployment.yaml).

### Development

```bash
make test          # unit + envtest suite (writes coverage to cover.out)
make lint          # golangci-lint
make run           # run the controller against your current kube context
make kind-redeploy DEV_KIND_CLUSTER=<name>   # fast loop: rebuild + reload image + restart controller
```

Use `kind-deploy` (not `kind-redeploy`) whenever CRDs or RBAC change, since it re-runs `make install`/`deploy`.
The full local-verification runbook (including line-by-line debugging with Delve) is
[docs/local-testing.md](./docs/local-testing.md).

## Design docs

- **[Proposals](./docs/proposals/)** — forward-looking designs, reviewed before implementation:
  [0001](./docs/proposals/0001-osrm-operator.md) overall architecture and lifecycle,
  [0002](./docs/proposals/0002-storage-strategy.md) snapshot-per-pod storage strategy,
  [0003](./docs/proposals/0003-osrmdeployment-api.md) the `OSRMDeployment` API,
  [0004](./docs/proposals/0004-load-modes-and-algorithm.md) serving load modes and routing algorithm.
- **[ADRs](./docs/adr/)** — the binding decisions already shipped (status conventions, immutability,
  pod security, RBAC, server-side apply, exposure boundary, …). Read these before extending the
  operator.

## Status

- [x] Design proposals (0001–0005) and ADRs (0001–0013)
- [x] `OSRMDataset` controller — full build pipeline (build PVC → compile Job → VolumeSnapshot → cleanup)
- [x] `OSRMDeployment` controller — serving baseline (Deployment + ClusterIP Service, snapshot-per-pod restore)
- [x] Production config surface — resources, replicas, affinity, priorityClassName, and an owned
      HorizontalPodAutoscaler and PodDisruptionBudget over the serving pods
- [x] Dataset swap — create-and-swap upgrades on spec edits, with retention-safe garbage collection
- [x] Node scheduling — `nodeSelector`/`tolerations` for build and serving pods
- [x] Serving model — `algorithm` (`ch` | `mld`) and `loadMode` (`heap` | `mmap`) per deployment
- [x] Scheduled automatic upgrade — opt-in `spec.upgrade.schedule` with an optional `sourceDate` pin
- [ ] One-step rollback (today: rolling back rebuilds the previous dataset)
