# osrm-operator Helm chart

Installs the operator: the two CRDs, RBAC, the manager Deployment and its metrics Service.

It does not install the snapshot stack. The cluster needs the VolumeSnapshot CRDs, the snapshot
controller and a snapshot-capable CSI StorageClass first. It also needs a VolumeSnapshotClass,
unless the chart creates one (see [Snapshot class](#snapshot-class)). Without the VolumeSnapshot
CRDs the manager cannot start.

## Install

Install one release per namespace. Two releases in one namespace share the leader-election
Lease and select each other's pods, so only one would reconcile. To scope several namespaces,
give each release its own namespace and its own `watchNamespace`; set `crd.enabled=false` on all
but one. The snapshot class is cluster-wide too: set `snapshotClass.create=true` on one release
only, or give each release its own `snapshotClass.name`.

```bash
helm install osrm-operator oci://ghcr.io/juliorenner/charts/osrm-operator --version <version> \
  --namespace osrm-operator-system --create-namespace
```

`<version>` is a release without its `v`: release `v0.2.0` is chart `0.2.0`. The chart runs the
manager image of the same version, `ghcr.io/juliorenner/osrm-operator:<version>`.

To install from a checkout instead, with an image you built and pushed
(`make docker-build docker-push IMG=<registry>/osrm-operator:<tag>`):

```bash
helm install osrm-operator ./charts/chart \
  --namespace osrm-operator-system --create-namespace \
  --set manager.image.repository=<registry>/osrm-operator \
  --set manager.image.tag=<tag>
```

## Values

| Value | Default | What it does |
| --- | --- | --- |
| `manager.image.repository`, `manager.image.tag` | `ghcr.io/juliorenner/osrm-operator`, `Chart.appVersion` | The manager image. The default is the published image of the chart's version. |
| `manager.replicas` | `1` | Manager pods. Only the leader reconciles; the others wait for the lease. |
| `manager.args` | `[--leader-elect]` | Extra manager flags. Keep `--leader-elect` when `replicas` > 1. |
| `manager.resources` | 10m/64Mi requests, 500m/128Mi limits | Manager CPU and memory. |
| `manager.nodeSelector`, `manager.tolerations`, `manager.affinity` | empty | Where the manager runs. |
| `watchNamespace` | `""` | Empty: every namespace, with a ClusterRole. A name: only that namespace, with a Role there plus a ClusterRole for StorageClasses and VolumeSnapshotClasses. The namespace must exist. The metrics auth ClusterRoles stay cluster-wide in both modes: token and access reviews have no namespace. |
| `crd.enabled` | `true` | Install the CRDs. Set `false` when something else manages them. |
| `crd.keep` | `true` | `helm uninstall` keeps the CRDs, and so every OSRMDataset and OSRMDeployment. |
| `metrics.enabled`, `metrics.secure` | `true`, `true` | The `/metrics` endpoint on 8443, HTTPS with Kubernetes authn/authz. |
| `prometheus.enabled` | `false` | A ServiceMonitor. Needs the prometheus-operator CRDs. |
| `rbac.helpers.enabled` | `false` | Admin, editor and viewer roles for the two CRDs: ClusterRoles, or Roles in `watchNamespace`. |
| `networkPolicy.enabled` | `false` | Allow ingress to the metrics port only from namespaces labelled `metrics: enabled`. |
| `certManager.enabled` | `false` | Not supported yet: the chart creates no Certificate, so leave it `false`. |
| `snapshotClass.create` | `false` | Create a VolumeSnapshotClass. See [Snapshot class](#snapshot-class). |
| `snapshotClass.name` | `osrm-snapshots` | The class name. Put it in `spec.storage.snapshotClassName`. |
| `snapshotClass.cloud` | `""` | `gcp`, `aws` or `azure`: picks that cloud's disk CSI driver. If set, it must be one of these, even when `driver` is set. |
| `snapshotClass.driver` | `""` | Any CSI driver name. When set, it is used instead of the driver from `cloud`. |
| `snapshotClass.deletionPolicy` | `Delete` | `Delete` or `Retain`: what happens to the stored snapshot when its VolumeSnapshot is deleted. |
| `snapshotClass.default` | `false` | Make it the cluster's default VolumeSnapshotClass. |
| `snapshotClass.parameters` | `{}` | Driver parameters, passed as strings. |

## Snapshot class

Some clusters have the snapshot CRDs, the snapshot controller and a CSI driver, but no
VolumeSnapshotClass. GKE is one. There an OSRMDataset fails with `SnapshotClassNotFound`.
`snapshotClass.create=true` makes the chart create the class. It is off by default.

Set `cloud` or `driver`. With neither, with an empty `name`, or with an unknown `cloud` or
`deletionPolicy`, the install fails with a message that names the setting. A `deletionPolicy` set to `null` means `Delete`.

| `cloud` | CSI driver |
| --- | --- |
| `gcp` | `pd.csi.storage.gke.io` (Compute Engine persistent disk) |
| `aws` | `ebs.csi.aws.com` (Amazon EBS) |
| `azure` | `disk.csi.azure.com` (Azure Disk) |

The class is not used on its own. Either set `spec.storage.snapshotClassName` to its name in each
OSRMDataset and OSRMDeployment, or set `default: true` so it becomes the class used when
`snapshotClassName` is empty. The default applies only to volumes of the class's CSI driver. Do not
set `default: true` if the cluster already has a default class for the same driver: with two,
snapshots without a class name fail.

On GKE:

```bash
helm install osrm-operator oci://ghcr.io/juliorenner/charts/osrm-operator --version <version> \
  --namespace osrm-operator-system --create-namespace \
  --set snapshotClass.create=true --set snapshotClass.cloud=gcp --set snapshotClass.default=true
```

With another CSI driver, here the host-path driver used on Kind:

```yaml
snapshotClass:
  create: true
  driver: hostpath.csi.k8s.io
  deletionPolicy: Delete
```

`helm uninstall` keeps the class whenever the CRDs outlive the release: `crd.keep` is `true` (the
default) or `crd.enabled` is `false`. The VolumeSnapshots outlive it too and still name the class.
Delete it by hand after the snapshots: `kubectl delete volumesnapshotclass <snapshotClass.name>`.

A kept class is also left behind when an upgrade turns `create` off or changes `name`. It stays
the default class if it was one. Only a release with the same name and namespace takes a kept
class back; any other release fails to install it, as the name is taken.

So before you change `name`, or turn `create` off, on a class with `default: true`, remove the old
class's default annotation or delete the old class. Otherwise the cluster can end up with two
default classes for one driver, and snapshots without a class name fail:

```bash
kubectl annotate volumesnapshotclass <old name> snapshot.storage.kubernetes.io/is-default-class-
kubectl delete volumesnapshotclass <old name>   # or this, once no VolumeSnapshot names it
```

## What the chart installs

A default install creates 12 objects. The rest appear only when you turn a value on.

| Object | Installed when | Why |
| --- | --- | --- |
| Deployment, ServiceAccount | always | The manager. |
| 2 CRDs | `crd.enabled` (default) | OSRMDataset and OSRMDeployment. |
| `manager-role` and its binding | always | What the manager reads and writes. A ClusterRole, or a Role in `watchNamespace`. |
| `leader-election-role` and its binding | always | A Role in the release namespace for the Lease that lets only one manager pod reconcile. |
| `cluster-reads` and its binding | `watchNamespace` is set | StorageClasses and VolumeSnapshotClasses have no namespace, so a Role cannot grant them. |
| metrics Service | `metrics.enabled` (default) | A ClusterIP Service: reachable inside the cluster only. The chart has no value that makes it a LoadBalancer or NodePort. |
| `metrics-auth-role` and its binding | `metrics.secure` (default) | Lets the manager check the token and the permission of whoever scrapes `/metrics`. |
| `metrics-reader` | `metrics.secure` (default) | Bound to nothing. Bind it to your Prometheus ServiceAccount to let it scrape. |
| 6 admin, editor and viewer roles | `rbac.helpers.enabled` | For people, not for the manager: roles a cluster admin can bind to give a user access to the two kinds. |
| ServiceMonitor | `prometheus.enabled` | Scraping by prometheus-operator. |
| NetworkPolicy | `networkPolicy.enabled` | Limits who reaches the metrics port. |
| VolumeSnapshotClass | `snapshotClass.create` | For clusters with a CSI driver but no snapshot class. Helm creates it; the manager only reads it. |

Leader election is on by default (`--leader-elect` in `manager.args`). With one replica it still
matters: during an upgrade the old and the new pod run together for a moment, and only the lease
holder reconciles.

`manager.enabled=false` installs the CRDs and RBAC without the manager. Use it to run the manager
from your machine against the cluster (`make run`), or to keep the CRDs in a release of their own.

`values.schema.json` makes Helm reject two mistakes that would otherwise fail late or silently: a
`watchNamespace` that is not a valid namespace name, and a disabled ServiceAccount with no `name`.
It does not describe every value.

## Upgrade and uninstall

- `helm upgrade` applies CRD changes: the CRDs are templates, not files under `crds/`.
- Before an upgrade changes `snapshotClass.name` or turns `snapshotClass.create` off on a default
  class, remove the old class's default annotation or delete it (see [Snapshot class](#snapshot-class)).
- `helm uninstall` removes everything the chart created except the CRDs (`crd.keep`) and the
  snapshot class (`crd.keep`, or `crd.enabled=false`). The CRs and the OSRM workloads they own
  keep running, unreconciled, until you reinstall.
- One namespaced object outlives the release: the leader-election Lease
  `e9cbfc72.juliorenner`. The manager creates it at runtime, so Helm does not own it. Delete the
  release namespace to remove it.

## Maintaining the chart

The chart is scaffolded from `config/` by `kubebuilder edit --plugins=helm/v2-alpha
--output-dir=charts`. `make chart-drift` (part of `make kube-linter`) fails when the chart's CRDs, its
manager rules or `cluster-reads` no longer match `config/`. Then re-run the plugin with `--force`
and restore these hand edits, which the regenerate overwrites:

- `values.yaml`: `watchNamespace` and its comment, in place of `rbac.namespaced`; the
  `certManager` comment; `manager.image.repository` is `ghcr.io/juliorenner/osrm-operator` and
  its comment, in place of the placeholder `controller`; the `snapshotClass` block and its
  comments.
- `templates/_helpers.tpl`: `serviceAccountName` tests `eq .Values.serviceAccount.enabled false`.
- `templates/manager/manager.yaml`: the `--watch-namespace` arg.
- `templates/rbac/*.yaml`: every `.Values.rbac.namespaced` becomes `.Values.watchNamespace`, and
  the Role's namespace is `.Values.watchNamespace`, not `.Release.Namespace`.
- `templates/NOTES.txt`: the manager and CRD lines, the scope and prerequisite notes, and the
  image warning, which names the published image.
- This README, `values.schema.json`, `templates/rbac/cluster-reads.yaml` and
  `templates/snapshot-class/volume-snapshot-class.yaml` are hand-written; the plugin leaves them.
  Edit `cluster-reads.yaml` by hand when its two rules change.

The plugin runs `make build-installer` itself, which sets the image in
`config/manager/kustomization.yaml`. Revert that file and the plugin's new
`.github/workflows/test-chart.yml` before committing.

Bump `version` in `Chart.yaml` on every chart change. A release overrides it: the release workflow
packages the chart with `version` and `appVersion` taken from the release tag.

## Releasing

Publishing a GitHub release publishes the image and the chart.
[`.github/workflows/release.yml`](../../.github/workflows/release.yml) does the work.

Release Drafter keeps one draft release up to date on every merge to `main`
([`.github/release-drafter.yml`](../../.github/release-drafter.yml)). The draft is the changelog:

- **Notes:** one line per merged PR, grouped by its label (Breaking Changes, Features, Bug Fixes,
  Documentation, Maintenance), then the install commands for that version.
- **Version:** worked out from the same labels. `feature` or `breaking` raises the minor version,
  anything else the patch version. Before v1 a breaking change does not raise the major version.

To release:

1. Merge everything the release needs to `main`.
2. On GitHub, open the draft under Releases. Check the tag (`vX.Y.Z`, on `main`) and the notes. If
   you change the tag, change the version in the install commands too. A pre-release tag such as
   `v0.2.0-rc.1` works.
3. Publish it. The workflow pushes `ghcr.io/juliorenner/osrm-operator:X.Y.Z` (linux/amd64 and
   linux/arm64), then chart `X.Y.Z` to `oci://ghcr.io/juliorenner/charts/osrm-operator`. It then
   attaches two files to the release: the chart (`osrm-operator-X.Y.Z.tgz`) and `install.yaml`,
   the same install for `kubectl apply -f`.
4. Check that the Release workflow run is green, then install the chart (see Install).

After the first release only: both ghcr packages start private. Make `osrm-operator` and
`charts/osrm-operator` public once, in the package settings on GitHub (Package settings, Danger
Zone, Change visibility). Until then an install without registry credentials fails.

If the run fails, re-run it from the Actions tab. The image is pushed before the chart, so a
failed run never leaves a chart without its image.
