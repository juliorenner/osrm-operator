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
daily extracts about a week (first-of-month ones a few months), so use **a date a few days in the past**
(replace the example below), and a tiny region (`europe/monaco` compiles in seconds).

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
kubectl --context kind-<name> get pvc baddate-build         # NotFound: reclaimed on the terminal failure
```

Expect the download initContainer to exit `44` and the main container to never start (single pod, no
retries). The build PVC is reclaimed on every terminal failure, not only on success, so a failed build
never holds its disk (ADR-0009); the compile Job and its pod stay for diagnosis. A StorageClass with
`reclaimPolicy: Retain` would still leak the backing disk behind the deleted PVC — the sample
`csi-hostpath-sc` uses `Delete`.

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
   `BuildingDataset`, visible in `kubectl describe`), `READY` stays `True`, `status.served.dataset`
   still names the old dataset, and the serving pods are untouched while the build runs.
2. When the new dataset is Ready: the Deployment repoints (rolling update, `maxUnavailable: 0`) —
   `DATASETUPTODATE=False` (`RollingOut`). Killing a serving pod here must still work: the
   replacement provisions from the *served* snapshot while GC waits.
3. On rollout completion: `status.served.dataset` flips, `DATASETUPTODATE=True`, and the old
   `OSRMDataset` is kept for rollback and listed in `status.history` (`spec.history.limit`
   defaults to 1; section 4h). With `limit: 0` it is deleted instead, cascading its
   `VolumeSnapshot`. Verify the `VolumeSnapshotContent` goes with it (a `deletionPolicy: Retain`
   snapshot class would leak the backing storage on every swap; `csi-hostpath-snapclass` deletes):

```bash
kubectl --context kind-<name> get volumesnapshots,volumesnapshotcontents
# the new dataset's snapshot/content, plus the kept previous one's (none with limit: 0)
```

Failure path — a **future** date terminally fails the target build (`SourceNotFound`) while serving
continues: `READY` stays `True`, `DATASETUPTODATE=False` (`TargetDatasetFailed`, message relays the
dataset's reason). Recover by patching `sourceDate` to a published date; the failed dataset is
garbage-collected once a new target supersedes it. An abandoned mid-build target (patch the date
again before the build finishes) is deleted the same way, cancelling its compile Job.

> **Rollback needs a kept dataset.** Patching back to a date listed in `status.history` swaps with
> no rebuild (section 4h). Any other date starts a full rebuild, which terminally fails once that
> date has left Geofabrik's one-week window for daily files.

### Variant: MLD algorithm and mmap load mode

The two serving-model knobs (proposal 0004) sit in different edit classes. `loadMode` is serving
config and rolls the pods in place; `algorithm` is dataset intent and goes through the swap above.

```bash
# loadMode: a rolling update only — no new OSRMDataset, DATASETUPTODATE stays True.
kubectl --context kind-<name> patch osrmdeployment osrmdeployment-sample --type merge \
  -p '{"spec":{"serving":{"loadMode":"mmap"}}}'
kubectl --context kind-<name> get osrmdatasets                 # unchanged
kubectl --context kind-<name> get deploy osrmdeployment-sample \
  -o jsonpath='{.spec.template.spec.containers[0].command}{"\n"}'   # ... --mmap=true ...

# algorithm: a second OSRMDataset builds (osrm-partition + osrm-customize), then swaps in.
kubectl --context kind-<name> patch osrmdeployment osrmdeployment-sample --type merge \
  -p '{"spec":{"dataset":{"algorithm":"mld"}}}'
kubectl --context kind-<name> get osrmdatasets -w
kubectl --context kind-<name> get osrmdeployment osrmdeployment-sample \
  -o jsonpath='{.status.served.algorithm}{"\n"}'              # ch until the swap completes, then mld
kubectl --context kind-<name> get deploy osrmdeployment-sample \
  -o jsonpath='{.spec.template.spec.containers[0].command}{"\n"}'   # --algorithm mld --mmap=true

# The pods must answer in every combination:
kubectl --context kind-<name> port-forward svc/osrmdeployment-sample 8080:80 &
curl -s 'http://localhost:8080/nearest/v1/driving/7.4197,43.7307' | head -c 200; echo
curl -s 'http://localhost:8080/table/v1/driving/7.4197,43.7307;7.4283,43.7420' | head -c 200; echo
```

## 4c. Exercise it — stalled swap auto-reverts (safe swap)

A swap whose rollout can never finish is reverted to the dataset already being served, and reported
as `SwapFailed`. This section turns retries off (`spec.swapRetry.limit: 0`) so the first failure is
final; section 4j exercises the retries. Kubernetes supplies the verdict — it stamps `Progressing=False
(ProgressDeadlineExceeded)` after `progressDeadlineSeconds` and then does nothing further — so this
section is about proving the operator acts on it without losing a serving pod.

Run this on a Kind cluster **dedicated to this exercise**, not a shared dev cluster: it taints every
node, which would disrupt anything else running there.

**Shorten the deadline first.** The progress deadline is the startup window plus 5 minutes, so with
the default 15-minute window a real attempt takes ~20 minutes. Set a 1-minute window on the
OSRMDeployment (`spec.serving.probes.startup.failureThreshold: 30`, at the default 2 s period) for a
6-minute deadline:

```bash
kubectl --context kind-<name> patch osrmdeployment osrmdeployment-sample --type merge \
  -p '{"spec":{"serving":{"probes":{"startup":{"failureThreshold":30}}}}}'
```

Patching the live Deployment instead does **not** work: the next server-side apply restores it.

**The operator has to be frozen for this.** A small region compiles in seconds, so the operator
repoints the pod template the instant the dataset goes Ready — there is no window in which to remove
capacity by hand. Tainting *first* does not work either: with default scheduling configuration the
compile Job cannot schedule on a tainted node, so the dataset never builds and no rollout ever
starts. Scale the manager to zero as soon as it has created the dataset, let the Job finish without
it, taint, and only then bring it back.

```bash
# 1. serving and up to date (per section 4b), then turn retries off and start the swap
kubectl --context kind-<name> patch osrmdeployment osrmdeployment-sample --type merge \
  -p '{"spec":{"swapRetry":{"limit":0},"dataset":{"sourceDate":"<newer YYMMDD>"}}}'

