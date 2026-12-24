# Proposal 0002 — Storage strategy for v1

|                          |                                                                          |
| ------------------------ | ------------------------------------------------------------------------ |
| **Status**               | Adopted (accepted; see also [Proposal 0003](./0003-osrmdeployment-api.md)) |
| **Authors**              | @juliorenner                                                             |
| **Created**              | 2026-07-13                                                               |
| **Supersedes (in part)** | [Proposal 0001](./0001-osrm-operator.md) — "Storage abstraction" section |

> **This proposal reopens the storage design.** Proposal 0001 committed to two strategies
> (`block` and `file`) behind a `StorageProvider` interface, with `file` as the CRD default and
> `block` as the GCP-optimized alternative. Working through the numbers and the cross-cloud story
> in more detail surfaced enough concerns with both options that a re-evaluation is warranted before
> code lands. This document evaluates four candidates end-to-end and recommends a single strategy
> for v1 that is different from either of the two 0001 originally chose.

## Summary

Recommend v1 ship a single storage strategy: **snapshot-per-pod via Kubernetes generic ephemeral
volumes**, using a Kubernetes `Deployment` and a CSI-provisioned block PVC per
pod, restored from a `VolumeSnapshot` of the compiled dataset. This decision is grounded in three
observations:

- The `file` strategy from proposal 0001 has a hard incompatibility with the `mmap` load mode, and
  significant per-cloud cost/throughput surprises (Filestore's 1 TB floor on GCP; shared throughput
  bottleneck under concurrent load).
- The `block` strategy from proposal 0001 is GCP-only (Regional PD ROX-many is not portable) and
  capped at 2-zone HA. Zone-shared variants require multi-child-Deployment orchestration that adds
  substantial operator complexity.
- Generic ephemeral volumes + `dataSource: VolumeSnapshot` on a `Deployment` combine most of the
  benefits of both — portable across GCP/AWS/Azure, per-pod block storage (mmap-friendly), no
  StatefulSet complexity, no operator-side PVC lifecycle — at the cost of paying the
  snapshot-hydration tax per pod on cold start and linear storage cost in replica count.

---

## Table of contents

