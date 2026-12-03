# osrm-operator Helm chart

Installs the operator: the two CRDs, RBAC, the manager Deployment and its metrics Service.

It does not install the snapshot stack. The cluster needs the VolumeSnapshot CRDs, the snapshot
controller, a snapshot-capable CSI StorageClass and a VolumeSnapshotClass first. Without the
VolumeSnapshot CRDs the manager cannot start.

## Install

Install one release per namespace. Two releases in one namespace share the leader-election
Lease and select each other's pods, so only one would reconcile. To scope several namespaces,
give each release its own namespace and its own `watchNamespace`; set `crd.enabled=false` on all
but one.

```bash
helm install osrm-operator ./charts/chart \
  --namespace osrm-operator-system --create-namespace \
  --set manager.image.repository=<registry>/osrm-operator \
  --set manager.image.tag=<tag>
```

No image is published yet. Build and push one with `make docker-build docker-push IMG=...`.

## Values

| Value | Default | What it does |
| --- | --- | --- |
| `manager.image.repository`, `manager.image.tag` | `controller`, `Chart.appVersion` | The manager image. The default is a placeholder: set both. |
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

## Upgrade and uninstall

- `helm upgrade` applies CRD changes: the CRDs are templates, not files under `crds/`.
- `helm uninstall` removes everything the chart created except the CRDs (`crd.keep`). The CRs and
  the OSRM workloads they own keep running, unreconciled, until you reinstall.
- One namespaced object outlives the release: the leader-election Lease
  `e9cbfc72.juliorenner`. The manager creates it at runtime, so Helm does not own it. Delete the
  release namespace to remove it.

## Maintaining the chart

The chart is scaffolded from `config/` by `kubebuilder edit --plugins=helm/v2-alpha
--output-dir=charts`. `make chart-drift` (part of `make kube-linter`) fails when the chart's CRDs, its
manager rules or `cluster-reads` no longer match `config/`. Then re-run the plugin with `--force`
and restore these hand edits, which the regenerate overwrites:

- `values.yaml`: `watchNamespace` and its comment, in place of `rbac.namespaced`; the
  `certManager` comment.
- `templates/_helpers.tpl`: `serviceAccountName` tests `eq .Values.serviceAccount.enabled false`.
- `templates/manager/manager.yaml`: the `--watch-namespace` arg.
- `templates/rbac/*.yaml`: every `.Values.rbac.namespaced` becomes `.Values.watchNamespace`, and
  the Role's namespace is `.Values.watchNamespace`, not `.Release.Namespace`.
- `templates/NOTES.txt`: the manager and CRD lines, and the image, scope and prerequisite notes.
- This README, `values.schema.json` and `templates/rbac/cluster-reads.yaml` are hand-written; the
  plugin leaves them. Edit `cluster-reads.yaml` by hand when its two rules change.

The plugin runs `make build-installer` itself, which sets the image in
`config/manager/kustomization.yaml`. Revert that file and the plugin's new
`.github/workflows/test-chart.yml` before committing.

Bump `version` in `Chart.yaml` on every chart change.
