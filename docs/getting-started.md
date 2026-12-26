# Getting started

This page runs the operator on a local [Kind](https://kind.sigs.k8s.io/) cluster and serves one
small region. It takes a few minutes.

You need: a checkout of this repository, Docker, `kind`, `kubectl`, `make` and Go.

## 1. Create a cluster

```bash
kind create cluster --name osrm-dev
```

Skip this step if you already have a Kind cluster. Then use its name in place of `osrm-dev` below,
and make sure `kubectl` points at it (`kubectl config current-context` shows `kind-<name>`).

## 2. Install the snapshot stack

```bash
make kind-install-snapshot   # installs into the current kube context
```

This step is required. It installs into the current kube context:

- the VolumeSnapshot CRDs and the snapshot controller (external-snapshotter),
- the `csi-driver-host-path` CSI driver,
- the `csi-hostpath-sc` StorageClass and the `csi-hostpath-snapclass` VolumeSnapshotClass.

Without the VolumeSnapshot CRDs the operator does not start. The default `standard` StorageClass of
Kind cannot take snapshots. [Storage](concepts/storage.md) explains why snapshots are needed.

## 3. Deploy the operator

```bash
make kind-deploy DEV_KIND_CLUSTER=osrm-dev
```

This builds the operator image, loads it into Kind, installs the CRDs and deploys the operator.

## 4. Create an OSRMDeployment

`sourceDate` is a Geofabrik extract date (`YYMMDD`). Geofabrik keeps daily extracts for about a
week, first-of-month extracts for a few months, and 1 January extracts for years. Pick a recent date from the
[Monaco page](https://download.geofabrik.de/europe/monaco.html).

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
    sourceDate: "260830"        # change to a recent date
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

## 5. Watch it build and serve

```bash
kubectl get osrmdeployment monaco -w   # watches; press Ctrl-C to stop
kubectl get osrmdataset                # the build, named monaco-<hash>
```

The operator first builds an `OSRMDataset`, then starts the pods. `READY` turns `True` when the pods
serve traffic.

## 6. Send a request

The Service has the name of the resource and listens on port 80.

```bash
kubectl port-forward svc/monaco 8080:80 &
curl 'http://localhost:8080/route/v1/driving/7.4197,43.7307;7.4283,43.7420'
```

## 7. Try an upgrade

Change `sourceDate` to another available date and apply again. A new dataset builds while the old
one serves. Then the pods roll to the new one. See [Upgrade a dataset](tasks/upgrade-a-dataset.md).

## Clean up

```bash
kubectl delete osrmdeployment monaco
make kind-undeploy DEV_KIND_CLUSTER=osrm-dev
```

Deleting the `OSRMDeployment` deletes its datasets, snapshots and pods too.

## Next steps

- Start with a small region on Kind. A large region needs much more memory to compile than a
  Kind node has.
- To install on a real cluster, see [Install](install.md).
- For a full local test plan, see the [local testing runbook](local-testing.md).
