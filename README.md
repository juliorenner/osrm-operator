# osrm-operator

A Kubernetes operator that manages the full lifecycle of [OSRM](https://github.com/Project-OSRM/osrm-backend)
(Open Source Routing Machine) servers: map-data download and compilation, storage provisioning,
rolling upgrades on a user-defined cadence, rollback, and garbage collection.

> **Status: design phase.** The operator is not implemented yet. The design is being written up as
> reviewable proposals (see below) with the intent of eventually validating them with the OSRM
> community.

## What it does

From a user's perspective, you create a single `OSRMDeployment` custom resource — region, profile,
replicas, backend version, and an upgrade cadence — and the operator handles everything else:
downloading and compiling the OSM extract, provisioning storage, rolling out the `osrm-routed`
servers, upgrading on schedule, rolling back on failure, and cleaning up old data. Internally an
`OSRMDataset` custom resource represents each immutable, content-addressed build of the map data.

```mermaid
flowchart TD
    User([user])

    Deploy["<b>OSRMDeployment (CR)</b> — user-facing<br/><br/>region, profile, replicas, backendVersion,<br/>updateInterval / window, resources"]

    Dataset["<b>OSRMDataset (CR)</b> — internal, immutable<br/><br/>region, profile, dataMD5, backend<br/>→ ReadOnly PVC"]

    Serving["<b>Serving resources</b><br/>Deployment + Service + HPA + PDB"]
    Build["<b>Compile Job</b> + PVs + PVCs + cloud disk"]

    User -->|edits| Deploy
    Deploy -->|creates when due| Dataset
    Deploy -->|points active dataset| Serving
    Dataset -->|owns| Build
```

## Design & proposals

The full design — architecture, CRD schemas, controllers and reconciliation, update cadence,
storage strategy, serving/load modes, rollback, and garbage collection — lives as a reviewable
proposal:

- [Proposal 0001 — OSRM Operator](./docs/proposals/0001-osrm-operator.md)

See [docs/proposals](./docs/proposals/) for the index. Follow-up enhancements (MLD support,
selectable load modes, non-GCP block storage, ingress examples) will be tracked as their own
numbered proposals.

## Status

- [x] Design proposal (0001)
- [ ] Project scaffolding (kubebuilder)
- [ ] `OSRMDataset` controller (build + storage lifecycle)
- [ ] `OSRMDeployment` controller (rollout, cadence, rollback)
- [ ] Storage providers (GCP block-ROX, shared-RWX)
- [ ] Docs / examples