# 2. freeze the operator the moment it has created the target dataset
#    (matched by sourceDate -- the dataset's own name is an opaque hash)
until TGT=$(kubectl --context kind-<name> get osrmdatasets \
    -o jsonpath="{.items[?(@.spec.sourceDate=='<newer YYMMDD>')].metadata.name}"); \
    [ -n "$TGT" ]; do sleep 0.2; done
kubectl --context kind-<name> -n osrm-operator-system \
  scale deployment/osrm-operator-controller-manager --replicas=0

# 3. the compile Job keeps running without the operator; wait it out
kubectl --context kind-<name> wait --for=condition=complete job/${TGT}-compile --timeout=300s

# 4. remove serving capacity while nothing can repoint
kubectl --context kind-<name> taint nodes --all osrm-stall=yes:NoSchedule

# 5. let the manager itself tolerate the taint, then bring it back
kubectl --context kind-<name> -n osrm-operator-system patch deployment \
  osrm-operator-controller-manager -p '{"spec":{"template":{"spec":{"tolerations":[{"key":"osrm-stall","operator":"Equal","value":"yes","effect":"NoSchedule"}]}}}}'
kubectl --context kind-<name> -n osrm-operator-system \
  scale deployment/osrm-operator-controller-manager --replicas=1

kubectl --context kind-<name> get osrmdeployments -w
```

Expect, in order:

1. The template repoints to the new snapshot and the surge pod stays `Pending` (unschedulable).
   `SWAPREASON=RollingOut`, `READY=True` — the old pod is still serving.
2. After the (shortened) deadline Kubernetes stamps `ProgressDeadlineExceeded`. Confirm it before
   expecting the revert: `kubectl describe deployment osrmdeployment-sample`.
3. The operator reverts: the template returns to the **old** snapshot, `SWAPREASON` becomes
   `SwapFailed`, and one `SwapReverted` warning event is emitted. **The serving pod must be the same
   pod throughout** — same name, same `RESTARTS`, an `AGE` that just keeps growing:

```bash
kubectl --context kind-<name> get pods -l osrm.juliorenner/deployment=osrmdeployment-sample
kubectl --context kind-<name> get events --field-selector reason=SwapReverted
kubectl --context kind-<name> get osrmdeployments   # SWAPREASON=SwapFailed
```

4. No retry: further reconciles leave the template on the old snapshot and emit no further event.
   `status.datasetSwap.failedDataset` names the failed dataset. A new replica count is not a retry either:

```bash
kubectl --context kind-<name> get osrmdeployment osrmdeployment-sample -o jsonpath='{.status.datasetSwap.failedDataset}{"\n"}'
kubectl --context kind-<name> taint nodes --all osrm-stall=yes:NoSchedule-
kubectl --context kind-<name> scale osrmdeployment osrmdeployment-sample --replicas=2
# SWAPREASON stays SwapFailed; the second pod starts on the old snapshot
```

Then prove the retry by hand. Fix the cause, then delete the failed dataset: it is rebuilt and
swapped to like any new target. This pays a full recompile. Raising `spec.swapRetry.limit` retries
the same dataset with no rebuild instead (section 4j).
Moving the target to another dataset (an edit, or a newer date on a tracking deployment) also ends
the verdict.

```bash
kubectl --context kind-<name> delete osrmdataset "$TGT"
kubectl --context kind-<name> get osrmdeployments -w
```

`SWAPREASON` moves off `SwapFailed` to `BuildingDataset`, then `RollingOut` and `UpToDate`. The
rebuild may transiently show a Job or snapshot conflict while the deleted dataset's children finish
cascading, which self-heals and is not a defect.

> **With `limit: 0`, a cluster-side fix alone does not retry the swap.** Restoring capacity or
> uncordoning changes neither the target nor the dataset, and neither does a spec edit that keeps the
> target, so the verdict holds until the target moves, the dataset is deleted or the limit is raised.

## 4d. Exercise it — scheduled upgrade (opt-in tracking)

With no `spec.dataset.sourceDate`, the deployment follows Geofabrik's newest dated extract on
`spec.upgrade.schedule` (proposal 0005). The manager makes outbound HTTPS calls to
`download.geofabrik.de` for this. On a cluster with default-deny egress, allow TCP 443 plus DNS from
the operator namespace, or `UpstreamTracking` reports `UpstreamCheckFailed`.

Start pinned on an old date that is still published (a first-of-month file survives for months),
then unpin with a slot a couple of minutes ahead in UTC:

```bash
kubectl --context kind-<name> apply -f config/samples/osrm_v1alpha1_osrmdeployment.yaml
# sourceDate: a first-of-month date from https://download.geofabrik.de/europe/monaco.html
kubectl --context kind-<name> get osrmdeployments -w    # wait for READY=True, DATASETUPTODATE=True

# unpin and schedule one check two minutes from now: a single minute, hour and day of the month
# (today), in UTC; the weekday stays *
kubectl --context kind-<name> patch osrmdeployment osrmdeployment-sample --type json -p '[
  {"op":"remove","path":"/spec/dataset/sourceDate"},
  {"op":"add","path":"/spec/upgrade","value":{"schedule":"<MM> <HH> <DD> * *"}}]'