- [Proposal 0002 — Storage strategy for v1](#proposal-0002--storage-strategy-for-v1)
  - [Summary](#summary)
  - [Table of contents](#table-of-contents)
  - [Context and motivation](#context-and-motivation)
  - [Goals and non-goals](#goals-and-non-goals)
  - [Alternatives evaluated](#alternatives-evaluated)
    - [A. `file` — shared RWX filesystem (0001's default)](#a-file--shared-rwx-filesystem-0001s-default)
    - [B. `block-regional` — shared ROX Regional PD (0001's GCP-optimized)](#b-block-regional--shared-rox-regional-pd-0001s-gcp-optimized)
    - [C. `block-zonal` — one shared block disk per zone](#c-block-zonal--one-shared-block-disk-per-zone)
    - [D. `snapshot-per-pod` — generic ephemeral + VolumeSnapshot (recommended)](#d-snapshot-per-pod--generic-ephemeral--volumesnapshot-recommended)
  - [Cross-cloud implementation notes](#cross-cloud-implementation-notes)
    - [GCP](#gcp)
    - [AWS](#aws)
    - [Azure](#azure)
    - [One thing to verify before locking in](#one-thing-to-verify-before-locking-in)
  - [Cost analysis with right-sized disks](#cost-analysis-with-right-sized-disks)
  - [Load-mode compatibility](#load-mode-compatibility)
  - [Recommendation](#recommendation)
    - [Future strategies (post-v1)](#future-strategies-post-v1)
  - [Storage class and cluster prerequisites](#storage-class-and-cluster-prerequisites)
    - [StorageClass requirements](#storageclass-requirements)
    - [Cluster-level prerequisites](#cluster-level-prerequisites)
    - [Suggested `StorageSpec` shape](#suggested-storagespec-shape)
    - [Reconciler validation → named conditions](#reconciler-validation--named-conditions)
  - [Impact on proposal 0001](#impact-on-proposal-0001)
  - [Open questions](#open-questions)
    - [Resolved](#resolved)

---

## Context and motivation

Proposal 0001 modelled storage behind a `StorageProvider` interface and chose two initial
implementations:

- **`file`**: one RWX PVC (NFS/EFS/Filestore/Azure Files) shared read-only by all serving pods.
  Portable, simple, no PV surgery. Marked as the CRD default because it works everywhere.
- **`block`**: one Regional PD compiled RWO, then swapped to a new ReadOnlyMany PV over the same
  underlying disk. Faster startup per pod and lower storage cost on GCP, but GCP-only.

Since 0001 was written, three concerns surfaced when we started sketching implementation:

1. **`file` is architecturally incompatible with `mmap` load mode.** OSRM's `mmap` mode is a
   memory-cost-saving path that the proposal already lists as future work (see 0001, "OSRM data
   load modes"). Under `mmap`, disk stays in the hot path for every query cache miss; NFS latency
   (~1–5 ms per round trip) makes p99 tail latencies unacceptable for a routing engine. Shipping
   `file` as v1's primary strategy corners users into heap mode indefinitely, and any future mmap
   support requires migrating them to a different strategy.

2. **`file` on GCP has a real cost floor.** Filestore's Basic HDD tier has a 1 TB minimum
   instance size. A user deploying a single small region (e.g. Central America, ~1 GB compiled)
   pays for 1 TB of provisioned capacity: ~$200/month for ~1 GB of data. Amortization by
   packing multiple deployments on one Filestore instance is possible but requires manual
   coordination outside the operator's model. On AWS/Azure this isn't a problem (EFS and Azure
   Files have no floor), but the GCP case is common enough to matter.

3. **`file` throughput is shared across all pods.** Filestore Basic HDD provides ~100 MB/s
   aggregate throughput at 1 TB, scaling linearly with capacity. Under concurrent scale-up (e.g.
   HPA fan-out from 3 → 10 pods), all pods contend for that aggregate ceiling — each pod loading a
   50 GB dataset can take 25+ minutes on Basic HDD, vs ~15 min on a per-pod block disk. Higher
   Filestore tiers (Enterprise, Zonal) solve the throughput but cost proportionally more and still
   share the ceiling under contention.

4. **`block` is GCP-only.** Regional PD's multi-zone ReadOnlyMany attach is a GCP PD-specific
   capability. AWS EBS and Azure Managed Disks are single-zone block; multi-attach options exist
   (EBS Multi-Attach on io1/io2, Azure Shared Disks on Premium SSD v2/Ultra) but on premium tiers
   with meaningful cost overhead. If v1 ships `block` as the "cost-optimized" option, non-GCP
   users have no equivalent.

5. **The `block` swap is real ordered complexity.** The RW → ROX PV surgery — copying CSI
   `volumeHandle`, `volumeAttributes`, node affinity from a dynamically-provisioned RW PV to a
   manually-constructed ROX PV, then deleting the RW PV/PVC in the right order — is the single
   most operationally risky piece of the proposal. Every other piece of the operator (compile Job
   lifecycle, dataset cadence, retention/GC) is state-machine work over Kubernetes primitives.
   The block swap is CSI-level surgery that only works on specific driver capabilities.

**In light of these**, before committing to build either strategy for v1, this proposal
re-evaluates the design space with two constraints in mind that 0001 didn't fully weigh:

- **Load-mode forward compatibility**: v1 should not corner users out of mmap.
- **Cross-cloud parity**: v1 shouldn't require a GCP-specific implementation to hit reasonable
  cost/performance.

---

## Goals and non-goals

**Goals for v1's storage strategy**

- Support heap load mode (the only v1 load mode) with acceptable startup performance.
- Be architecturally compatible with mmap load mode, so a future `spec.loadMode: mmap` doesn't
  require migrating existing deployments to a different strategy.
- Work on GCP, AWS, and Azure without cloud-specific implementations. Cloud-specific optimizations
  can be added later behind the same interface.
- Ship with the minimum operator code that a production-appropriate design allows.
- Have predictable, right-sized storage costs (200 GB for Central America is not acceptable).

**Non-goals for v1**

- Shipping multiple storage strategies. Proposal 0001 anticipated multiple, but v1's velocity
  benefits from picking one and shipping it. Additional strategies can be added later behind the
  `StorageProvider` interface.
- Solving the "warm disk shared across pods" optimization. It's an important optimization for
  large fleets (50+ replicas per deployment) but requires per-zone-Deployment orchestration or
  node-local caching that adds complexity disproportionate to v1's user base.
- Supporting on-prem clusters. Deferred — snapshot-based provisioning depends on CSI VolumeSnapshot
  support, which most on-prem CSI drivers do have, but validation is out of scope for v1.

---

## Alternatives evaluated

Four candidates, each described in the same shape: mechanism, k8s API shape, pros, cons.

### A. `file` — shared RWX filesystem (0001's default)

**Mechanism.** One RWX PVC backed by managed NFS (EFS / Filestore / Azure Files) or in-cluster
NFS. All serving pods mount it read-only. The compile Job writes to the same PVC (RWX allows both
readers and writers).

**K8s API shape.** Simple. One `PersistentVolumeClaim`, one Kubernetes `Deployment`. The
operator's storage responsibility is essentially "create a PVC, ensure it's Ready."

**Pros.**

- Simplest possible operator implementation (~1 PVC create, ~1 PVC delete on teardown).
- Portable across all major clouds and on-prem.
- Compile and serve share the same volume — no swap step.
- Multi-zone HA "for free" (NFS is network-mounted; any pod in any zone can attach).
- Warm page-cache reuse across all pods reading the same NFS server.

**Cons.**

- **mmap-incompatible.** NFS latency per page fault (~1–5 ms) makes mmap unusable for
  latency-sensitive routing queries. Cornering users out of mmap forever if they choose file.
- **Concurrent-load throughput bottleneck.** Aggregate NFS throughput is shared across all pods
  loading the dataset. Under HPA scale-up storms, per-pod load time degrades.
- **Filestore cost floor on GCP.** Basic HDD tier requires 1 TB provisioned capacity minimum,
  causing significant overprovisioning for small deployments unless multiple deployments share one
  Filestore instance (which requires manual admin coordination outside the operator's model).
- **Higher storage cost per GB on managed NFS** than on block storage in most clouds, especially
  when factoring in tiers required for higher throughput.

### B. `block-regional` — shared ROX Regional PD (0001's GCP-optimized)

**Mechanism.** Compile writes to a Regional Persistent Disk in ReadWriteOnce mode. After compile,
create a new PV with `accessModes: [ReadOnlyMany]` over the same underlying `volumeHandle`, delete
the RW PV/PVC, and bind a ROX PVC that all serving pods mount read-only. This is what 0001
describes and what an existing hand-rolled deployment implements.

**K8s API shape.** One Deployment. Two PVs and two PVCs (RW during build, ROX during serve). The
operator manages the ordered RW → ROX PV surgery under a finalizer.

**Pros.**

- Cheapest option on GCP for any number of pods — one shared Regional PD serves everyone.
- Full block throughput per attaching node (each node attaches independently).
- Warm page-cache reuse across all pods on the same node (they share OS page cache for the same
  block file).
- mmap-compatible.
- Already validated in production by an existing hand-rolled deployment.

**Cons.**

- **GCP-only.** AWS EBS and Azure Managed Disks don't support the "one disk, ReadOnlyMany
  across multi-zone" pattern at the same cost. Multi-attach exists on premium tiers only.
- **2-zone HA cap.** Regional PD replicates across at most two zones. 3+ zone HA requires a
  different pattern anyway.
- **Highest operator complexity.** The RW → ROX PV surgery is CSI-level manipulation
  (copy `volumeHandle`, node affinity, CSI attributes; manage claim references; handle finalizers)
  and requires per-CSI-driver validation.
- **Non-standard PV lifecycle.** The operator constructs PVs manually rather than relying on
  dynamic provisioning, which is unusual in Kubernetes operators and harder to test in-cluster.

### C. `block-zonal` — one shared block disk per zone

**Mechanism.** Compile writes to a source PVC. Take a `VolumeSnapshot`. For each zone where
serving pods run, restore the snapshot into a **zonal** block disk in that zone with
`accessModes: [ReadOnlyMany]`. Pods in zone A mount the zone-A PVC; pods in zone B mount the
zone-B PVC.

**K8s API shape.** Because Kubernetes doesn't support "one Deployment with different PVCs per
pod based on zone," the operator must manage one Deployment per zone (or an equivalent custom
orchestration).

**Pros.**

- **Cheapest on GCP** at 3-zone HA: 3 × zonal PD < 1 × regional PD × (2 zones only).
- Removes the RW → ROX PV surgery — CSI restores from snapshot directly, no manual PV
  construction.
- Warm page-cache reuse across pods in the same zone (they share OS page cache for the
  zone-shared block file).
- mmap-compatible.
- Supports 3+ zone HA (unlike Regional PD).
- Compatible with GCP zonal ROX PD. On AWS/Azure requires multi-attach premium tiers, but still
  works.

**Cons.**

- **Highest operator complexity of any alternative.** The operator becomes a zone-aware sharding
  controller: enumerate zones, create per-zone PVCs, create per-zone child Deployments, distribute
  replicas across them, coordinate rolling updates per zone. Rolling updates, canaries, and
  blue/green semantics become multi-Deployment orchestrations.
- Cross-cloud cost win is GCP-only. On AWS multi-attach (io1/io2) and Azure Shared Disks
  (Premium SSD v2/Ultra) cost erodes or eliminates the savings.
- No standard Kubernetes primitive for "one logical Deployment sharded per zone." Rolling this
  ourselves means the operator reimplements Deployment-like semantics per zone.

### D. `snapshot-per-pod` — generic ephemeral + VolumeSnapshot (recommended)

**Mechanism.** Compile writes to a source PVC and flushes it to disk before the Job exits, since the
snapshot is cut while the volume is still mounted and captures only what reached the disk. Take a
`VolumeSnapshot`. Each serving pod uses a
Kubernetes **generic ephemeral volume** whose `volumeClaimTemplate` references the snapshot as its
`dataSource`. When the pod is scheduled, Kubernetes automatically creates a per-pod PVC named
`<pod>-<volume>` in the pod's zone (via CSI `WaitForFirstConsumer`), restored from the snapshot.
When the pod is deleted, the PVC is deleted automatically.

**K8s API shape.**

```yaml
apiVersion: apps/v1
kind: Deployment
spec:
  template:
    spec:
      volumes:
      - name: osrm-data
        ephemeral:
          volumeClaimTemplate:
            spec:
              accessModes: [ReadWriteOnce]
              storageClassName: <user-provided>   # WaitForFirstConsumer
              dataSource:
                kind: VolumeSnapshot
                name: osrm-europe-germany-car-a1b2c-snap
                apiGroup: snapshot.storage.k8s.io
              resources:
                requests:
                  storage: 60Gi
```

One `Deployment`, one `VolumeSnapshot`, one PVC template — no operator-side per-pod PVC
management, no StatefulSet, no PV surgery.

**Pros.**

- **Portable across all major clouds** — every current CSI driver supports snapshot dataSource
  and generic ephemeral volumes.
- **mmap-compatible** — each pod has its own local block volume.
- **Simplest operator implementation of the block-storage-based options.** The operator creates
  a `VolumeSnapshot` when the dataset reaches `Ready` and references it in the Deployment
  template. Kubernetes handles per-pod PVC creation, zone-aware provisioning, and cleanup.
- **No StatefulSet complexity.** Works with a standard `Deployment`, so rolling updates,
  anti-affinity, HPA, PDB all work as expected. StatefulSet's per-pod PVC support exists but
  brings serial rolling updates, ordinal-based pod naming, and other constraints that don't
  benefit stateless serving.
- **No orphan PVCs.** Generic ephemeral PVCs are owner-referenced to the pod, so scale-down or
  pod deletion automatically cleans them up. No retention controller needed.
- **Right-sizeable disks.** Each pod's PVC is exactly the size the user configures on the
  `OSRMDeployment` — no shared-instance floors like Filestore.
- **Multi-zone HA works naturally** via pod anti-affinity + CSI topology-aware provisioning.
  Each pod's disk lives in its own zone; snapshots are regional and can be restored to any zone.
- **Full block throughput per pod.** No shared bandwidth ceiling; no concurrent-load contention.

**Cons.**

- **Hydration cost per pod.** Each new pod restores its PVC lazily from the snapshot; first read
  of each block pulls it from snapshot storage at ~50–100 MB/s. This adds meaningful overhead to
  first-load time per pod, per restart. Mitigable with a pre-warm init container (`dd` the whole
  dataset), or on AWS with paid Fast Snapshot Restore.
- **Storage cost grows linearly with replica count.** N pods × size × per-GB-price. With
  right-sizing this is competitive with alternatives up to ~10 replicas; at very high replica
  counts (50+) the linear growth becomes real. Not a v1 blocker for typical deployments.
- **No warm-disk reuse across pods.** Every pod is a fresh cold disk. Zonal shared block
  (alternative C) is the only option that reuses warm disks; the trade-off is operator complexity.
- **Snapshot lifecycle.** The operator has to create the `VolumeSnapshot` when the dataset is
  Ready, retain it for the dataset's lifetime, and delete it on dataset teardown. Additional
  state, but small.
- **Production constraint: snapshot-restore rate limits.** GCP Compute Engine allows roughly
  **6 disk-restores per snapshot per target zone per hour**. Snapshot-per-pod makes every replica
  a restore of the same snapshot, so an HPA burst or a rollout of more than ~6 pods into one zone
  within an hour stalls the excess pods `Pending` until the window resets. Mitigations: spread
  replicas across zones, keep rollout `maxSurge` at 1, and configure conservative HPA scale-up. A
  future **seed-PVC-per-zone + PVC-clone** strategy (restore once per zone, clone per pod) removes
  the limit entirely — post-v1, behind the same `StorageProvider` seam.

---

## Cross-cloud implementation notes

The recommended pattern (snapshot + generic ephemeral) maps cleanly to all three major clouds.
Cloud-specific details:

### GCP

- **CSI driver**: `pd.csi.storage.gke.io` (built-in on GKE).
- **Block type**: Balanced PD (zonal) for cost/performance balance; SSD PD for higher throughput.
- **Snapshot type**: standard PD snapshot, stored in regional Google Cloud Storage.
- **Restore-to-zone**: any zone in any region; CSI handles topology automatically.
- **Minimum disk**: 10 GB (Balanced PD).
- **Cost**: ~$0.10/GB-month for zonal Balanced PD; ~$0.026/GB-month for snapshot storage.
- **Baseline throughput**: 0.28 MB/s per GB provisioned (linear scaling).
- **Fast-restore**: not available; hydration is always lazy.

### AWS

- **CSI driver**: `ebs.csi.aws.com` (installed as an add-on).
- **Block type**: gp3 (default general-purpose SSD) or io2 for high-performance workloads.
- **Snapshot type**: EBS snapshot, stored in S3.
- **Restore-to-zone**: any AZ in the region.
- **Minimum disk**: 1 GB (gp3).
- **Cost**: ~$0.08/GB-month for gp3 volumes; ~$0.05/GB-month for snapshot storage.
- **Baseline throughput**: gp3 has fixed 3000 IOPS + 125 MB/s baseline per volume, provisionable
  higher for cost.
- **Fast-restore**: paid **Fast Snapshot Restore (FSR)** option (~$540/month per snapshot per AZ)
  eliminates lazy hydration cost. Only worth it at very high scale.

### Azure

- **CSI driver**: `disk.csi.azure.com`.
- **Block type**: Standard SSD (default) or Premium SSD for higher throughput.
- **Snapshot type**: incremental snapshot stored in blob storage.
- **Restore-to-zone**: any zone in the region.
- **Minimum disk**: 4 GB (Standard SSD).
- **Cost**: ~$0.075/GB-month for Standard SSD; ~$0.05/GB-month for snapshots.
- **Baseline throughput**: tier-based (not linear scaling) — e.g. E10 (128 GB): 500 IOPS, 60 MB/s.
- **Fast-restore**: not available; hydration is always lazy.

### One thing to verify before locking in

Generic ephemeral volumes have been GA since Kubernetes 1.23, and snapshot-as-dataSource is
universal across modern CSI drivers. The specific combination — `spec.volumes[].ephemeral` with
`dataSource: VolumeSnapshot` on a Deployment — is expected to work on all three drivers above, but
worth spot-checking with a small kind + `csi-driver-host-path` experiment and one integration test
per cloud CSI driver before committing.

---

## Cost analysis with right-sized disks

A hardcoded 200 GB per PVC, taken from an existing deployment, inflated cost estimates in proposal
0001. Actual compiled OSRM dataset sizes vary by more than two orders of magnitude:

| Region          | Raw PBF (approx) | Compiled `.osrm.*` (approx, 2–4× PBF) |
| --------------- | ---------------- | ------------------------------------- |
| Central America | ~200 MB          | ~600 MB – 1 GB                        |
| Germany         | ~4 GB            | ~12–16 GB                             |
| Asia            | ~15 GB           | ~45–60 GB                             |
| North America   | ~11 GB           | ~30–45 GB                             |
| Europe          | ~30 GB           | ~90–120 GB                            |
| Planet          | ~90 GB           | ~270–360 GB                           |

`spec.storage.size` is a per-`OSRMDeployment` required field (proposal 0001, revised), so users
size each deployment to their region. All alternatives benefit from right-sizing except `file`
(bound by Filestore's floor on GCP).

**Per-strategy monthly cost, 3 replicas, GCP, right-sized:**

| Region          | Compiled size | `file` (Filestore Basic HDD) | `block-regional`              | `block-zonal`          | `snapshot-per-pod`        |
| --------------- | ------------- | ---------------------------- | ----------------------------- | ---------------------- | ------------------------- |
| Central America | 1 GB          | ~$200 (1 TB floor)           | ~$0.20 (10 GB min × Regional) | ~$0.30 (3 × 10 GB min) | ~$3.05 (3 × 10 GB + snap) |
| Germany         | 16 GB         | ~$200 (floor)                | ~$3.20 (Regional 16 GB)       | ~$4.80 (3 × 16 GB)     | ~$5.20 (3 × 16 GB + snap) |
| Europe          | 120 GB        | ~$200 (floor)                | ~$24 (Regional 120 GB)        | ~$36 (3 × 120 GB)      | ~$38 (3 × 120 GB + snap)  |

**At 10 replicas** the snapshot-per-pod cost grows to `10 × per-GB × size`, so:

| Region          | `file` (Filestore Enterprise, throughput-tier) | `block-regional` | `block-zonal` | `snapshot-per-pod` |
| --------------- | ---------------------------------------------- | ---------------- | ------------- | ------------------ |
| Central America | ~$300+                                         | ~$0.20           | ~$0.30        | ~$10               |
| Germany         | ~$300+                                         | ~$3.20           | ~$4.80        | ~$16               |
| Europe          | ~$300+                                         | ~$24             | ~$36          | ~$120              |

**Observations:**

- `file` is dominated by the Filestore floor and throughput-tier upgrades — never cost-optimal on
  GCP for OSRM's data sizes. Non-GCP (EFS, Azure Files) doesn't have the floor and would be
  significantly cheaper, but still shares the throughput ceiling.
- `block-regional` is the cheapest on GCP by a wide margin at all replica counts. Its cost
  advantage is real, but comes with GCP-only portability and the RW→ROX swap complexity.
- `block-zonal` is close to `block-regional` at 3-zone HA on GCP; adds no meaningful cost
  savings but supports 3+ zones. Off-GCP the multi-attach premium erodes the savings.
- `snapshot-per-pod` is competitive with block strategies up to ~10 replicas, and cheaper than
  `file` at almost every replica count. Grows linearly, becoming expensive at 50+ replicas — but
  that's a high-scale problem to solve later, not a v1 blocker.

**Cost comparison, AWS and Azure** (non-GCP, 3 replicas, Germany 16 GB dataset):

| Cloud                    | `file`                           | `snapshot-per-pod`             |
| ------------------------ | -------------------------------- | ------------------------------ |
| AWS (EFS vs gp3)         | ~$5 (EFS pay-per-GB, no floor)   | ~$4 (3 × 16 GB gp3 + snap)     |
| Azure (Files vs Std SSD) | ~$5 (Files pay-per-GB, no floor) | ~$4 (3 × 16 GB Std SSD + snap) |

Away from GCP, `file` is nearly cost-competitive with `snapshot-per-pod`. But `file`'s mmap
incompatibility and throughput ceiling still argue against it as v1's only strategy.

---

## Load-mode compatibility

This is a locked design consideration, not just a table cell:

| Strategy           | Heap (v1)          | mmap (planned)                                                 | Shared-memory (deprioritized) |
| ------------------ | ------------------ | -------------------------------------------------------------- | ----------------------------- |
| `file`             | ✅ (slow init only) | ❌ **incompatible** — NFS page-fault latency destroys query p99 | ✅                             |
| `block-regional`   | ✅                  | ✅                                                              | ✅                             |
| `block-zonal`      | ✅                  | ✅                                                              | ✅                             |
| `snapshot-per-pod` | ✅                  | ✅                                                              | ✅ (with per-pod caveats)      |

**Design rule (locked)**: v1's storage strategy must be architecturally compatible with `mmap`
mode, so a future `spec.loadMode: mmap` doesn't require migrating existing deployments to a
different strategy. This eliminates `file` from v1 candidacy.

Rationale: mmap is the primary lever for reducing per-pod memory cost (potentially 5–10× less
committed RAM). Users adopting the operator will eventually want it, and locking them into a
non-mmap-compatible strategy at v1 creates a painful forced migration later. Even if v1 ships
without mmap enabled, the *storage strategy* must not close the door.

---

## Recommendation

**Ship `snapshot-per-pod` as the sole storage strategy for v1.**

Concrete design:

1. **`OSRMDataset` controller** produces a `VolumeSnapshot` when the compiled data is ready.
   Snapshot name derived from dataset name (e.g. `<datasetName>-snap`).
2. **`OSRMDeployment` controller** creates a Kubernetes `Deployment` whose pod template uses a
   generic ephemeral volume with `dataSource: VolumeSnapshot` pointing at the active dataset's
   snapshot.
3. **No `strategy` field on the CR.** With only one v1 implementation, exposing a
   `spec.storage.strategy` field with one legal value encodes false optionality. The field can be
   added later as `+optional` with a default when a second strategy actually exists — a
   non-breaking change. `StorageSpec` in v1 has just two required fields: `storageClassName` and
   `size`.
4. **Snapshot retention** matches dataset retention (`historyLimit` on `OSRMDeployment`).
   Snapshots for retired datasets are deleted when the parent `OSRMDataset` is garbage-collected.
5. **The `StorageProvider` interface** from proposal 0001 is preserved as an internal Go
   abstraction, but is *not* surfaced through the CRD. V1 ships with only one implementation
   (`SnapshotPerPodProvider`). Additional implementations can be added post-v1 without
   API-breaking changes if user demand materializes.
6. **Cluster prerequisites are documented and validated at reconcile time.** See
   [Storage class and cluster prerequisites](#storage-class-and-cluster-prerequisites) below.

**What v1 explicitly does not do:**

- Ship `file`, `block`, or any other strategy.
- Support 50+ replica deployments efficiently (the linear cost growth becomes a real concern
  there; a future strategy would address it).
- Solve the hydration-cost problem (users on GCP/Azure accept lazy hydration; AWS users can opt
  into FSR themselves outside the operator's model).

**Pre-warm as a documented user option**: users who want to eliminate hydration cost per pod can
add an init container to their `OSRMDeployment.spec.template` (once we expose template
customization) that runs `dd if=/data/... of=/dev/null bs=1M` before OSRM starts. Not part of the
operator's core loop.

### Future strategies (post-v1)

`snapshot-per-pod` assumes the cluster has a snapshot-capable **block** CSI driver. On managed
clouds (GKE/EKS/AKS) this is turnkey. On kubeadm / on-prem clusters, it requires deploying a
non-trivial block storage stack (Longhorn, Rook-Ceph, TopoLVM, …) — see
[Storage class and cluster prerequisites](#storage-class-and-cluster-prerequisites) for the full
matrix. That's a real operational cost for on-prem users, especially those who just have an
existing NAS.

A future strategy — added behind the internal `StorageProvider` interface without breaking the
CRD — could target this niche with a simpler stack. Two likely candidates:

- **On-prem `file` strategy**: one RWX PVC backed by `csi-driver-nfs` pointed at the user's
  existing NFS server. Works with essentially any bare-metal cluster that has an NFS server
  reachable. **Trade-offs**: reintroduces the `mmap` incompatibility and the shared-throughput
  ceiling that this proposal rejected for v1. Documented as an on-prem convenience option,
  explicitly labelled as heap-mode-only.
- **Node-local cache via DaemonSet**: a DaemonSet copies the compiled dataset to each serving
  node's local disk once; serving pods bind-mount via `hostPath`. **Trade-offs**: `hostPath` is
  a Kubernetes anti-pattern, DaemonSet lifecycle needs custom coordination with the dataset
  lifecycle, and the operator becomes coupled to node-pool composition. Only likely worth it for
  users who genuinely want warm-cache reuse across pods on the same node.
- **Per-pod build via init container**: each serving pod's init container downloads the dated
  PBF from Geofabrik and runs `osrm-extract` + `osrm-contract` into an `emptyDir` volume; the
  main container reads from the emptyDir. **Trade-offs**: every pod pays the full compile cost
  (compile needs multiples of serve memory, and hours of CPU for large regions), so HPA
  scale-out becomes untenable and this is only usable for small regions with small replica
  counts. Not suitable for production. But it's genuinely useful for two narrow cases: (a) a
  dev/demo path for someone spinning up the operator against a tiny region without setting up
  any storage stack, and (b) a smoke-test path for CI.

  **Structural implication**: this isn't a `StorageProvider` variant — it's a different
  reconciler shape. Because there's no shared compiled artifact, **no `OSRMDataset` object is
  created at all** under this mode. The `OSRMDeployment` alone carries the region / profile /
  backend / sourceDate config; the serving pods handle the whole download + compile via their
  init container. The dataset lifecycle machinery (cadence, retention, `historyLimit`,
  `pinnedDataset`, `Ready=DataLost` terminality) doesn't apply — or applies quite differently.
  Users opt into this via a top-level toggle on `OSRMDeployment` (e.g. `spec.buildMode:
  perPod`, defaulting to `shared`), not via `spec.storage.strategy`.

None of the three are v1 blockers; the point of naming them is that the operator's design leaves
the door open. The first two (on-prem `file`, node-local cache) plug into the internal
`StorageProvider` abstraction and would be gated by a future `spec.storage.strategy` field. The
third (per-pod build) is a separate reconciler mode and would be gated by a future
`spec.buildMode` field. Both future fields would be `+optional` additions with defaults, so
introducing them is non-breaking.

---

## Storage class and cluster prerequisites

Snapshot-per-pod has real requirements on the user's cluster and StorageClass. Rather than trying
to install any of this ourselves, the operator **documents the prerequisites, validates them at
reconcile time, and surfaces named conditions** on `OSRMDeployment` when something is missing or
misconfigured. This gives users an actionable error at admission or first reconcile rather than a
mysterious hang.

### StorageClass requirements

Users pass a StorageClass name via `spec.storage.storageClassName`. That StorageClass must satisfy:

1. **`volumeBindingMode: WaitForFirstConsumer`** — critical. Without it, CSI provisions the PV
   before the pod is scheduled, so the PV may end up in a zone the pod can't reach and the pod
   gets stuck. Default on GKE's `standard-rwo` and recent EKS gp3, but not universal.
2. **A CSI provisioner that supports `VolumeSnapshot`** — the `.provisioner` field points at a
   CSI driver that must implement the CSI snapshot API. All major cloud drivers do:
   `pd.csi.storage.gke.io`, `ebs.csi.aws.com`, `disk.csi.azure.com`. Local testing:
   `csi-driver-host-path`.
3. **`ReadWriteOnce` access mode** — universal in block CSI drivers, not something to worry
   about, but named for completeness.
4. **`AllowVolumeExpansion: true`** — nice-to-have (enables a future "grow the dataset volume
   without a full rebuild" path). Not a v1 blocker.

### Cluster-level prerequisites

Beyond a valid StorageClass, the cluster needs:

5. **`external-snapshotter` controller and CRDs installed** — the snapshot API lives in the
   `snapshot.storage.k8s.io` API group and is not part of Kubernetes core. Ships as CRDs
   (`VolumeSnapshot`, `VolumeSnapshotContent`, `VolumeSnapshotClass`) plus a controller. Install
   status by cluster type:
   - **GKE**: installed automatically since 1.17.
   - **EKS**: bundled with the EBS CSI add-on in recent versions; manual install prior.
   - **AKS**: bundled with the Azure Disk CSI driver in recent versions.
   - **kind**: manual install via kustomize (documented in the operator's test setup).
6. **A `VolumeSnapshotClass`** — analogous to StorageClass but for snapshots. Points at the CSI
   driver's snapshot capability with a `deletionPolicy` (`Delete` or `Retain`). Users can either:
   - Provide one explicitly via `spec.storage.snapshotClassName` on `OSRMDeployment`, or
   - Rely on the cluster default `VolumeSnapshotClass` (marked with the
     `snapshot.storage.kubernetes.io/is-default-class: "true"` annotation).

   The operator resolves in that order and surfaces a condition if neither is available.

### Suggested `StorageSpec` shape

```go
type StorageSpec struct {
    // StorageClass used for the compile PVC and per-pod ephemeral PVCs.
    // Must have volumeBindingMode: WaitForFirstConsumer and reference a CSI
    // driver that supports VolumeSnapshot.
    // +required
    StorageClassName string `json:"storageClassName"`

    // Disk size for the compile/serve volume. Required for now — a future
    // sizing policy may derive this automatically per (region, profile).
    // +required
    Size resource.Quantity `json:"size"`

    // VolumeSnapshotClass used for snapshotting the compiled dataset. If
    // unset, the cluster's default VolumeSnapshotClass is used.
    // +optional
    SnapshotClassName *string `json:"snapshotClassName,omitempty"`
}
```

Three fields, one optional. No `strategy`. Field-level godoc doubles as the user-facing
documentation of the prerequisites.

In the final API this block lives at **`spec.storage`** within the grouped `OSRMDeployment` spec
(`spec.dataset` / `spec.serving` / `spec.storage`), and the deployment's status carries observed
fields (`servedDataset`, `servedSourceDate`, `servedBackendVersion`, `serviceName`,
`observedGeneration`) alongside the conditions below — both per
[proposal 0003](./0003-osrmdeployment-api.md).

### Reconciler validation → named conditions

At reconcile time, the `OSRMDeployment` reconciler verifies the prerequisites and sets the
following conditions on failure (each is actionable, terminal-until-corrected):

| Check                                                             | Condition on failure                                                      |
| ----------------------------------------------------------------- | ------------------------------------------------------------------------- |
| StorageClass exists                                               | `Ready=False, Reason=StorageClassNotFound`                                |
| StorageClass has `WaitForFirstConsumer`                           | `Ready=False, Reason=StorageClassMisconfigured` (message names the field) |
| VolumeSnapshot CRDs installed in the cluster                      | `Ready=False, Reason=SnapshotAPIMissing`                                  |
| `VolumeSnapshotClass` resolves (spec-provided or cluster default) | `Ready=False, Reason=SnapshotClassNotFound`                               |

None of these are transient — they don't retry with exponential backoff. The reconciler surfaces
them and waits for a spec change (a new StorageClass name) or a cluster change (admin installs the
CRDs). Per ADR-0001's shipped idiom, these conditions are **terminal-until-corrected** and are
re-checked on a fixed `terminalRequeueAfter` interval — the controller does not install
cluster-scoped `Watches` on StorageClasses or snapshot CRDs; a cheap periodic re-check keeps the
watch topology `Owns`-only.

---

## Impact on proposal 0001

Adopting this proposal requires the following edits to 0001:

1. **"Design decisions (locked)" table** — change the "Storage" row from "Abstract
   `StorageProvider` interface; GCP regional PD is the first implementation" to "Abstract
   `StorageProvider` interface; snapshot-per-pod via generic ephemeral is the v1 implementation.
   `file`, `block-regional`, `block-zonal` deferred behind the same interface."

2. **"Storage abstraction" section** — replace the current content that describes the `block`
   and `file` strategies, the RW→ROX swap, the trade-off table, and the "Configuration & defaults"
   subsection. Replace with a shorter section that describes:
   - The `StorageProvider` internal Go abstraction (unchanged, but note it's *not* exposed via the
     CRD in v1).
   - The v1 `snapshot-per-pod` implementation (link to this proposal for detail).
   - The `spec.storage` shape on `OSRMDeployment`: `storageClassName` (required), `size`
     (required), `snapshotClassName` (optional). No `strategy` field in v1.

3. **`OSRMDatasetSpec`** — add a `SnapshotRef string` status field (or similar) recording the
   name of the `VolumeSnapshot` produced from the dataset. Snapshots are cluster-scoped
   metadata + a VolumeSnapshotContent; the operator manages both.

4. **State machine in "OSRMDataset controller"** — the `SwitchingStorage` step is replaced with
   `CreatingSnapshot` (take a `VolumeSnapshot` of the source PVC, wait for `ReadyToUse=True`).
   The RW→ROX PV surgery is gone. The build PVC is deleted after the snapshot is Ready. The
   `Ready=True` state means "snapshot exists and is `ReadyToUse=True`."

5. **"OSRM data load modes" section** — no changes needed; the section already correctly
   describes the mmap constraint. But add a note that v1's storage strategy is mmap-compatible,
   so `spec.loadMode` can be extended to `mmap` without a storage migration.

6. **Storage strategy enum in `StorageSpec`** — **remove entirely for v1.** The `StorageStrategy`
   named type, its constants (`StorageStrategyBlock`, `StorageStrategyFile`), and the `Strategy`
   field on `StorageSpec` all go away. `spec.storage` becomes: `storageClassName` (required),
   `size` (required), `snapshotClassName` (optional). Adding a `strategy` field back later is a
   non-breaking `+optional` addition with a default.

7. **`StorageSpec` gains `SnapshotClassName`** — see the shape in this proposal's
   [Storage class and cluster prerequisites](#storage-class-and-cluster-prerequisites) section.

These edits should not happen until this proposal is accepted. Track them explicitly in the plan
file when execution begins.

---

## Open questions

1. **Snapshot naming.** Simple approach: `<datasetName>-snap`. Any reason to prefer a different
   scheme (e.g. content hash suffix, timestamp)? Datasets already have opaque generateName-based
   names, so `-snap` suffix should be unique.

2. **Hydration mitigation policy.** Should the operator support an optional pre-warm init
   container out of the box, or leave that as a documented user-added extension? A pre-warm
   container is trivial (~5 lines of pod spec) but adds latency to every pod start. Perhaps a
   `spec.storage.preWarm: bool` toggle on `OSRMDeployment`, defaulting to false. Consider as v1.1
   fast follow.

3. **Multi-region / cross-region snapshot restore.** Snapshots are regional resources on all
   three clouds. A deployment that wants to span regions (unusual for OSRM) can't share a single
   snapshot. Not a v1 concern, but note the constraint.

4. **Empirical hydration cost.** All numbers here for hydration overhead (~50–100 MB/s) are
   estimates. Worth running a small experiment on GCP + AWS before locking in the recommendation
   to verify the cost is tolerable for OSRM's typical dataset sizes. See the verification
   experiments below.

5. **Verify before committing.** Two experiments would de-risk the recommendation:
   - **kind + csi-driver-host-path**: prove that `Deployment` + `spec.volumes[].ephemeral` +
     `dataSource: VolumeSnapshot` works end-to-end. Cheap experiment, ~1 day of work.
   - **Real cloud measurement**: on GCP or AWS, measure OSRM load time for a mid-sized dataset
     (Germany, ~15 GB) on a fresh snapshot-restored PVC vs. a warm PVC. Confirms the hydration
     overhead is in the "1.3–1.5× slower" range, not something dramatically worse.

### Resolved

- ~~**Storage class validation.**~~ Resolved in
  [Storage class and cluster prerequisites](#storage-class-and-cluster-prerequisites): four
  reconciler checks, four named conditions (`StorageClassNotFound`, `StorageClassMisconfigured`,
  `SnapshotAPIMissing`, `SnapshotClassNotFound`), each terminal-until-corrected.
