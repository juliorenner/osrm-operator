# Install

The operator installs with Helm. Each GitHub release also attaches an `install.yaml` for
`kubectl apply`.

## Before you install

The chart does not install the snapshot stack. The cluster needs these first:

| Prerequisite | Why |
| --- | --- |
| The VolumeSnapshot CRDs and the snapshot controller | The operator keeps each build as a VolumeSnapshot. Without the CRDs the manager cannot start. |
| A CSI StorageClass that can take snapshots | Builds and serving disks use it. It must bind `WaitForFirstConsumer`. |
| A VolumeSnapshotClass for that CSI driver, or `snapshotClass.create=true` | Snapshots are taken with it. If the cluster has none, the chart can create one ([below](#a-cluster-with-no-volumesnapshotclass)). |

[Storage](concepts/storage.md#what-the-cluster-must-provide) explains each requirement.

## Install with Helm

```bash
helm install osrm-operator oci://ghcr.io/juliorenner/charts/osrm-operator --version <version> \
  --namespace osrm-operator-system --create-namespace
```

- `<version>` is a [release](https://github.com/juliorenner/osrm-operator/releases) without its
  `v`. Release `v0.2.0` is chart `0.2.0`.
- The chart runs the image of the same version: `ghcr.io/juliorenner/osrm-operator:<version>`.
- Install one release per namespace.

### A cluster with no VolumeSnapshotClass

Some clusters have the snapshot CRDs, the snapshot controller and a CSI driver, but no
VolumeSnapshotClass. GKE is one. The chart can create the class:

```bash
helm install osrm-operator oci://ghcr.io/juliorenner/charts/osrm-operator --version <version> \
  --namespace osrm-operator-system --create-namespace \
  --set snapshotClass.create=true --set snapshotClass.cloud=gcp --set snapshotClass.default=true
```

`snapshotClass.cloud` accepts `gcp`, `aws` or `azure`. For another driver, set
`snapshotClass.driver`. The [chart README](../charts/chart/README.md#snapshot-class) has the details
and the caveats about default classes.

## Watch all namespaces or one

| Mode | Value | RBAC the chart creates |
| --- | --- | --- |
| All namespaces (default) | `watchNamespace=""` | A ClusterRole for the manager. |
| One namespace | `watchNamespace=<ns>` | A Role in `<ns>`, plus a small ClusterRole to read StorageClasses and VolumeSnapshotClasses. These have no namespace, so a Role cannot grant them. |

In both modes the metrics auth ClusterRoles stay cluster-wide: token and access reviews have no
namespace. The namespace in `watchNamespace` must exist.

To scope several namespaces, install one release per namespace, each with its own
`watchNamespace`. Set `crd.enabled=false` on all releases but one. The snapshot class is
cluster-wide too: set `snapshotClass.create=true` on one release only, or give each release its own
`snapshotClass.name`.

The manager only gets the permissions it needs: what its code calls, plus what Kubernetes requires
for owner references and events ([ADR-0006](adr/0006-rbac-least-privilege.md)).

## Metrics

The chart serves `/metrics` on port 8443 over HTTPS, behind Kubernetes authentication and
authorization.

- Bind the chart's metrics reader ClusterRole to the ServiceAccount of your Prometheus. Its name is
  `<release>-osrm-operator-metrics-reader`. When the release name contains `osrm-operator`, as
  above, it is `<release>-metrics-reader`. `fullnameOverride` replaces the prefix. To find it:
  `kubectl get clusterrole | grep metrics-reader`.
- Set `prometheus.enabled=true` to create a ServiceMonitor. It needs the prometheus-operator CRDs.

The metrics are listed on [Metrics](operations/metrics.md).

## Upgrade and uninstall

- `helm upgrade` applies CRD changes.
- `helm uninstall` keeps the CRDs by default (`crd.keep=true`). Your `OSRMDeployment` and
  `OSRMDataset` objects, and the pods they own, keep running, but nothing reconciles them until you
  install again.
- A snapshot class the chart created also stays when the CRDs are kept or `crd.enabled=false`.
- The leader-election Lease outlives the release: the manager creates it, not Helm. Delete the
  release namespace to remove it.

## All chart values

The [chart README](../charts/chart/README.md) lists every value, every object the chart creates, and
how to install from a checkout.