kubectl --context kind-<name> get osrmdeployments -o wide -w
```

Expect, in order:

1. Right after the patch: `TRACKING=Tracking`, `NEXTCHECK` at the slot, `SOURCEDATE` empty,
   `SERVING` unchanged. No request is sent: unpinning seeds the served date.
2. At the slot: a second `OSRMDataset` for the newest date appears; `DATASETUPTODATE=False`
   (`BuildingDataset`) while the old one keeps serving; `status.upgrade.sourceDate` is the new
   date; `NEXTCHECK` moved to the next month that has that day.
3. Then the swap from section 4b: `RollingOut`, `SERVING` flips, the old dataset is kept for
   rollback (deleted with `spec.history.limit: 0`).
4. Pin again (`patch ... {"spec":{"dataset":{"sourceDate":"<YYMMDD>"}}}`): `TRACKING=Pinned`,
   `status.upgrade` empty, and a swap toward the pin when it differs from the served date.

Other cases worth one apply each:

- `schedule: "0,30 3 * * *"`, `"@hourly"`, a daily `"0 3 * * *"` or `"@daily"`, a weekly `"0 3 * * 1"`,
  or `timeZone: Nope/Zone` are rejected at apply time.
- No `spec.upgrade` and no `sourceDate`: one resolution at creation, then frozen. No
  `UpstreamTracking` condition, no further requests.
- A frozen deployment whose resolved date fails to build never re-resolves: pin a date that
  builds; unpinning afterwards freezes on it.
- A hand-edited `status.upgrade.sourceDate` below the served date (`kubectl edit osrmdeployment
  <name> --subresource=status`): the next pass rewrites it to the served date and builds nothing.
  A malformed value is rejected by the CRD pattern.

> **A failed check keeps serving.** `READY` stays `True`, `UpstreamTracking=False`
> (`UpstreamCheckFailed`) with a Warning event; retries run every five minutes for one hour after
> the slot, then at the next slot. A region with no dated file waits for the next slot at once.

## 4e. Exercise it — production config surface (autoscaling, budget, affinity)

Checks the knobs proposal 0006 adds. The admission rules and the scale subresource need no built
dataset; the HPA and PDB objects themselves are only created once something is served, so do the
last part after section 3 or 4b has produced a serving deployment.

**Check your context first.** Every `make deploy` target uses the *current* kubectl context, and a
Kind cluster does not always have a context in your default kubeconfig. Confirm before deploying:

```sh
kubectl config current-context          # must be a kind-* context
```

If it is not, point `KUBECONFIG` at the Kind cluster for the whole session rather than switching
your global context, which would affect your other terminals:

```sh
( umask 077 && kind get kubeconfig --name <name> > /tmp/kind.kubeconfig )
chmod 600 /tmp/kind.kubeconfig
export KUBECONFIG=/tmp/kind.kubeconfig
make kind-deploy DEV_KIND_CLUSTER=<name>
```

That file holds cluster credentials, so create it under a restrictive umask rather than whatever
yours happens to be.

### RBAC for the two new owned kinds (ADR-0006)

The operator watches the HorizontalPodAutoscaler and PodDisruptionBudget it owns, so both informers
start with the manager. Missing `list`/`watch` therefore fails immediately and loudly:

```sh
kubectl logs -n osrm-operator-system deployment/osrm-operator-controller-manager \
  -c manager --tail=400 | grep -i forbidden          # expect no output
```

```sh
SA=system:serviceaccount:osrm-operator-system:osrm-operator-controller-manager
for res in horizontalpodautoscalers.autoscaling poddisruptionbudgets.policy; do
  for verb in get list watch create patch delete; do
    echo "$res $verb $(kubectl auth can-i $verb $res --as=$SA)"
  done
done                                                   # expect every line to end in "yes"
```

### The scale subresource and the printer column

```sh
kubectl -n <ns> get osrmdeployment                     # a REPLICAS column, from spec.serving.replicas
kubectl -n <ns> scale osrmdeployment/<name> --replicas=3
kubectl -n <ns> get osrmdeployment <name> \
  -o jsonpath='{.spec.serving.replicas} {.metadata.generation}{"\n"}'
```

`kubectl scale` writes the CR, not the Deployment, and the write moves `metadata.generation`. That
bump is expected, and it retries no abandoned swap: that verdict follows its dataset, not the
generation. `--replicas=0` is accepted and scales the deployment to zero; section 4i
exercises it.

### The admission rules

A budget has to leave at least one pod evictable. The floor is `autoscaling.minReplicas` when
autoscaling is set, and `replicas` otherwise — so this is rejected when `minReplicas` is 2:

```sh
kubectl -n <ns> patch osrmdeployment <name> --type=merge \
  -p '{"spec":{"serving":{"disruptionBudget":{"minAvailable":2}}}}'
# must be below the pod count floor (autoscaling.minReplicas when autoscaling is set, ...)
```

`replicas` also has a ceiling, `autoscaling.maxReplicas`, when autoscaling is set:

```sh
kubectl -n <ns> patch osrmdeployment <name> --type=merge \
  -p '{"spec":{"serving":{"replicas":10}}}'
# must not be above the pod count ceiling (autoscaling.maxReplicas when autoscaling is set), ...
```

The autoscaler scales the count straight back down to that ceiling, and every pod above it restores
a dataset volume only to have it deleted again. Scaling *up to* the ceiling stays valid —
`replicas` equal to `maxReplicas` is the highest count the autoscaler itself writes, so
`kubectl scale --replicas=<maxReplicas>` is accepted. Lowering the ceiling under the live count is
rejected by the same rule, so shrink `maxReplicas` and `replicas` in one edit.

Also rejected: `autoscaling` without a CPU request above zero, `maxUnavailable` resolving to zero
pods (`0`, `"0%"`, `"00%"`), both budget fields at once, neither of them, and a whole number outside
0–2147483647 (the field decodes into a 32-bit integer).

### The owned objects, once something is served

```sh
kubectl -n <ns> get hpa,pdb -l osrm.juliorenner/deployment=<name>
kubectl -n <ns> get hpa <name> -o jsonpath='{.spec.scaleTargetRef.kind}{"\n"}'   # OSRMDeployment
kubectl -n <ns> get pdb <name> -o jsonpath='{.spec.unhealthyPodEvictionPolicy}{"\n"}'  # AlwaysAllow
```

The HPA targets the OSRMDeployment, not the serving Deployment. Removing `autoscaling` or
`disruptionBudget` deletes the matching object on the next pass; deleting one by hand gets it
recreated, because both are watched.

**Do not point your own autoscaler at the serving Deployment.** It runs the same pods this HPA
scales and shares the deployment's name, so two autoscalers would select one set of pods: both stop
with `ScalingActive=False` / `AmbiguousSelector`, and neither recovers until one is removed. Remove
any pre-existing HPA on `Deployment/<name>` before enabling `autoscaling`.

### Affinity and priorityClassName

Both are serving config: an edit rolls the same Deployment's pod template in place. With no
`affinity` declared, the operator still adds a soft anti-affinity that spreads this deployment's
pods across hosts:

```sh
kubectl -n <ns> get deploy <name> \
  -o jsonpath='{.spec.template.spec.affinity.podAntiAffinity.preferredDuringSchedulingIgnoredDuringExecution[0].podAffinityTerm.topologyKey}{"\n"}'
# kubernetes.io/hostname
```

Declaring your own `podAntiAffinity` replaces that default rather than adding to it — including an
empty block, which is how you ask for no spreading. Declaring only `nodeAffinity` keeps the default.

```sh
kubectl -n <ns> patch osrmdeployment <name> --type=merge \
  -p '{"spec":{"serving":{"priorityClassName":"osrm-serving"}}}'
