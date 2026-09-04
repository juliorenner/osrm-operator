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

## 4b. Exercise it — dataset swap (OSRMDeployment)

The serving deployment swaps datasets by create-and-swap: editing `spec.dataset.sourceDate` (or
`backendVersion`) builds a new dataset while the old one keeps serving, repoints the Deployment in
place, then garbage-collects the superseded dataset once the rollout is observed complete.

```bash
kubectl --context kind-<name> apply -f config/samples/osrm_v1alpha1_osrmdeployment.yaml
# edit the sample's sourceDate first: a date a few days in the past (YYMMDD)

kubectl --context kind-<name> get osrmdeployments -w
# wait for READY=True and DATASETUPTODATE=True (first build takes a few minutes)
```

Trigger the swap with a newer (still-published) date and watch the progression:

```bash
kubectl --context kind-<name> patch osrmdeployment osrmdeployment-sample --type merge \
  -p '{"spec":{"dataset":{"sourceDate":"<newer YYMMDD>"}}}'

kubectl --context kind-<name> get osrmdeployments -w
kubectl --context kind-<name> get osrmdatasets -w
```

Expect, in order:

1. A second `OSRMDataset` appears at a hash-suffixed name; `DATASETUPTODATE=False` (reason
   `BuildingDataset`, visible in `kubectl describe`), `READY` stays `True`, `status.servedDataset`
   still names the old dataset, and the serving pods are untouched while the build runs.
2. When the new dataset is Ready: the Deployment repoints (rolling update, `maxUnavailable: 0`) —
   `DATASETUPTODATE=False` (`RollingOut`). Killing a serving pod here must still work: the
   replacement provisions from the *served* snapshot while GC waits.
3. On rollout completion: `status.servedDataset` flips, `status.targetDataset` clears,
   `DATASETUPTODATE=True` — and the old `OSRMDataset` is deleted, cascading its `VolumeSnapshot`.
   Verify the `VolumeSnapshotContent` is gone too (a `deletionPolicy: Retain` snapshot class would
   leak the backing storage on every swap; `csi-hostpath-snapclass` deletes):

```bash
kubectl --context kind-<name> get volumesnapshots,volumesnapshotcontents
# only the new dataset's snapshot/content remain
```

