# Getting started

This page runs the operator on a local [Kind](https://kind.sigs.k8s.io/) cluster and serves one
small region. It takes a few minutes.

You need: a checkout of this repository, `git`, Docker, `kind`, `kubectl`, `make`, Go, and network
access to GitHub (step 3 downloads the snapshot stack from there).

This page runs the code of your checkout, which can be ahead of the latest release. To try the
released version instead, see [Try the released chart](#try-the-released-chart) below.

## 1. Create a cluster

```bash
kind create cluster --name osrm-dev
```

`kind create cluster` also switches `kubectl` to the new cluster. If you already have a Kind
cluster, skip this step and use its name in place of `osrm-dev` below.

## 2. Check the kube context

```bash
kubectl config current-context   # must print kind-osrm-dev
```

Do this before every step below. Every step acts on the **current** kube context, not on the
cluster you name. If it prints another cluster, for example a work cluster, switch first:

```bash
kubectl config use-context kind-osrm-dev
```

## 3. Install the snapshot stack

```bash
make kind-install-snapshot
```

This step is required. It installs into the current kube context:

- the VolumeSnapshot CRDs and the snapshot controller (external-snapshotter),
- the `csi-driver-host-path` CSI driver,
- the `csi-hostpath-sc` StorageClass and the `csi-hostpath-snapclass` VolumeSnapshotClass.

Without the VolumeSnapshot CRDs the operator does not start. The default `standard` StorageClass of
Kind cannot take snapshots. [Storage](concepts/storage.md) explains why snapshots are needed.

## 4. Deploy the operator

```bash
make kind-deploy DEV_KIND_CLUSTER=osrm-dev
```

This builds the operator image `osrm-operator:dev` and loads it into the Kind cluster named in
`DEV_KIND_CLUSTER`. Then it installs the CRDs and deploys the operator into the current kube
context.

It also writes the image name into `config/manager/kustomization.yaml` in your checkout. Do not
commit that change. `git diff config/manager/kustomization.yaml` shows it. If it is your only change
to that file, undo it with:

```bash
git checkout config/manager/kustomization.yaml
```

## 5. Create an OSRMDeployment

`sourceDate` is a Geofabrik extract date (`YYMMDD`). Replace `<YYMMDD>` below with a date listed on
the [Monaco page](https://download.geofabrik.de/europe/monaco/index.html). Geofabrik keeps daily
extracts for about a week, first-of-month extracts for a few months, and 1 January extracts for
years. A date with no extract fails the build with reason `SourceNotFound`.

```yaml
apiVersion: osrm.juliorenner/v1alpha1
kind: OSRMDeployment
metadata:
  name: monaco
  namespace: default
spec:
  dataset:
    region: europe/monaco       # tiny region: compiles in seconds
    profile: car
    backendVersion: v6.0.0      # a pinned image tag; "latest" is rejected
    sourceDate: "<YYMMDD>"      # placeholder: put a published date here
  serving:
    replicas: 1
  storage:
    storageClassName: csi-hostpath-sc
    snapshotClassName: csi-hostpath-snapclass
    size: 2Gi
```

Save it as `monaco.yaml` and apply it:

```bash
kubectl apply -f monaco.yaml
```

## 6. Watch it build and serve

```bash
kubectl get osrmdeployment monaco -w   # watches; press Ctrl-C to stop
kubectl get osrmdataset                # the build, named monaco-<hash>
```

The operator first builds an `OSRMDataset`, then starts the pods. `READY` turns `True` when the pods
serve traffic.

## 7. Send a request

The Service has the name of the resource and listens on port 80.

```bash
kubectl port-forward svc/monaco 8080:80 &   # runs in the background
curl 'http://localhost:8080/route/v1/driving/7.4197,43.7307;7.4283,43.7420'
```

## 8. Try an upgrade

Change `sourceDate` to another available date and apply again. A new dataset builds while the old
one serves. Then the pods roll to the new one. See [Upgrade a dataset](tasks/upgrade-a-dataset.md).

## Clean up

```bash
kill %1                          # stops the port-forward of step 7 (same shell)
kubectl delete osrmdeployment monaco
make kind-undeploy               # removes the operator and its CRDs from the current kube context
```

Deleting the `OSRMDeployment` deletes its datasets, snapshots and pods too. The snapshot stack of
step 3 stays. To remove everything, delete the Kind cluster:

```bash
kind delete cluster --name osrm-dev
```

## Try the released chart

To run the latest release instead of your checkout, do steps 1 to 3, then install the published
chart in place of step 4:

```bash
helm install osrm-operator oci://ghcr.io/juliorenner/charts/osrm-operator --version <version> \
  --namespace osrm-operator-system --create-namespace
```

`<version>` is a [release](https://github.com/juliorenner/osrm-operator/releases) without its `v`.
This needs `helm`. Step 3 already created a VolumeSnapshotClass, so the chart does not need to.
Then go on with step 5. To remove it, see [Install](install.md#remove-everything).

## Next steps

- Start with a small region on Kind. A large region needs much more memory to compile than a
  Kind node has.
- Each new dataset build downloads the whole region from Geofabrik. Read
  [Download responsibly](operations/download-responsibly.md) before you build large regions or
  schedule upgrades.
- To install on a real cluster, see [Install](install.md).