kubectl -n <ns> get deploy <name> -o jsonpath='{.spec.template.spec.priorityClassName}{"\n"}'
```

Clearing `priorityClassName` removes the key from the template rather than setting it empty.

On hand edits to the Deployment: the operator asserts only the *preferred* anti-affinity list, so a
hand edit to that list is reverted on the next pass. Any other affinity block you add by hand — a
`requiredDuringScheduling...` rule, or `nodeAffinity` — is owned by your own field manager and
survives, because the operator never asserts it. Either way, move hand edits into
`spec.serving.affinity` so they are not split across two managers.

### If a GitOps tool manages the deployment, exclude the replica field

This is the one that bites. Once `autoscaling` is set, the autoscaler owns
`spec.serving.replicas`, so a GitOps tool that keeps re-applying the value from Git fights it: the
count is pushed back, the autoscaler corrects it through the one-pod-per-600s policy, and the
round trip costs roughly an hour and several snapshot restores — repeated on every sync.

Exclude the field from reconciliation. In Argo CD that is `ignoreDifferences` on
`/spec/serving/replicas` **together with** the `RespectIgnoreDifferences=true` sync option, so the
field is neither diffed nor re-applied:

```yaml
# Application spec. Note the two live at different levels: ignoreDifferences is
# spec.ignoreDifferences, the sync option is spec.syncPolicy.syncOptions. Put the
# option anywhere else and it is ignored, which looks like the exclusion working.
spec:
  ignoreDifferences:
    - group: osrm.juliorenner
      kind: OSRMDeployment
      jsonPointers: ["/spec/serving/replicas"]
  syncPolicy:
    syncOptions: ["RespectIgnoreDifferences=true"]
```

**Do not reach for `argocd.argoproj.io/compare-options: IgnoreExtraneous`.** It is a
resource-level annotation and does not exclude a field, so it looks like it works and does not.
Flux's equivalent is its `ignore` paths.

### Raise minReplicas in steps

When the live count falls outside `[minReplicas, maxReplicas]` the autoscaler corrects it directly,
before the behaviour policies apply. So raising `minReplicas` from 2 to 8 adds six pods **at once** —
six simultaneous restores of one snapshot in one zone, against the very cap the one-pod-per-600s
policy exists to respect. Step it up instead.

### Scaling for real needs a metrics source

Kind ships none, so `kubectl get hpa` shows `<unknown>` targets until one is installed:

```sh
kubectl apply -f https://github.com/kubernetes-sigs/metrics-server/releases/latest/download/components.yaml
kubectl patch -n kube-system deployment metrics-server --type=json \
  -p '[{"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--kubelet-insecure-tls"}]'
```

A zero `status.replicas` does not stop an HPA: it reads `spec.replicas` for its current count, so a
fresh deployment is scaled to `minReplicas` before any metric exists. An empty `status.selector`
does block it, with `ScalingActive=False` / `InvalidSelector`, and that clears itself on the first
pass that applies the Deployment.

## 4f. Exercise it — metrics

The operator exposes six `osrm_*` metrics on the manager's existing `/metrics` endpoint (proposal
[0007](./proposals/0007-operator-metrics.md)). The endpoint is HTTPS on port 8443 and needs a token
bound to the `osrm-operator-metrics-reader` role.

Do this setup before you start section 4: the scrape points below fall inside sections 4, 4b and 4c.

Create a reader and a token:

```bash
kubectl --context kind-<name> -n osrm-operator-system create serviceaccount metrics-scraper
kubectl --context kind-<name> create clusterrolebinding osrm-metrics-scraper \
  --clusterrole=osrm-operator-metrics-reader \
  --serviceaccount=osrm-operator-system:metrics-scraper
TOKEN=$(kubectl --context kind-<name> -n osrm-operator-system create token metrics-scraper --duration=4h)
```

Four hours covers sections 4 to 4b. Section 4c runs on its own cluster, where this token does not
authenticate: run the same three commands there, with that cluster's context. Four hours also covers
4c's progress deadline. An expired token shows as a 401: create a new one.

Scrape through a port-forward. The certificate is self-signed, so `curl` needs `-k`:

```bash
kubectl --context kind-<name> -n osrm-operator-system \
  port-forward svc/osrm-operator-controller-manager-metrics-service 8443:8443 &
PF_PID=$!
until curl -sk -o /dev/null https://localhost:8443/metrics; do sleep 0.2; done   # port-forward up
curl -fsSk -H "Authorization: Bearer $TOKEN" https://localhost:8443/metrics | grep '^osrm_'
```

The wait loop ends on any HTTP answer, a 401 included; it only waits while the connection is
refused. `-f` makes the scrape print `The requested URL returned error: 401` (or `403`) instead of
an empty result, so a token problem does not look like "no CR yet".

The port-forward goes through the Service to one manager pod. It breaks when that pod goes away (a
rollout restart, 4c's scale to zero): start it again after a restart.

A metric with no series is not printed at all. Before the first `OSRMDataset` or `OSRMDeployment`
the `grep` prints nothing.

Scrape at these points. Each assumes the manager did not restart since the section began.

| Scrape point | Expect these lines |
| --- | --- |
| Section 4, right after `baddate` finished, before section 4b | `osrm_dataset_builds_total{...reason="SourceNotFound"} 1` |
| Section 4b, after step 3 of the swap, before its failure path and the variant | `osrm_deployment_condition{...type="Ready"...} 1` and `osrm_deployment_swaps_total{...result="completed"} 1` |
| Section 4c, after the revert (step 3), before the retry | `osrm_deployment_swaps_total{...result="reverted"} 1` and `osrm_deployment_swaps_total{...result="completed"} 0` |
| Section 4c, after the retry reaches `UpToDate` | `osrm_deployment_swaps_total{...result="reverted"} 1` and `osrm_deployment_swaps_total{...result="completed"} 1` |

Also check:

- Every counter series is there at `0` from the first pass: both `result` values per deployment,
  and `Succeeded` plus the four failure reasons per region and profile.
- Counters restart at `0` when the manager restarts. Section 4c runs on its own cluster and scales
  the manager to zero mid-swap, so its counts start from the restart: `completed` is `0` until the
  retry completes a swap.
- Later steps add to the same series. 4b's failure path adds a second `SourceNotFound`, and its
  variant adds a second `completed`.
- `kubectl delete osrmdeployment <name>` removes every `osrm_deployment_*` series with that name.

Notes for a real Prometheus:

- **Label collision.** The scrape adds its own `namespace` label, so the metric's `namespace`
  arrives as `exported_namespace`, unless the scrape config sets `honorLabels: true`.
- **Alert on `max without(reason) (...)`.** A condition that changes reason is a new series, which
  restarts the alert's `for:` timer.
- **`reverted` counts real reverts only.** A scale write, by a person or an autoscaler, retries
  no failed swap.

Clean up:

```bash
kill "$PF_PID"                             # the port-forward
kubectl --context kind-<name> delete clusterrolebinding osrm-metrics-scraper
kubectl --context kind-<name> -n osrm-operator-system delete serviceaccount metrics-scraper
unset TOKEN
```

## 4g. Exercise it — Helm install

Installs the operator from [`charts/chart`](../charts/chart) instead of kustomize. Use a cluster
with no kustomize install: the chart cannot adopt CRDs that `make install` created. A throwaway
cluster with section 1 done is simplest.

Install, with the image `make kind-load` builds:

```bash
make kind-load DEV_KIND_CLUSTER=<name>      # builds and loads osrm-operator:dev
make helm-bin                               # pinned helm in bin/
bin/helm --kube-context kind-<name> install osrm-operator charts/chart \
  --namespace osrm-operator-system --create-namespace --wait \
  --set manager.image.repository=osrm-operator --set manager.image.tag=dev
