# Local testing & verification

How to exercise the operator on a real cluster before pushing. This is the executable form of
[ADR-0007](./adr/0007-verification-and-static-analysis.md): tests are necessary but not sufficient — confirm
real behavior on [Kind](https://kind.sigs.k8s.io/).

Throughout, `<name>` is your Kind cluster name. The Makefile defaults `DEV_KIND_CLUSTER` to `kind`; pass
`DEV_KIND_CLUSTER=<name>` to target a different cluster.

## 1. Prerequisites (once per cluster)

```bash
kind create cluster --name <name>          # if you don't have one

# Snapshot stack — HARD prerequisite. The controller Owns(VolumeSnapshot); without the
# external-snapshotter CRDs the manager crash-loops. This also installs a snapshot-capable
# StorageClass (csi-hostpath-sc) + VolumeSnapshotClass (csi-hostpath-snapclass).
make kind-install-snapshot DEV_KIND_CLUSTER=<name>
```

## 2. Deploy the operator

```bash
make kind-deploy DEV_KIND_CLUSTER=<name>     # build + load image + install CRDs/RBAC + rollout
# code-only changes (no CRD/RBAC change): make kind-redeploy DEV_KIND_CLUSTER=<name>
```

Use `kind-deploy` (not `kind-redeploy`) whenever `*_types.go`, markers, or RBAC changed.

## 3. Exercise it — happy path

`sourceDate` is a Geofabrik dated snapshot (`YYMMDD`). Geofabrik publishes with a 1–2 day lag and keeps
extracts ~90 days, so use **a date a few days in the past** (replace the example below), and a tiny region
(`europe/monaco` compiles in seconds).

```bash
cat <<'EOF' | kubectl --context kind-<name> apply -f -
apiVersion: osrm.juliorenner/v1alpha1
kind: OSRMDataset
metadata: {name: happy, namespace: default}
spec:
  region: "europe/monaco"
  profile: "car"
  sourceDate: "260802"          # ← replace with a date a few days ago (YYMMDD)
  storage: {storageClassName: csi-hostpath-sc, snapshotClassName: csi-hostpath-snapclass, size: 2Gi}
EOF

kubectl --context kind-<name> wait --for=condition=Finished osrmdataset/happy --timeout=240s
kubectl --context kind-<name> get osrmdataset happy
```

Expect: `FINISHED=True`, `REASON=Succeeded`; the build PVC (`happy-build`) reclaimed (`Terminating`/gone); the
VolumeSnapshot `happy` `READYTOUSE=true`. Spot-check non-root execution:

```bash
POD=$(kubectl --context kind-<name> get pods -l job-name=happy-compile -o jsonpath='{.items[0].metadata.name}')
kubectl --context kind-<name> get pod "$POD" -o jsonpath='{.spec.containers[0].securityContext.readOnlyRootFilesystem}{"\n"}'  # true
```

## 4. Exercise it — failure path (SourceNotFound)

**Any date in the future** has no published extract, so it 404s — use one (replace the example below).
Confirms the terminal failure path ([ADR-0004](./adr/0004-job-failure-semantics.md)).

```bash
cat <<'EOF' | kubectl --context kind-<name> apply -f -
apiVersion: osrm.juliorenner/v1alpha1
kind: OSRMDataset
metadata: {name: baddate, namespace: default}
spec:
  region: "europe/monaco"
  profile: "car"
  sourceDate: "270101"          # ← replace with any date in the future (YYMMDD)
  storage: {storageClassName: csi-hostpath-sc, snapshotClassName: csi-hostpath-snapclass, size: 2Gi}
EOF

kubectl --context kind-<name> wait --for=condition=Finished osrmdataset/baddate --timeout=120s
kubectl --context kind-<name> get osrmdataset baddate       # FINISHED=True, REASON=SourceNotFound
```

Expect the download initContainer to exit `44` and the main container to never start (single pod, no retries).

## 5. Check for RBAC gaps

```bash
kubectl --context kind-<name> -n osrm-operator-system logs deploy/osrm-operator-controller-manager | grep -i forbidden
# (no output = good — see ADR-0006)
```

## 6. Static scans

```bash
make kube-linter     # lints the install bundle + the controller-generated Job/PVC/Snapshot (via hack/render)
make trivy-scan      # Go-dependency vulnerabilities (expects `trivy` on PATH)
```

## 7. Pre-push gate

```bash
make manifests generate fmt vet lint test    # the usual gate (#1 cause of CI failures: stale manifests)
make kube-linter trivy-scan                   # the security gate
```

## Cleanup / gotchas

- **`config/manager/kustomization.yaml`** gets a `newTag: dev` image edit from `kind-deploy` — **revert it**,
  never commit it: `git checkout config/manager/kustomization.yaml`.
- `dist/` (rendered bundle + generated manifests) is gitignored — don't commit it.
- Remove test datasets when done: `kubectl --context kind-<name> delete osrmdataset happy baddate --ignore-not-found`.
- Full teardown: `make kind-undeploy DEV_KIND_CLUSTER=<name>`.
