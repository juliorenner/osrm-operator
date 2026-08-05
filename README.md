# osrm-operator

[![Tests](https://github.com/juliorenner/osrm-operator/actions/workflows/test.yml/badge.svg?branch=main)](https://github.com/juliorenner/osrm-operator/actions/workflows/test.yml)
[![codecov](https://codecov.io/gh/juliorenner/osrm-operator/branch/main/graph/badge.svg)](https://codecov.io/gh/juliorenner/osrm-operator)

A Kubernetes operator that manages the full lifecycle of [OSRM](https://github.com/Project-OSRM/osrm-backend)
(Open Source Routing Machine) servers: map-data download and compilation, storage provisioning,
rolling upgrades on a user-defined cadence, rollback, and garbage collection.

> **Status: early implementation.** The `OSRMDataset` controller runs the full build pipeline
> end-to-end today — it provisions a build volume, runs the OSRM compile Job (`osrm-extract` +
> `osrm-contract`), snapshots the result as the dataset's durable artifact, then reclaims the build
> volume and marks the dataset `Finished`. Serving and the `OSRMDeployment` controller are still in
> progress. The design is written up as [reviewable proposals](#design--proposals).

## What it does

From a user's perspective, you create a single `OSRMDeployment` custom resource — region, profile,
replicas, backend version, and an upgrade cadence — and the operator handles everything else:
downloading and compiling the OSM extract, provisioning storage, rolling out the `osrm-routed`
servers, upgrading on schedule, rolling back on failure, and cleaning up old data. Internally an
`OSRMDataset` custom resource represents each immutable build of the map data, identified by its
Geofabrik **`sourceDate`** (a dated `YYMMDD` snapshot).

```mermaid
flowchart TD
    User([user])

    Deploy["<b>OSRMDeployment (CR)</b> — user-facing<br/><br/>region, profile, replicas, backendVersion,<br/>updateInterval / window, resources"]

    Dataset["<b>OSRMDataset (CR)</b> — internal, immutable<br/><br/>region, profile, sourceDate, backendVersion"]

    Snapshot["<b>VolumeSnapshot</b><br/>durable artifact — snapshot-per-pod restore"]
    Build["<b>Compile Job</b> + build PVC<br/>transient — reclaimed after snapshot"]

    Serving["<b>Serving resources</b><br/>Deployment + Service + HPA + PDB"]

    User -->|edits| Deploy
    Deploy -->|creates when due| Dataset
    Deploy -->|points active dataset| Serving
    Dataset -->|owns, transient| Build
    Dataset -->|produces| Snapshot
    Serving -->|restores per-pod from| Snapshot
```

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

# 4. Apply a dataset. `sourceDate` is a Geofabrik dated snapshot (YYMMDD, ~90-day retention);
#    use a recent one — see https://download.geofabrik.de/europe/monaco.html
cat <<'EOF' | kubectl apply -f -
apiVersion: osrm.juliorenner/v1alpha1
kind: OSRMDataset
metadata:
  name: demo
  namespace: default
spec:
  region: "europe/monaco"                 # tiny region — compiles in seconds
  profile: "car"
  sourceDate: "260724"                    # ← update to a recent snapshot date
  storage:
    storageClassName: csi-hostpath-sc     # snapshot-capable CSI driver (from step 2)
    snapshotClassName: csi-hostpath-snapclass
    size: 2Gi
EOF

# 5. Watch it go: build PVC binds → compile Job runs osrm-extract + osrm-contract →
#    VolumeSnapshot taken → build PVC reclaimed → Finished=True (Reason=Succeeded).
kubectl get osrmdataset demo -w
kubectl logs -n default -l job-name=demo-compile -f
kubectl get volumesnapshot demo

# Teardown
kubectl delete osrmdataset demo
make kind-undeploy DEV_KIND_CLUSTER=osrm-dev
```

`backendVersion` is optional (defaults to `latest`). For a large region (e.g. a full continent),
the compile needs far more memory than a Kind node has — start with a tiny region like `europe/monaco`.
The **snapshot stack is a hard prerequisite.** The controller sets up a watch on `VolumeSnapshot`
(`Owns(&VolumeSnapshot{})`), so if the external-snapshotter CRDs (`snapshot.storage.k8s.io`) aren't
installed the watch informer can't sync and the manager exits — the operator will crash-loop until the
snapshot stack is present. Install it with `make kind-install-snapshot` (step 2 above) before deploying.

### Development

```bash
make test          # unit + envtest suite (writes coverage to cover.out)
make lint          # golangci-lint
make run           # run the controller against your current kube context
make kind-redeploy DEV_KIND_CLUSTER=<name>   # fast loop: rebuild + reload image + restart controller
```

Use `kind-deploy` (not `kind-redeploy`) whenever CRDs or RBAC change, since it re-runs `make install`/`deploy`.

## Design & proposals

The full design — architecture, CRD schemas, controllers and reconciliation, update cadence,
storage strategy, serving/load modes, rollback, and garbage collection — lives as reviewable
proposals:

- [Proposal 0001 — OSRM Operator](./docs/proposals/0001-osrm-operator.md) — overall architecture and lifecycle.
- [Proposal 0002 — Storage strategy](./docs/proposals/0002-storage-strategy.md) — snapshot-per-pod via
  generic ephemeral volumes (supersedes 0001's storage section).

See [docs/proposals](./docs/proposals/) for the index. Follow-up enhancements (MLD support, selectable
load modes, ingress examples) will be tracked as their own numbered proposals.

## Status

- [x] Design proposals (0001, 0002)
- [x] Project scaffolding (kubebuilder)
- [x] `OSRMDataset` controller — build volume + compile Job (Steps 1–2)
- [x] `OSRMDataset` controller — VolumeSnapshot (Step 3)
- [x] `OSRMDataset` controller — build-PVC cleanup + terminal state (Step 4)
- [ ] `OSRMDeployment` controller (rollout, cadence, rollback)
- [ ] Serving resources (Deployment / Service / HPA / PDB)