```

Expect: the NOTES say the manager reconciles every namespace, and one manager pod is `Running`.

To check a published release instead of your change, install it from ghcr.io (the image comes from
ghcr.io too, so skip `make kind-load`):

```bash
bin/helm --kube-context kind-<name> install osrm-operator \
  oci://ghcr.io/juliorenner/charts/osrm-operator --version <version> \
  --namespace osrm-operator-system --create-namespace --wait
```

Expect the same, and the manager pod runs `ghcr.io/juliorenner/osrm-operator:<version>`. The rest
of this section uses `charts/chart`; for a release, swap in the `oci://` reference and `--version`.

Then run the happy path (section 3) and the failure path (section 4) in a namespace of your own.
Create it first, and add `-n osrm-a` to each `kubectl apply` and `kubectl wait`:

```bash
kubectl --context kind-<name> create namespace osrm-a
```

Expect the same results. The OSRMDeployment from [Getting started](getting-started.md) works
too: expect `READY=True` and a route through `svc/<name>`.

Scale the manager and check that only one pod leads:

```bash
bin/helm --kube-context kind-<name> upgrade osrm-operator charts/chart -n osrm-operator-system \
  --reuse-values --wait --set manager.replicas=2
kubectl --context kind-<name> -n osrm-operator-system get lease e9cbfc72.juliorenner \
  -o jsonpath='{.spec.holderIdentity}{"\n"}'
```

Expect two `Running` pods, and the lease held by one of them. Delete the holder: another pod takes
the lease once it expires, in about 15 seconds.

Scope the manager to one namespace:

```bash
kubectl --context kind-<name> create namespace osrm-b
bin/helm --kube-context kind-<name> upgrade osrm-operator charts/chart -n osrm-operator-system \
  --reuse-values --wait --set manager.replicas=1 --set watchNamespace=osrm-a
```

Expect:

- The manager args include `--watch-namespace=osrm-a`.
- The ClusterRole `osrm-operator-manager-role` is gone. A Role and RoleBinding of that name are in
  `osrm-a`, and a ClusterRole `osrm-operator-cluster-reads` covers StorageClasses and
  VolumeSnapshotClasses.
