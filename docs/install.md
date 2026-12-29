# Install

The operator installs with Helm. Each GitHub release also attaches an `install.yaml` for
`kubectl apply` ([below](#install-with-installyaml)).

Before any command on this page, check that `kubectl config current-context` prints the cluster you
mean. `helm` and `kubectl` act on the current context. To try the operator on a local Kind cluster,
see [Getting started](getting-started.md#try-the-released-chart).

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
- Install one release per namespace, and give each release its own name
  ([several namespaces](#watch-all-namespaces-or-one)).

### Install with install.yaml

```bash
kubectl apply -f https://github.com/juliorenner/osrm-operator/releases/download/v<version>/install.yaml
```

It installs the CRDs, the RBAC and the manager in the namespace `osrm-operator-system`, with the
image of the same version. It has no values: it watches all namespaces and creates no snapshot
class.

!!! warning
    Deleting what this file installed (`kubectl delete -f` with the same URL) also deletes both
    CRDs. That deletes every `OSRMDeployment` and `OSRMDataset` in the cluster, and with them their
    pods, disks and snapshots. Helm keeps the CRDs by default; this file does not.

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
`watchNamespace`. Set `crd.enabled=false` on all releases but one.

Give each release its own name. Some ClusterRoles are named after the release, so a second release
with the same name fails to install, even in another namespace:

```bash
helm install osrm-operator-team-a oci://ghcr.io/juliorenner/charts/osrm-operator --version <version> \
  --namespace osrm-operator-team-a --create-namespace \
  --set watchNamespace=team-a --set crd.enabled=false
```

The snapshot class is cluster-wide too: set `snapshotClass.create=true` on one release only, or
give each release its own `snapshotClass.name`.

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

To check the endpoint by hand, with the release name `osrm-operator` used above:

```bash
kubectl create serviceaccount metrics-check -n osrm-operator-system
kubectl create clusterrolebinding metrics-check --clusterrole=osrm-operator-metrics-reader \
  --serviceaccount=osrm-operator-system:metrics-check
kubectl port-forward -n osrm-operator-system svc/osrm-operator-controller-manager-metrics-service 8443:8443 &
curl -k -H "Authorization: Bearer $(kubectl create token metrics-check -n osrm-operator-system)" \
  https://localhost:8443/metrics
```

With no token the endpoint answers `401`, and with a token that has no binding it answers `403`.
`-k` skips the certificate check: the manager serves a self-signed certificate by default. When
done, stop the port-forward (`kill %1`) and delete the binding and the ServiceAccount.

The metrics are listed on [Metrics](operations/metrics.md).

## Upgrade and uninstall

- `helm upgrade` applies CRD changes.
- `helm uninstall` keeps the CRDs by default (`crd.keep=true`). Your `OSRMDeployment` and
  `OSRMDataset` objects, and the pods they own, keep running, but nothing reconciles them until you
  install again.
- A snapshot class the chart created also stays when the CRDs are kept or `crd.enabled=false`.
- The leader-election Lease outlives the release: the manager creates it, not Helm. Delete the
  release namespace to remove it.

### Version notes

| Release | Change |
| --- | --- |
| `v0.5.0` | The probes are configurable in `spec.serving.probes`. The default startup window drops from 40 to 15 minutes, and the default progress deadline from 45 to 20 minutes ([Give pods more time to start](tasks/slow-start.md)). |
| `v0.5.0` | The upstream check asks a date again after a timeout, a network error, a 5xx or a 429, up to 3 attempts. Before, the first such answer failed the check. |
| `v0.5.1` | A VolumeSnapshot error is waited on for up to 2 hours before the build fails. Before, the first error failed the build. |
| `v0.6.0` | `spec.upgrade.schedule` accepts only schedules that fire at most once a month: one day of the month and `*` for the weekday, or `@monthly` / `@yearly` / `@annually` ([Schedule upgrades](tasks/scheduled-upgrades.md)). Each new date is a full download of the region, and Geofabrik blocks addresses that download too much. On a deployment that follows upstream (no `sourceDate`), a daily or weekly schedule already saved keeps working and keeps firing at its old rate until someone edits it; from then on only a monthly schedule is accepted. Other edits to the deployment, and status and scale writes, are not blocked by it (checked on Kubernetes 1.30, 1.31, 1.32, 1.33, 1.34 and 1.36). Change it to a monthly one when you upgrade. |
| `v0.7.0` | **Breaking.** `spec.serving.extraArgs` is removed and dropped from saved deployments; flags move to `spec.serving.args`, where `--threads` and `--max-table-size` are typed fields ([Upgrading to `v0.7.0`](#upgrading-to-v070)). Unset, `args.threads` is the CPU limit × 2, rounded up, at least 4, and not passed with no CPU limit above zero ([Threads](concepts/serving-pods.md#threads)); unset, `args.maxTableSize` is not passed. With a CPU limit above half the node's CPUs, or any CPU limit on a node with fewer than 4 CPUs, pods now run more threads than before, and each thread costs memory. Deployments with a CPU limit or `extraArgs` roll once. |

### Upgrading to `v0.7.0`

Only deployments that use `spec.serving.extraArgs` need steps. Each flag moves to `spec.serving.args`:

```diff
 spec:
   serving:
-    extraArgs: ["--max-table-size", "8000", "--threads", "10", "--max-matching-size", "1000"]
+    args:
+      threads: 10
+      maxTableSize: 8000
+      extra:
+        - name: max-matching-size
+          value: "1000"
```

| Old form in `extraArgs` | New form |
| --- | --- |
| `"--max-matching-size", "1000"` (two items) | one entry: `{name: max-matching-size, value: "1000"}` |
| `"--max-matching-size=1000"` | the same one entry |
| a short flag, such as `"-l", "WARNING"` | the long name: `{name: verbosity, value: WARNING}` |
| `"--threads", "10"`, `"--threads=10"` or `"-t", "10"` | `args.threads: 10`. `extra` rejects `threads` |
| `"--max-table-size", "8000"` or `"--max-table-size=8000"` | `args.maxTableSize: 8000`. `extra` rejects `max-table-size` |
| a flag with several values after it | one entry per value, same name ([Extra osrm-routed flags](concepts/load-modes-and-algorithm.md#extra-osrm-routed-flags)) |

A dropped `--threads` is not an error: the count goes back to the CPU limit × 2 (at least 4), or,
with no CPU limit, to the node's CPU count. A dropped `--max-table-size` goes back to `osrm-routed`'s
default of 100 coordinates: a larger `/table` request gets `TooBig` until `args.maxTableSize` is set.

The old CRD does not know `args`, so the edit can only be made once the new CRD is in. To avoid a
roll without the flags in between:

1. List the old values, before anything else. Once the new CRD is in, the API no longer shows them:

    ```bash
    kubectl get osrmdeployments -A -o jsonpath='{range .items[*]}{.metadata.namespace}/{.metadata.name} {.spec.serving.extraArgs}{"\n"}{end}'
    ```

    Edit the source manifests (git, Helm values, a GitOps repository) now, but merge or sync them
    only at step 4: a manifest with `args` fails against the old CRD, and one that still has
    `extraArgs` fails the next `kubectl apply` against the new one. With GitOps, pause sync and
    self-heal for the manager from step 2 to step 5, and for these deployments from step 2 until
    you sync them at step 4.

2. Stop every manager that watches these deployments: one per release, and the CRD is shared by all
   of them. For each one:
   `kubectl -n <namespace> scale deploy/<manager> --replicas=0`
   (`osrm-operator-controller-manager` after an `install.yaml` install; `kubectl -n <namespace> get deploy`
   finds it after a Helm install).
3. Apply the new `OSRMDeployment` CRD, once. After a Helm install, render it with the release's own
   name and values, as in [Upgrading to `v0.5.0`](#upgrading-to-v050), with `--version 0.7.0`.
   With `crd.enabled=false` that render is empty, because the release does not own the CRDs: apply
   the CRD the way you manage it, for example with the `install.yaml` command.
   After an `install.yaml` install:

    ```bash
    kubectl apply --server-side -f https://raw.githubusercontent.com/juliorenner/osrm-operator/v0.7.0/config/crd/bases/osrm.juliorenner_osrmdeployments.yaml
    ```

4. Set `spec.serving.args` on those deployments: merge or sync the edited source manifests now.
5. Upgrade each release: `helm upgrade`, or apply the new `install.yaml`. It starts the manager
   again. Each deployment with a CPU limit or flags rolls once.

Without steps 2 and 4, the pods roll once without the flags. Until you set `args`, requests that need
a flag fail: with `--max-table-size` gone, a `/table` request over 100 coordinates gets `TooBig`.
Setting `args` then rolls the pods again.

What was run on Kind for this release:

| Path | Run? |
| --- | --- |
| `install.yaml`, steps 1 to 5 (`v0.6.0` with `extraArgs: ["--max-table-size", "8000", "--threads", "10"]`, the edited manifest applied with `kubectl apply` at step 4) | yes: nothing rolled until step 5, then the pods rolled once to `--threads 10 --max-table-size 8000`, and a 120-coordinate `/table` answered `Ok` |
| `kubectl apply` of the CRDs and manager from source (`make install`, `make deploy`), steps 1 to 5 | yes |
| Helm, steps 2, 3 and 5 | yes, with no deployment: no conflict, the manager back at 1 replica |
| Skipping steps 2 and 4 | no |
| Several releases sharing the CRD | no |

How the API server treats a manifest that still has `extraArgs`, once the new CRD is in:

| Client | Result |
| --- | --- |
| `kubectl apply` (strict, the default) | rejected: `strict decoding error: unknown field "spec.serving.extraArgs"` |
| `kubectl apply --validate=ignore` | accepted; `extraArgs` dropped without a word |
| a client that sets no field validation | accepted; `extraArgs` dropped |

### Upgrading to `v0.5.0`

The default startup window drops from 40 to 15 minutes, and the startup probe is part of the pod
template. So the upgrade rolls every serving pod of every `OSRMDeployment` that keeps the default,
once. Old pods keep serving during the roll.

| Your region loads in | Before you upgrade |
| --- | --- |
| Under 15 minutes | Nothing. Expect one roll. |
| Over 15 minutes, or you want no roll | Keep the old 40-minute window with the steps below. Nothing rolls. |

Do the three steps back to back:

1. Apply the new `OSRMDeployment` CRD on its own. The old CRD does not know the probe fields and
   drops them. After a Helm install, render it with the release's own name and values:

    ```bash
    helm get values <release> --namespace <release-namespace> -o yaml > values.yaml
    helm template <release> oci://ghcr.io/juliorenner/charts/osrm-operator --version 0.5.0 -f values.yaml \
      --show-only templates/crd/osrmdeployments.osrm.juliorenner.yaml \
      | kubectl apply --server-side --field-manager=helm -f -
    ```

    After an `install.yaml` install:

    ```bash
    kubectl apply --server-side -f https://raw.githubusercontent.com/juliorenner/osrm-operator/v0.5.0/config/crd/bases/osrm.juliorenner_osrmdeployments.yaml
    ```

2. Set `spec.serving.probes.startup.failureThreshold: 1200` on those `OSRMDeployment`s. With the
   default 2-second period, that is the old 40-minute window and the exact old pod template.
3. Upgrade the operator: `helm upgrade`, or apply the new `install.yaml`.

Helm notes:

- With `crd.enabled=false` the render is empty, because the release does not own the CRDs. Apply
  the CRD the way you manage it, for example with the `install.yaml` command.
- The field manager must be `helm`. On a release installed by Helm 3, add `--force-conflicts` if
  the apply reports a conflict.
- Until step 3, the hand-applied CRD lacks Helm's ownership labels. `helm upgrade` puts them back.
- If the CRD was already applied under another field manager, a `helm upgrade` that changes the
  CRD fails with a conflict. Run that upgrade once with `--force-conflicts`.

### Remove everything

After a Helm install:

```bash
helm uninstall osrm-operator --namespace osrm-operator-system
kubectl delete crd osrmdeployments.osrm.juliorenner osrmdatasets.osrm.juliorenner
kubectl delete namespace osrm-operator-system
```

- Deleting the CRDs deletes every `OSRMDeployment` and `OSRMDataset` in the cluster. Kubernetes
  then deletes the objects they own: pods, disks, Jobs and snapshots. Do this only if you want all
  the data gone.
- A snapshot class the chart created stays: `kubectl delete volumesnapshotclass osrm-snapshots`
  (or the `snapshotClass.name` you set). Delete it last, once the snapshots are gone.
- Remove any binding you made to the metrics reader role yourself.

After an `install.yaml` install, one command removes everything it installed, the namespace and the
CRDs included, so every `OSRMDeployment` and `OSRMDataset` goes too:

```bash
kubectl delete -f https://github.com/juliorenner/osrm-operator/releases/download/v<version>/install.yaml
```

## All chart values

The [chart README](../charts/chart/README.md) lists every value, every object the chart creates, and
how to install from a checkout.
