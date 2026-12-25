# osrm-operator

[![Go Gates](https://github.com/juliorenner/osrm-operator/actions/workflows/go-gates.yml/badge.svg?branch=main)](https://github.com/juliorenner/osrm-operator/actions/workflows/go-gates.yml)
[![codecov](https://codecov.io/gh/juliorenner/osrm-operator/branch/main/graph/badge.svg)](https://codecov.io/gh/juliorenner/osrm-operator)

A Kubernetes operator for [OSRM](https://github.com/Project-OSRM/osrm-backend) (Open Source Routing
Machine) servers. You describe one routing server; the operator builds the map data, serves it, and
upgrades it with no downtime.

> [!WARNING]
> **Alpha, not validated for production.** The API is `v1alpha1` and may change between releases
> without a migration path. Try it on a test cluster first, and expect rough edges.

Both controllers work end to end. See [Status](#status).

## What it does

You create one `OSRMDeployment`: region, profile, `sourceDate`, `backendVersion`, replicas. The
operator then:

- **Builds the map data.** It downloads the Geofabrik extract, compiles it in a Job, and keeps the
  result as a VolumeSnapshot. Each build is an immutable `OSRMDataset`.
- **Serves it.** It runs `osrm-routed` pods behind a ClusterIP Service. Each pod restores its own
  volume from the snapshot.
- **Upgrades with no downtime.** Change a dataset field (for example `sourceDate`) and a new dataset
  builds while the old one keeps serving. Traffic then swaps. The old dataset is kept for
  rollback (see [Rollback](#rollback)).
- **Upgrades on a schedule (opt-in).** Leave `sourceDate` unset and set `spec.upgrade.schedule`: the
  operator follows new Geofabrik snapshots. See [proposal 0005](./docs/proposals/0005-scheduled-dataset-upgrade.md).
- **Lets you pick the serving model.** `spec.dataset.algorithm` (`ch` or `mld`) and
  `spec.serving.loadMode` (`heap` or `mmap`). See [proposal 0004](./docs/proposals/0004-load-modes-and-algorithm.md).
- **Covers production needs.** Resources, `nodeSelector`, tolerations, affinity, `priorityClassName`,
  an optional autoscaler and disruption budget, and extra `osrm-routed` flags in
  `spec.serving.extraArgs`. See [proposal 0006](./docs/proposals/0006-production-config-surface.md)
  and [the sample](./config/samples/osrm_v1alpha1_osrmdeployment.yaml).

It stops at the ClusterIP Service. Ingress, Gateway, DNS and TLS stay with your platform
([ADR-0010](./docs/adr/0010-exposure-stops-at-the-service.md)).

### What gets created

```mermaid
flowchart TD
    user([You]) -->|apply| dep[OSRMDeployment]
    dep -->|creates one per build| ds[OSRMDataset]
    dep -->|owns| serving
    ds -->|owns| build

    subgraph build [Build, runs once]
        job[Compile Job] -->|writes| pvc[(Build volume<br/>temporary)]
    end

    subgraph serving [Serving]
        svc[Service] -->|routes to| pods[Deployment]
        hpa[Autoscaler<br/>optional] -.->|scales| pods
        pdb[Disruption budget<br/>optional] -.->|protects| pods
    end

    pvc -->|snapshot| snap[(VolumeSnapshot<br/>compiled data)]
    pods -->|each pod restores from| snap
```

### How an upgrade happens

```mermaid
flowchart LR
    edit[Dataset field changes<br/>or the schedule finds a new date] --> build[New OSRMDataset builds<br/>old one keeps serving]
    build --> swap[Pods roll to the<br/>new snapshot]
    swap --> clean[Old OSRMDataset is kept<br/>for rollback; older ones<br/>are deleted]
```

### When a swap fails

If the new pods never become ready, the rollout times out and the pods go back to the old dataset.
`status.datasetSwap` names the failed dataset and counts the failed attempts. The operator then retries the
same built dataset, with no rebuild:

```yaml
spec:
  swapRetry:
    limit: 3      # retries after the first attempt; 0 turns retries off (default 3, at most 10)
    interval: 6h  # wait after each failed attempt (default 6h, from 1m to 168h)
```

| State | `DATASETUPTODATE` reason | Message |
| --- | --- | --- |
| Waiting for a retry | `SwapRetryPending` | `… Retry 2 of 3 at 2026-12-25T18:00:00Z.` |
| A retry rolls out | `RollingOut` | `Retrying the swap to dataset "…" (retry 2 of 3)` |
| No retry left | `SwapFailed` | `… given up on after 4 attempts (…)` |

- **A retry starts only while pods serve the old dataset and are all available.** At zero replicas a
  due retry waits for the scale-up and starts after it; the timer does not restart.
- **Nothing else retries early or resets the count:** not a replica change, an autoscaler write, a
  serving edit or an operator restart. Everything the retry needs is in `status.datasetSwap`.
- **A new target drops the retries:** a `spec.dataset` edit, or a newer date on a tracking
  deployment. Its own failure starts the count again.
- **The failed swap is held** while the dataset stays the target: `status.datasetSwap` keeps it,
  and `DATASETUPTODATE` reads `SwapFailed`, or a missing prerequisite's own reason meanwhile.

| To do this | Do this |
| --- | --- |
| Turn retries off | `spec.swapRetry.limit: 0`. The first failure is `SwapFailed` |
| Retry by hand, no rebuild | Fix the cause, then raise `spec.swapRetry.limit` to at least `status.datasetSwap.attempts`. The retry is due `interval` after the last failure, so at once if that time has passed |
| Retry with a rebuild | Fix the cause, then delete that OSRMDataset while pods are running. It is rebuilt (a full compile) and swapped to. At zero the rebuilt dataset would start every pod with nothing to fall back to |
| Go to another dataset | Change `spec.dataset`, or wait for a newer date on a tracking deployment |

**What to alert on:** `osrm_deployment_condition{type="DatasetUpToDate",reason="SwapFailed"} == 1`,
a swap with no retry left. `SwapRetryPending` heals on its own; graph
`increase(osrm_deployment_swaps_total{result="reverted"}[1d])` to see each failed attempt.

See [proposal 0010](./docs/proposals/0010-swap-retry.md) and [runbook 4j](./docs/local-testing.md).

## Rollback

The operator keeps the last served dataset, with its snapshot, after every swap. Rolling back is a
normal swap to data that still exists: no rebuild.

```bash
kubectl get osrmdeployment monaco -o jsonpath='{.status.history}'   # what you can go back to
kubectl patch osrmdeployment monaco --type merge \
  -p '{"spec":{"dataset":{"sourceDate":"<a date from status.history>"}}}'
```

- **What is kept:** `spec.history.limit` previous datasets (default 1, up to 3), newest first.
  Only datasets that served traffic are kept: never a failed build or a swap that was given up on.
- **When the oldest goes:** only once the rollout to the new dataset is complete, every pod on it
  and available. Until then the new, the served and the kept datasets all exist, snapshots included.
- **How to go back:** set `spec.dataset` back to the entry's values (`sourceDate`, and
  `backendVersion`, `algorithm` and `job` if those changed too). The dataset you leave becomes the
  kept one, so you can go forward again the same way.
- **On a schedule, a rollback pins the date.** Setting `sourceDate` on a deployment with
  `spec.upgrade.schedule` stops scheduled upgrades until you remove `sourceDate`. Nothing else
  pins: a failed upstream check, build or swap never changes the spec, so upgrades go on after
  them. The risk is a forgotten pin: the region stays on old data, with no error.
  - **See it:** `kubectl get osrmdeployment monaco -o wide` shows `TRACKING` = `Pinned` (the
    `UpstreamTracking` condition is `False` with reason `Pinned`). The manager metric
    `osrm_deployment_condition{type="UpstreamTracking",reason="Pinned"}` is `1` while pinned. To
    alert on a forgotten pin, fire on that series `== 1` for longer than a rollback should last
    (for example `for: 7d`).
  - **Resume:** wait until `SERVING` shows the pinned date, then remove the pin:
    `kubectl patch osrmdeployment monaco --type merge -p '{"spec":{"dataset":{"sourceDate":null}}}'`.
    The deployment keeps the served date and checks upstream at the next slot of the schedule, not
    at once. If you remove the pin before the rollback swap completes, the deployment stays on
    the date it was still serving, the one you rolled back from.
  - **Caveat:** that next check takes the newest date upstream. If it is still the bad date you
    rolled back from, the operator goes back to it, with no build, because that dataset is still
    kept. Keep the pin until upstream publishes a newer date.
- **Cost:** one VolumeSnapshot of the compiled data per kept dataset. Set `limit: 0` to keep none.

See [proposal 0008](./docs/proposals/0008-dataset-history-rollback.md) and [runbook 4h](./docs/local-testing.md).

## Scale to zero

Set `replicas` to 0 to stop the serving pods and keep the data. Deleting the `OSRMDeployment`
would delete its datasets too, and a large region can take hours to build again.

```bash
kubectl scale osrmdeployment monaco --replicas=0   # pods go; the served dataset, its snapshot and history stay
kubectl scale osrmdeployment monaco --replicas=2   # serves the kept dataset again, no rebuild
```

| Situation | What happens |
| --- | --- |
| Status at zero | `READY=True`, `REASON=ScaledToZero`, `REPLICAS=0`, as soon as the serving Deployment is at 0 (the last pods may still be stopping). A serving Deployment the operator does not own still gives `READY=False DeploymentConflict`. The other conditions are computed as usual |
| Build already running | Finishes, and the pod template moves to it at zero. The scale-up starts its pods on it |
| Dataset edit at zero (`sourceDate`, `backendVersion`, `algorithm`) | Builds at once, and the pod template moves to the new dataset at zero. `DATASETUPTODATE` reads `True UpToDate` once it is built, since the template matches the spec. `SERVING` keeps the old date, the last one pods ran, until the scale-up, whose pods start on the new dataset. If the new dataset does not start, no pod serves until you change the spec back. The old served dataset is kept until that rollout completes, then the history limit applies. A second edit at zero deletes the first edit's dataset once the second is built |
| Scaled to zero after a failed dataset swap | The template stays on the served dataset, and the scale-up starts the pods on it. A pending retry waits for the scale-up; a retry under way is cut short and not counted. See [When a swap fails](#when-a-swap-fails) |
| New deployment created at 0 | Builds its first dataset, then waits at 0. It serves once you scale it up |
| Upstream schedule (`spec.upgrade`, no pinned `sourceDate`) | No check at zero. A slot that came due at zero is checked on the scale-up |
| Autoscaler, budget, Service | Applied as usual. The autoscaler stops at 0 and resumes once you scale up by hand |
| Served dataset deleted by hand at zero | As above zero: it is rebuilt, and the pods stay until that build is done |

At zero the served date stays where it was, so an alert on the age of the served data fires for a
region you stopped on purpose. Leave those out:

```promql
(time() - osrm_deployment_served_source_timestamp_seconds) > 14 * 86400
  unless on (namespace, name)
  osrm_deployment_condition{type="Ready", reason="ScaledToZero"}
```

See [proposal 0009](./docs/proposals/0009-scale-to-zero.md) and [runbook 4i](./docs/local-testing.md).

## Install with Helm

The chart installs the CRDs, RBAC, the manager and its metrics Service. It does **not** install the
snapshot stack: install it first (see the [quickstart](#quickstart-local-kind) for Kind). If the
cluster has a CSI driver but no VolumeSnapshotClass, as on GKE, the chart can create one with
`snapshotClass.create=true` (see the [chart README](./charts/chart/README.md#snapshot-class)).

```bash
helm install osrm-operator oci://ghcr.io/juliorenner/charts/osrm-operator --version <version> \
  --namespace osrm-operator-system --create-namespace
```

- `<version>` is a [release](https://github.com/juliorenner/osrm-operator/releases) without its `v`:
  release `v0.1.0` is chart `0.1.0`.
- The chart runs the image of the same version, `ghcr.io/juliorenner/osrm-operator:<version>`.
- Set `watchNamespace=<ns>` to reconcile one namespace only.
- `helm uninstall` keeps the CRDs and your resources.

The [chart README](./charts/chart/README.md) lists the values, upgrade and uninstall behaviour,
install from a checkout of [`charts/chart`](./charts/chart), and how to cut a release.

## Quickstart (local Kind)

Prerequisites: [kind](https://kind.sigs.k8s.io/), Docker, and `kubectl`.

```bash
# 1. Create a Kind cluster (skip if you have one).
kind create cluster --name osrm-dev

# 2. Install the snapshot stack (required).
make kind-install-snapshot DEV_KIND_CLUSTER=osrm-dev

# 3. Build the image, load it, install the CRDs and deploy the operator.
make kind-deploy DEV_KIND_CLUSTER=osrm-dev

# 4. Apply an OSRMDeployment (set sourceDate to a recent date).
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

# 5. Watch it build and serve.
kubectl get osrmdeployment monaco -w
kubectl get osrmdataset                       # the generated <name>-<hash> build
kubectl get osrmdeployment monaco -o jsonpath='{.status.served.dataset}{"\n"}'

# 6. Route something through it.
kubectl port-forward svc/monaco 8080:80 &
curl 'http://localhost:8080/route/v1/driving/7.4197,43.7307;7.4283,43.7420'

# Teardown
kubectl delete osrmdeployment monaco
make kind-undeploy DEV_KIND_CLUSTER=osrm-dev
```

Notes on the steps:

1. `kind-deploy` and `kind-undeploy` take the cluster name in `DEV_KIND_CLUSTER` (default `kind`).
2. **Required.** Without the VolumeSnapshot CRDs the manager crash-loops, and the default
   `local-path` StorageClass cannot snapshot. This step installs into the current kube context:
   external-snapshotter, `csi-driver-host-path`, the `csi-hostpath-sc` StorageClass and the
   `csi-hostpath-snapclass` VolumeSnapshotClass.
3. Run `kind-deploy` again (not `kind-redeploy`) whenever CRDs or RBAC change.
4. `sourceDate` is a Geofabrik dated snapshot (`YYMMDD`). Daily files stay about a week,
   first-of-month files a few months, 1 January files for years: pick one on the [Monaco page](https://download.geofabrik.de/europe/monaco.html).
   To follow upstream instead, see [runbook 4d](./docs/local-testing.md).
5. The operator builds an `OSRMDataset`, then rolls out the pods. `Ready=True` means the serving state matches the spec: pods serve traffic, or `replicas` is 0 (reason `ScaledToZero`).
6. The Service has the resource's name (`status.serviceName`) and listens on port 80.

Start with a tiny region like `europe/monaco`: a large region needs far more memory to compile than
a Kind node has. To upgrade, edit a dataset field such as `sourceDate`.

### Development

```bash
make test          # unit + envtest suite (writes coverage to cover.out)
make lint          # golangci-lint
make run           # run the controller against your current kube context
make kind-redeploy DEV_KIND_CLUSTER=<name>   # fast loop: rebuild + reload image + restart controller
```

The full local runbook, with Delve debugging, is [docs/local-testing.md](./docs/local-testing.md).

## Design docs

- **[Proposals](./docs/proposals/)**: designs reviewed before implementation, from the overall
  architecture ([0001](./docs/proposals/0001-osrm-operator.md)) to the storage strategy
  ([0002](./docs/proposals/0002-storage-strategy.md)) and the `OSRMDeployment` API
  ([0003](./docs/proposals/0003-osrmdeployment-api.md)).
- **[ADRs](./docs/adr/)**: binding decisions already shipped (status conventions, immutability, pod
  security, RBAC, server-side apply, exposure boundary). Read them before extending the operator.

## Status

- [x] Design proposals (0001–0009) and ADRs (0001–0013)
- [x] `OSRMDataset` controller: build volume, compile Job, VolumeSnapshot, cleanup
- [x] `OSRMDeployment` controller: Deployment + ClusterIP Service, snapshot-per-pod restore
- [x] Dataset swap: create-and-swap upgrades on spec edits, retention-safe cleanup
- [x] Production config: resources, replicas, scheduling, affinity, `priorityClassName`, autoscaler,
      disruption budget
- [x] Serving model: `algorithm` (`ch` | `mld`) and `loadMode` (`heap` | `mmap`)
- [x] Scheduled automatic upgrade: opt-in `spec.upgrade.schedule`, with an optional `sourceDate` pin
- [x] Operator metrics ([proposal 0007](./docs/proposals/0007-operator-metrics.md))
- [x] Helm chart and release images on ghcr.io
- [x] One-step rollback: the last served dataset is kept, so going back needs no rebuild
- [x] Scale to zero: `replicas: 0` stops the pods and keeps the datasets