- A new OSRMDataset in `osrm-a` (section 3's, with another name) reaches `Succeeded`.
- The same OSRMDataset in `osrm-b` gets no status, no PVC and no Job.
- Section 5 finds no `forbidden`.

Uninstall:

```bash
bin/helm --kube-context kind-<name> uninstall osrm-operator -n osrm-operator-system
kubectl --context kind-<name> get clusterrole,clusterrolebinding -o name | grep osrm-operator
kubectl --context kind-<name> get role,rolebinding -A -o name | grep osrm-operator
kubectl --context kind-<name> -n osrm-operator-system get all,lease
kubectl --context kind-<name> get crd | grep osrm
```

Expect:

- Helm lists the two CRDs as kept.
- No ClusterRole, Role or binding of the release is left. Namespace `osrm-operator-system` holds
  only the leader-election Lease, which the manager created, not Helm.
- Both CRDs are still there, with every OSRMDataset and OSRMDeployment.

Reinstall with the `bin/helm ... install` command at the top of this section. Expect the existing
OSRMDeployment to stay `READY=True`.

## 4h. Exercise it — rollback to a kept dataset (proposal 0008)

`spec.history.limit` (default 1) keeps the last served datasets. A rollback sets `spec.dataset`
back to a kept one's values and swaps with no build. Needs three published Monaco dates A < B < C
(daily files from https://download.geofabrik.de/europe/monaco.html). Run on a throwaway cluster.

```bash
# 1. serve date A (the sample, sourceDate set to A); wait for READY=True, DATASETUPTODATE=True
kubectl --context kind-<name> apply -f config/samples/osrm_v1alpha1_osrmdeployment.yaml

# 2. move to B; when DATASETUPTODATE=True, A and its snapshot are still there and listed
kubectl --context kind-<name> patch osrmdeployment osrmdeployment-sample --type merge \
  -p '{"spec":{"dataset":{"sourceDate":"<B>"}}}'
kubectl --context kind-<name> get osrmdeployment osrmdeployment-sample -o wide   # PREVIOUS = A
kubectl --context kind-<name> get osrmdeployment osrmdeployment-sample -o jsonpath='{.status.history}'
kubectl --context kind-<name> get osrmdatasets,volumesnapshots,jobs   # two of each

# 3. roll back to A: no new dataset, no new Job, a swap of seconds
kubectl --context kind-<name> get jobs -o name > /tmp/jobs-before
kubectl --context kind-<name> patch osrmdeployment osrmdeployment-sample --type merge \
  -p '{"spec":{"dataset":{"sourceDate":"<A>"}}}'
# wait for DATASETUPTODATE=True and SERVING=A
kubectl --context kind-<name> get jobs -o name | diff /tmp/jobs-before -   # no output
kubectl --context kind-<name> get osrmdatasets   # same two, same ages
# PREVIOUS = B now: the dataset rolled away from is the kept one

# 4. move to C; while it builds and rolls out, A, B and C all exist; once every pod runs C and is
#    available, the older kept one (B) is deleted and A (served last) is kept
kubectl --context kind-<name> patch osrmdeployment osrmdeployment-sample --type merge \
  -p '{"spec":{"dataset":{"sourceDate":"<C>"}}}'

# 5. limit 0: the kept dataset and its snapshot are deleted on the next pass
kubectl --context kind-<name> patch osrmdeployment osrmdeployment-sample --type merge \
  -p '{"spec":{"history":{"limit":0}}}'
# count only this deployment's datasets: the happy/baddate ones from section 3 may still exist
until [ "$(kubectl --context kind-<name> get osrmdatasets -l osrm.juliorenner/deployment=osrmdeployment-sample \
  --no-headers | wc -l | tr -d ' ')" = 1 ]; do sleep 2; done
kubectl --context kind-<name> get osrmdatasets -l osrm.juliorenner/deployment=osrmdeployment-sample   # one
kubectl --context kind-<name> get volumesnapshots   # the kept one's snapshot is gone

# 6. delete the deployment: every dataset, snapshot and Job goes with it
kubectl --context kind-<name> delete osrmdeployment osrmdeployment-sample
kubectl --context kind-<name> get osrmdatasets,volumesnapshots,volumesnapshotcontents,jobs,pvc
```

Expect no `forbidden` in the manager log (section 5): the feature adds no RBAC.

## 4i. Exercise it — scale to zero (proposal 0009)

On a healthy deployment, `replicas: 0` stops the serving pods and keeps the served dataset.
Builds still run at zero, and a built target goes into the pod template at 0, so the scale-up
starts on it; nothing is recorded as served until pods run. Two cases keep pods running: a missing served dataset (Ready `DatasetNotReady`)
and a serving Deployment the operator does not own (`DeploymentConflict`). The autoscaler step needs metrics-server (section 4e,
"Scaling for real needs a metrics source"). Run on a throwaway cluster.

```bash
# 1. serve a dataset (section 4b); note the datasets, snapshots and Jobs
kubectl --context kind-<name> get osrmdatasets,volumesnapshots,jobs \
  -o custom-columns=KIND:.kind,NAME:.metadata.name,UID:.metadata.uid > /tmp/before

# 2. scale to 0: pods go, READY=True REASON=ScaledToZero REPLICAS=0; DATASETUPTODATE stays True
kubectl --context kind-<name> scale osrmdeployment osrmdeployment-sample --replicas=0
kubectl --context kind-<name> wait --for=delete pod -l osrm.juliorenner/deployment=osrmdeployment-sample
kubectl --context kind-<name> get osrmdeployment osrmdeployment-sample -o wide
kubectl --context kind-<name> get osrmdatasets,volumesnapshots,jobs \
  -o custom-columns=KIND:.kind,NAME:.metadata.name,UID:.metadata.uid | diff /tmp/before -   # no output

# 3. scale back up: the same dataset serves again, no new Job
kubectl --context kind-<name> scale osrmdeployment osrmdeployment-sample --replicas=1
kubectl --context kind-<name> wait osrmdeployment/osrmdeployment-sample \
  --for=jsonpath='{.status.conditions[?(@.type=="Ready")].reason}'=Ready
kubectl --context kind-<name> get osrmdatasets,volumesnapshots,jobs \
  -o custom-columns=KIND:.kind,NAME:.metadata.name,UID:.metadata.uid | diff /tmp/before -   # no output

# 4. with autoscaling: at 0 the HPA reports ScalingActive=False/ScalingDisabled and leaves the
#    count at 0; a scale to 1 wakes it, and it moves the count to minReplicas
kubectl --context kind-<name> patch osrmdeployment osrmdeployment-sample --type merge \
  -p '{"spec":{"serving":{"resources":{"requests":{"cpu":"100m"}},"autoscaling":{"minReplicas":2,"maxReplicas":3}}}}'
kubectl --context kind-<name> wait --for=create hpa/osrmdeployment-sample --timeout=60s
kubectl --context kind-<name> scale osrmdeployment osrmdeployment-sample --replicas=0
kubectl --context kind-<name> wait hpa/osrmdeployment-sample --timeout=120s \
  --for=jsonpath='{.status.conditions[?(@.type=="ScalingActive")].reason}'=ScalingDisabled
kubectl --context kind-<name> scale osrmdeployment osrmdeployment-sample --replicas=1
kubectl --context kind-<name> wait osrmdeployment/osrmdeployment-sample \
  --for=jsonpath='{.spec.serving.replicas}'=2

# 5. a new deployment created at 0 builds its first dataset, then waits at 0 with no pod
#    (the sample's pinned date may be too old to download; pin one from the last few days)
sed -e 's/name: osrmdeployment-sample/name: created-at-zero/' -e 's/replicas: 1/replicas: 0/' \
  -e 's/sourceDate: "[0-9]*"/sourceDate: "<a recent date>"/' \
  config/samples/osrm_v1alpha1_osrmdeployment.yaml | kubectl --context kind-<name> create -f -
kubectl --context kind-<name> wait osrmdeployment/created-at-zero --timeout=600s \
  --for=jsonpath='{.status.conditions[?(@.type=="Ready")].reason}'=ScaledToZero
kubectl --context kind-<name> get osrmdatasets                  # created-at-zero-<hash> Succeeded
kubectl --context kind-<name> get pods -l osrm.juliorenner/deployment=created-at-zero   # none
kubectl --context kind-<name> scale osrmdeployment created-at-zero --replicas=1
kubectl --context kind-<name> wait osrmdeployment/created-at-zero --timeout=300s \
  --for=jsonpath='{.status.conditions[?(@.type=="Ready")].reason}'=Ready

# 6. a date edit at 0 builds at once and the template moves to it at 0; the scale-up starts on it
kubectl --context kind-<name> scale osrmdeployment osrmdeployment-sample --replicas=0
kubectl --context kind-<name> patch osrmdeployment osrmdeployment-sample --type merge \
  -p '{"spec":{"dataset":{"sourceDate":"<a newer date>"}}}'
kubectl --context kind-<name> wait osrmdeployment/osrmdeployment-sample --timeout=120s \
  --for=jsonpath='{.status.conditions[?(@.type=="DatasetUpToDate")].reason}'=BuildingDataset
kubectl --context kind-<name> wait osrmdeployment/osrmdeployment-sample --timeout=600s \
  --for=jsonpath='{.status.conditions[?(@.type=="DatasetUpToDate")].reason}'=UpToDate
kubectl --context kind-<name> get osrmdeployment osrmdeployment-sample -o wide
# READY=True ScaledToZero, DATASETUPTODATE=True UpToDate, SOURCEDATE the new date, SERVING the old
# one (the last dataset pods ran)
kubectl --context kind-<name> get deploy osrmdeployment-sample -o \
  jsonpath='{.spec.template.spec.volumes[0].ephemeral.volumeClaimTemplate.spec.dataSource.name}'
# the new dataset, the one the DatasetUpToDate message names
kubectl --context kind-<name> scale osrmdeployment osrmdeployment-sample --replicas=1
kubectl --context kind-<name> wait osrmdeployment/osrmdeployment-sample --timeout=300s \
  --for=jsonpath='{.status.conditions[?(@.type=="DatasetUpToDate")].reason}'=UpToDate
```

Expect no `forbidden` in the manager log (section 5): the feature adds no RBAC.

## 4j. Exercise it — a failed swap is retried (proposal 0010)

A failed swap is retried with the same built dataset, `spec.swapRetry.limit` times,
`spec.swapRetry.interval` apart, and only while pods serve the old dataset and are available. Run
on a throwaway cluster: it taints every node.

**Set up.** Shorten the startup window as in section 4c (`spec.serving.probes.startup.failureThreshold:
30`). For a ~90 s deadline, also set `servingProgressDeadlineMarginSeconds` in
`internal/serving/deployment.go` to 30 in a dev build; revert it before committing. Give the compile Job and the manager a toleration for the
taint, so builds run while serving pods cannot schedule; no manager freeze is needed then.

```bash
kubectl --context kind-<name> -n osrm-operator-system patch deployment osrm-operator-controller-manager \
  -p '{"spec":{"template":{"spec":{"tolerations":[{"key":"osrm-stall","operator":"Exists","effect":"NoSchedule"}]}}}}'
# an OSRMDeployment named retry: the section 4b sample, plus
#   spec.dataset.job.tolerations: [{key: osrm-stall, operator: Exists, effect: NoSchedule}]
#   spec.swapRetry: {limit: 2, interval: 2m}
# Monaco dated extracts: pick recent dates from https://download.geofabrik.de/europe/
kubectl --context kind-<name> get osrmdeployment retry -o jsonpath='{.status.datasetSwap}{"\n"}'
kubectl --context kind-<name> get osrmdeployment retry \
  -o jsonpath='{.status.conditions[?(@.type=="DatasetUpToDate")].message}{"\n"}'
```

Each case starts from `UpToDate`. Stall a swap with `kubectl taint nodes --all osrm-stall=yes:NoSchedule`
and a new `sourceDate`; check the pod's snapshot and a `/route` call after each step.

| Case | Do | Expect |
| --- | --- | --- |
| a. Retry succeeds | Stall; on `SwapRetryPending`, remove the taint | `Retry 1 of 2 at <T>`; at T `RollingOut` "retry 1 of 2", then `UpToDate`, `datasetSwap` empty. No new Job |
| b. Every attempt fails | Stall; keep the taint | `attempts` 1, 2, then 3 and `SwapFailed` "given up on after 3 attempts"; no `nextRetryTime`. One `SwapReverted` event and one `reverted` per attempt |
| c. Scale to 0 in the wait | Stall; on `SwapRetryPending`, scale to 0; wait past T; remove the taint; scale to 1 | At 0 after T: template on the old dataset, "Retry 1 of 2 is due and starts once every serving pod runs dataset …". After the scale-up the pod starts on the old dataset, then the retry starts and succeeds |
| d. New target in the wait | Stall; on `SwapRetryPending`, set another `sourceDate` | `datasetSwap` empty while the new target builds; its own failure starts again at `attempts` 1 |
| e. Replica change and restart in the wait | On `SwapRetryPending`, scale to 2, then `kubectl -n osrm-operator-system rollout restart deployment/osrm-operator-controller-manager` | `attempts`, `lastFailureTime` and `nextRetryTime` unchanged; the retry starts at T, not before |
| f. Retries off | `spec.swapRetry.limit: 0`; stall | `SwapFailed` on the first failure, no `nextRetryTime`, no retry |

Scrape the metrics (section 4f): `osrm_deployment_swaps_total{result="reverted"}` rises by one per
failed attempt. Expect no `forbidden` in the manager log (section 5): the feature adds no RBAC.

## 4k. Exercise it — serving probe settings (proposal 0011)

`spec.serving.probes.{startup,readiness,liveness}` take `periodSeconds`, `timeoutSeconds` and
`failureThreshold`. An unset field keeps its default. The startup window is `periodSeconds` x
`failureThreshold`: in heap load mode, each check is refused at once while the dataset loads. A longer
`timeoutSeconds` only stretches checks that hang (they can with `loadMode: mmap`). The Deployment's progress deadline is the longest the startup checks
can run (the longer of `periodSeconds` and `timeoutSeconds`, x `failureThreshold`) plus 300 s.
An edit that changes a resulting value rolls every serving pod; setting a field to its default does not.

```bash
show() {  # the three probes and the deadline of the serving Deployment
  kubectl --context kind-<name> get deploy "$1" -o jsonpath='{.spec.progressDeadlineSeconds}{range .spec.template.spec.containers[0]} startup={.startupProbe.periodSeconds}x{.startupProbe.failureThreshold}/{.startupProbe.timeoutSeconds} readiness={.readinessProbe.periodSeconds}x{.readinessProbe.failureThreshold}/{.readinessProbe.timeoutSeconds} liveness={.livenessProbe.periodSeconds}x{.livenessProbe.failureThreshold}/{.livenessProbe.timeoutSeconds}{end}{"\n"}'
}
show osrmdeployment-sample
```

| Case | Do | Expect |
| --- | --- | --- |
| a. Defaults | nothing set | `1200 startup=2x450/1 readiness=10x3/2 liveness=10x30/5` |
| b. One override per probe | patch `{"startup":{"periodSeconds":3,"failureThreshold":400},"readiness":{"timeoutSeconds":4},"liveness":{"periodSeconds":20,"failureThreshold":15}}` under `spec.serving.probes` | `1500 startup=3x400/1 readiness=10x3/4 liveness=20x15/5`; a new ReplicaSet and a new pod (`kubectl get rs,pods`) |
| c. Invalid values | `liveness.periodSeconds: 0`; `readiness.failureThreshold: 43201`; `startup.periodSeconds: 300` (300 x 400 from case b is over a day) | each rejected at admission, the object unchanged |
| d. Remove the overrides | patch `{"spec":{"serving":{"probes":null}}}` | back to case a, another roll |
| e. Operator upgrade | from a release without the fields: one CR left alone, one set to `startup.failureThreshold: 1200` after applying the new CRD and before the new manager runs. With Helm, render the CRD from the new chart with the release's name and values (`helm get values`, then `helm template ... --show-only templates/crd/osrmdeployments.osrm.juliorenner.yaml`), apply it with `kubectl apply --server-side --field-manager=helm` (add `--force-conflicts` on a release installed by Helm 3 if it reports a conflict; if the CRD was already forced under another manager, run the next `helm upgrade` once with `--force-conflicts`), and run the three steps back to back (proposal 0011, Compatibility) | the first rolls (new ReplicaSet, startup `2x450`, deadline 1200); the second keeps its ReplicaSet and pod (`2x1200`, 2700) |

To see the window on its own, run a Pod whose port stays closed, with a startup probe of period 2,
timeout 10 and threshold 15. The kubelet restarts it about 30 s after it starts (2 x 15), not 150 s:

```bash
kubectl --context kind-<name> run startup-window --image=busybox:1.37 --restart=Always \
  --overrides='{"spec":{"containers":[{"name":"startup-window","image":"busybox:1.37","command":["sleep","3600"],"startupProbe":{"httpGet":{"port":5000,"path":"/"},"periodSeconds":2,"timeoutSeconds":10,"failureThreshold":15}}]}}'
kubectl --context kind-<name> get events --field-selector involvedObject.name=startup-window -w
# the "failed startup probe, will be restarted" event about 30 s after "Started"
kubectl --context kind-<name> delete pod startup-window
```

Expect no `forbidden` in the manager log (section 5): the feature adds no RBAC.

## 4l. Exercise it — osrm-routed arguments (proposal 0012)

`spec.serving.args.threads` sets `--threads`. Unset, it is the CPU limit x 2, rounded up, at least 4;
with no CPU limit above zero, no `--threads` is passed and `osrm-routed` uses the node's CPU count.
`spec.serving.args.maxTableSize` sets `--max-table-size`; unset, nothing is passed.
`spec.serving.args.extra` passes other flags as `--name=value`. Reuse a served deployment: every case
below only rolls the pods, never a build.

```bash
show() {  # the serving command and the thread count osrm-routed logged
  kubectl --context kind-<name> rollout status deploy "$1"
  kubectl --context kind-<name> get deploy "$1" -o jsonpath='{.spec.template.spec.containers[0].command}{"\n"}'
  kubectl --context kind-<name> logs deploy/"$1" | grep 'Threads:'
}
set_serving() {  # patch spec.serving; extra arguments (such as --dry-run=server) go to kubectl
  local patch="$1"; shift
  kubectl --context kind-<name> patch osrmdeployment osrmdeployment-sample --type merge -p "$patch" "$@"
}
table_120() {  # a /table request with 120 coordinates; osrm-routed's default cap is 100
  kubectl --context kind-<name> port-forward svc/osrmdeployment-sample 18080:80 >/dev/null & local pf=$!
  sleep 3
  local coords; coords=$(python3 -c 'print(";".join(f"{7.41+0.0001*i:.5f},{43.73+0.0001*(i%10):.5f}" for i in range(120)))')
  curl -s "http://localhost:18080/table/v1/driving/$coords" | grep -o '"code":"[^"]*"'
  kill "$pf"
}
```

| Case | Do | Expect |
| --- | --- | --- |
| a. CPU limit | `set_serving '{"spec":{"serving":{"resources":{"limits":{"cpu":"3","memory":"1Gi"}}}}}'` | `--threads 6`; `Threads: 6` |
| b. Explicit | `set_serving '{"spec":{"serving":{"args":{"threads":16}}}}'` | `--threads 16`; `Threads: 16`, even above the node's CPU count |
| c. No CPU limit | `set_serving '{"spec":{"serving":{"args":null,"resources":null}}}'` | no `--threads`; `Threads:` is the node's CPU count |
| d. Table size | `set_serving '{"spec":{"serving":{"args":{"maxTableSize":8000}}}}'` | `--max-table-size 8000`; `table_120` answers `"code":"Ok"` (in case c: `"code":"TooBig"`) |
| e. Extra flag | `set_serving '{"spec":{"serving":{"args":{"extra":[{"name":"max-matching-size","value":"1000"}]}}}}'` | `--max-matching-size=1000` first, then `--max-table-size 8000` |
| f. Rejected | `set_serving '<patch>' --dry-run=server`, with extra name `threads`, `algo`, `port`, `max-table-size` or `max-ta`; name `--max-matching-size`; `threads: 0`; `maxTableSize: 0` | each rejected with its message |
| g. Old field | `kubectl --context kind-<name> apply -f <manifest>`, a manifest with `spec.serving.extraArgs` | `strict decoding error: unknown field "spec.serving.extraArgs"`; with `--validate=ignore` it is dropped |

After each of a to e: one new ReplicaSet, and `kubectl --context kind-<name> get osrmdatasets` still shows one dataset.

## 5. Check for RBAC gaps

```bash
kubectl --context kind-<name> -n osrm-operator-system logs deploy/osrm-operator-controller-manager | grep -i forbidden
# (no output = good — see ADR-0006)
```

## 6. Static scans

```bash
make kube-linter     # lints the install bundle, the rendered Helm chart (both modes) + the controller-generated Job/PVC/Snapshot (via hack/render)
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
   - **VS Code / Cursor:** add a Go launch configuration for the `cmd` package with
     `"env": {"KUBECONFIG": "${userHome}/.kube/kind-<name>.yaml"}` (`.vscode/` is gitignored),
     set breakpoints (reconcile entry points: `internal/controller/*_controller.go` `Reconcile`,
     or any handler's `Reconcile`), and hit F5. Trigger the code path with `kubectl apply` on a
     sample CR.
   - **Plain Delve:**

     ```sh
     KUBECONFIG=~/.kube/kind-<name>.yaml dlv debug ./cmd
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