Failure path — a **future** date terminally fails the target build (`SourceNotFound`) while serving
continues: `READY` stays `True`, `DATASETUPTODATE=False` (`TargetDatasetFailed`, message relays the
dataset's reason). Recover by patching `sourceDate` to a published date; the failed dataset is
garbage-collected once a new target supersedes it. An abandoned mid-build target (patch the date
again before the build finishes) is deleted the same way, cancelling its compile Job.

> **Rollback is a rebuild.** After a completed swap the old dataset and snapshot are gone: patching
> back to the previous `sourceDate` starts a full rebuild, and terminally fails once that date has
> left Geofabrik's ~90-day window — verify the date is still published before relying on it.

## 4c. Exercise it — stalled swap auto-reverts (safe swap)

A swap whose rollout can never finish is reverted to the dataset already being served, and reported
as `SwapFailed`. Kubernetes supplies the verdict — it stamps `Progressing=False
(ProgressDeadlineExceeded)` after `progressDeadlineSeconds` and then does nothing further — so this
section is about proving the operator acts on it without losing a serving pod.

Run this on a Kind cluster **dedicated to this exercise**, not a shared dev cluster: it taints every
node, which would disrupt anything else running there.

**Shorten the deadline first.** The progress deadline is derived from the startup-probe ceiling
(`servingProgressDeadlineSeconds` in `internal/serving/utils.go`), so a real attempt takes ~35
minutes. For a dev build only, drop `startupProbeFailureThreshold` to something like `6` (≈1 min
ceiling) and redeploy. Patching the live Deployment instead does **not** work — the next
server-side apply restores it. Revert the constant before committing.

```bash
# after editing internal/serving/utils.go
make kind-deploy DEV_KIND_CLUSTER=<slice-3-cluster>
```

**Order matters.** Reach a serving deployment per §4b, then advance `sourceDate` and let the new
dataset finish building *before* removing capacity. Cordoning first blocks the compile Job too — with
default (unset) scheduling configuration neither it nor the serving pod tolerates a taint — so the
target never builds, the swap never starts, and nothing can stall. If the deployment pins its pods
to a tainted pool, use a taint its tolerations do not cover.

```bash
# 1. serving and up to date (per section 4b)
kubectl --context kind-<name> get osrmdeployments

# 2. start the swap and WAIT for the target dataset to reach Ready
kubectl --context kind-<name> patch osrmdeployment osrmdeployment-sample --type merge \
  -p '{"spec":{"dataset":{"sourceDate":"<newer YYMMDD>"}}}'
kubectl --context kind-<name> get osrmdatasets -w

# 3. only now make the surge serving pod unschedulable
kubectl --context kind-<name> taint nodes --all osrm-stall=yes:NoSchedule

# 4. watch the swap stall, then revert
kubectl --context kind-<name> get osrmdeployments -w
```

Expect, in order:

1. The Deployment repoints to the new snapshot; the surge pod stays `Pending` (unschedulable).
   `DATASETUPTODATE=False` (`RollingOut`), `READY=True` — the old pod is still serving.
2. After the (shortened) deadline, Kubernetes stamps `ProgressDeadlineExceeded`. Confirm it is
   there before expecting the revert: `kubectl describe deployment osrmdeployment-sample`.
3. The operator reverts: the pod template goes back to the **old** snapshot, `SWAPREASON` shows
   `SwapFailed`, and a `SwapReverted` warning event is emitted once. `READY` stays `True` for the
   whole exercise — check the serving pod was never restarted or replaced:

```bash
kubectl --context kind-<name> get pods -l osrm.juliorenner/deployment=osrmdeployment-sample
# the original serving pod's RESTARTS and AGE are unchanged

kubectl --context kind-<name> get events --field-selector reason=SwapReverted
kubectl --context kind-<name> get osrmdeployments   # SWAPREASON=SwapFailed
```

4. No retry: further reconciles leave the template on the old snapshot and emit no further event.

Then re-arm it. Uncordon first — the rebuild needs schedulable capacity:

```bash
kubectl --context kind-<name> taint nodes --all osrm-stall=yes:NoSchedule-
kubectl --context kind-<name> delete osrmdataset <failed-target-name>
kubectl --context kind-<name> get osrmdeployments -w
```

The controller recreates the dataset at the same hash name, `SWAPREASON` moves to `BuildingDataset`
(which is what releases the suppression — there is no separate reset), and once the rebuild is Ready
the swap is attempted again. A transient `CompileJobConflict`/`SnapshotConflict` while the deleted
dataset's children finish cascading is expected and self-heals; it is not a defect.

> **The retry costs a rebuild.** Deleting the failed dataset cascades its `VolumeSnapshot`, so
> re-arming recompiles from source even though the data was already built. A cheaper re-arm is
> tracked as follow-up.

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

## Debugging line by line (Delve)

The manager runs fine **on your host** against the Kind cluster, which makes breakpoint debugging
trivial — no in-cluster debug images needed.

1. **Pin a kubeconfig to the Kind cluster** so the debugger can never talk to another cluster:

   ```sh
   kind export kubeconfig --name <name> --kubeconfig ~/.kube/kind-<name>.yaml
   ```

2. **Stop the in-cluster manager** (otherwise two controllers reconcile the same objects):

   ```sh
   kubectl --context kind-<name> -n osrm-operator-system \
     scale deploy/osrm-operator-controller-manager --replicas=0
   ```

3. **Debug.**
   - **VS Code / Cursor:** add a Go launch configuration for `cmd/main.go` with
     `"env": {"KUBECONFIG": "${userHome}/.kube/kind-<name>.yaml"}` (`.vscode/` is gitignored),
     set breakpoints (reconcile entry points: `internal/controller/*_controller.go` `Reconcile`,
     or any handler's `Reconcile`), and hit F5. Trigger the code path with `kubectl apply` on a
     sample CR.
   - **Plain Delve:**

     ```sh
     KUBECONFIG=~/.kube/kind-<name>.yaml dlv debug ./cmd/main.go
     (dlv) break internal/controller/osrmdeployment_controller.go:123
     (dlv) continue
     ```

   CRDs must already be installed (`make kind-deploy` or `make install`). There are no webhooks,
   so the local manager needs no certificates. Leader election is off by default for local runs.

4. **When done**, scale the in-cluster manager back up:

   ```sh
   kubectl --context kind-<name> -n osrm-operator-system \
     scale deploy/osrm-operator-controller-manager --replicas=1
   ```

## Cleanup / gotchas

- **`config/manager/kustomization.yaml`** gets a `newTag: dev` image edit from `kind-deploy` — **revert it**,
  never commit it: `git checkout config/manager/kustomization.yaml`.
- `dist/` (rendered bundle + generated manifests) is gitignored — don't commit it.
- Remove test datasets when done: `kubectl --context kind-<name> delete osrmdataset happy baddate --ignore-not-found`.
- Full teardown: `make kind-undeploy DEV_KIND_CLUSTER=<name>`.
