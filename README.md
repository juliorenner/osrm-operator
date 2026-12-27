# osrm-operator

[![Go Gates](https://github.com/juliorenner/osrm-operator/actions/workflows/go-gates.yml/badge.svg?branch=main)](https://github.com/juliorenner/osrm-operator/actions/workflows/go-gates.yml)
[![codecov](https://codecov.io/gh/juliorenner/osrm-operator/branch/main/graph/badge.svg)](https://codecov.io/gh/juliorenner/osrm-operator)

A Kubernetes operator for [OSRM](https://github.com/Project-OSRM/osrm-backend) (Open Source Routing
Machine) servers. You describe one routing server; the operator builds the map data, serves it, and
upgrades it with no downtime.

> [!WARNING]
> **Alpha, not validated for production.** The API is `v1alpha1` and may change between releases
> without a migration path. Try it on a test cluster first, and expect rough edges.

Both controllers work end to end.

**Documentation: <https://juliorenner.github.io/osrm-operator/>**

## What it does

You create one `OSRMDeployment`: region, profile, `sourceDate`, `backendVersion`, replicas. The
operator then:

- **Builds the map data.** It downloads the Geofabrik extract, compiles it in a Job, and keeps the
  result as a VolumeSnapshot. Each build is an immutable `OSRMDataset`.
- **Serves it.** It runs `osrm-routed` pods behind a ClusterIP Service. Each pod restores its own
  volume from the snapshot.
- **Upgrades with no downtime.** Change a dataset field (for example `sourceDate`) and a new dataset
  builds while the old one keeps serving. Traffic then swaps. By default the old dataset is kept for
  rollback (`spec.history.limit`, see [Roll back](https://juliorenner.github.io/osrm-operator/tasks/rollback/)).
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

Prerequisites: [kind](https://kind.sigs.k8s.io/), Docker, `kubectl`, `make`, Go, `git`, and network
access to GitHub. Every step below acts on the **current** kube context: check it first.

```bash
# 1. Create a Kind cluster (skip if you have one). It also switches kubectl to it.
kind create cluster --name osrm-dev
kubectl config current-context   # must print kind-osrm-dev before you go on

# 2. Install the snapshot stack (required).
make kind-install-snapshot

# 3. Build the image, load it, install the CRDs and deploy the operator.
make kind-deploy DEV_KIND_CLUSTER=osrm-dev

# 4. Apply an OSRMDeployment (replace <YYMMDD> with a published date, note 4).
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
    sourceDate: "<YYMMDD>"                  # placeholder: a published date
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
kill %1                                       # stop the port-forward (same shell as step 6)
kubectl delete osrmdeployment monaco
make kind-undeploy
kind delete cluster --name osrm-dev           # removes everything, snapshot stack included
```

Notes on the steps:

1. `kind-deploy` loads the image into the Kind cluster named in `DEV_KIND_CLUSTER` (default `kind`),
   then installs with `kubectl` into the current kube context. It also writes the image into
   `config/manager/kustomization.yaml`. If that is your only change to the file, undo it with
   `git checkout config/manager/kustomization.yaml`.
2. **Required.** Without the VolumeSnapshot CRDs the manager crash-loops, and the default
   `local-path` StorageClass cannot snapshot. This step installs into the current kube context:
   external-snapshotter, `csi-driver-host-path`, the `csi-hostpath-sc` StorageClass and the
   `csi-hostpath-snapclass` VolumeSnapshotClass.
3. Run `kind-deploy` again (not `kind-redeploy`) whenever CRDs or RBAC change.
4. `sourceDate` is a Geofabrik dated snapshot (`YYMMDD`). Daily files stay about a week,
   first-of-month files a few months, 1 January files for years: pick one on the [Monaco page](https://download.geofabrik.de/europe/monaco/index.html).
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

## Documentation

The site at <https://juliorenner.github.io/osrm-operator/> is built from [`docs/`](./docs/):

| Start here | Page |
| --- | --- |
| Try it on Kind | [Getting started](https://juliorenner.github.io/osrm-operator/getting-started/) |
| How it works | [Architecture](https://juliorenner.github.io/osrm-operator/concepts/architecture/), [How storage works](https://juliorenner.github.io/osrm-operator/concepts/storage/) |
| Every field | [API reference](https://juliorenner.github.io/osrm-operator/reference/api/) |
| Something is wrong | [Troubleshooting](https://juliorenner.github.io/osrm-operator/operations/troubleshooting/) |
| Why it is built this way | [Design decisions](https://juliorenner.github.io/osrm-operator/design/decisions/), [ADRs](./docs/adr/), [proposals](./docs/proposals/) |

To preview the site locally:

```bash
python3 -m venv bin/docs-venv && bin/docs-venv/bin/pip install -r hack/docs/requirements.txt
bin/docs-venv/bin/mkdocs serve     # http://127.0.0.1:8000
```

The API reference page is generated from the Go types: run `make api-docs` after editing `api/`.
