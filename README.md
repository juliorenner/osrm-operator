# osrm-operator

[![Go Gates](https://github.com/juliorenner/osrm-operator/actions/workflows/go-gates.yml/badge.svg?branch=main)](https://github.com/juliorenner/osrm-operator/actions/workflows/go-gates.yml)
[![codecov](https://codecov.io/gh/juliorenner/osrm-operator/branch/main/graph/badge.svg)](https://codecov.io/gh/juliorenner/osrm-operator)

A Kubernetes operator for [OSRM](https://github.com/Project-OSRM/osrm-backend) (Open Source Routing
Machine) servers. You describe one routing server; the operator builds the map data, serves it, and
upgrades it with no downtime.

> [!WARNING]
> **Alpha, not validated for production.** The API is `v1alpha1` and may change between releases
> without a migration path. Try it on a test cluster first, and expect rough edges.

**Documentation: <https://juliorenner.github.io/osrm-operator/>**

## What it does

You create one `OSRMDeployment`: region, profile, `sourceDate`, `backendVersion`, replicas. The
operator then:

- **Builds the map data** from a Geofabrik extract and keeps it as a VolumeSnapshot.
- **Serves it** with `osrm-routed` pods behind a ClusterIP Service.
- **Upgrades with no downtime.** A new dataset builds while the old one serves, then the pods swap
  ([Upgrade a dataset](https://juliorenner.github.io/osrm-operator/tasks/upgrade-a-dataset/), [Roll back](https://juliorenner.github.io/osrm-operator/tasks/rollback/)).
- **Follows new Geofabrik dates on a schedule**, if you opt in ([Schedule upgrades](https://juliorenner.github.io/osrm-operator/tasks/scheduled-upgrades/)).
- **Fits production:** algorithm and load mode, placement, an optional autoscaler and disruption
  budget ([Load modes](https://juliorenner.github.io/osrm-operator/concepts/load-modes-and-algorithm/), [Autoscale](https://juliorenner.github.io/osrm-operator/tasks/autoscaling/)).

It stops at the ClusterIP Service. Ingress, Gateway, DNS and TLS stay with your platform
([ADR-0010](./docs/adr/0010-exposure-stops-at-the-service.md)).

## Install with Helm

The cluster needs the VolumeSnapshot CRDs, the snapshot controller, a CSI StorageClass that can take
snapshots, and a VolumeSnapshotClass (or `--set snapshotClass.create=true`). Then:

```bash
helm install osrm-operator oci://ghcr.io/juliorenner/charts/osrm-operator --version 0.5.1 \
  --namespace osrm-operator-system --create-namespace
```

The version is a [release](https://github.com/juliorenner/osrm-operator/releases) without its `v`.
[Install](https://juliorenner.github.io/osrm-operator/install/) lists the prerequisites, the options, upgrade and uninstall.

To try it on a local Kind cluster, follow [Getting started](https://juliorenner.github.io/osrm-operator/getting-started/).

## Development

```bash
make test          # unit + envtest suite (writes coverage to cover.out)
make lint          # golangci-lint
make run           # run the controller against your current kube context
make kind-redeploy DEV_KIND_CLUSTER=<name>   # fast loop: rebuild + reload image + restart controller
```

The full local runbook, with Delve debugging, is [docs/local-testing.md](./docs/local-testing.md).

## Documentation

The site at <https://juliorenner.github.io/osrm-operator/> is built from [`docs/`](./docs/):

| Start here | Page |
| --- | --- |
| Try it on Kind | [Getting started](https://juliorenner.github.io/osrm-operator/getting-started/) |
| How it works | [Architecture](https://juliorenner.github.io/osrm-operator/concepts/architecture/), [Storage](https://juliorenner.github.io/osrm-operator/concepts/storage/) |
| Every field | [API reference](https://juliorenner.github.io/osrm-operator/reference/api/) |
| Something is wrong | [Troubleshooting](https://juliorenner.github.io/osrm-operator/operations/troubleshooting/) |
| Why it is built this way | [Design decisions](https://juliorenner.github.io/osrm-operator/design/decisions/), [ADRs](./docs/adr/), [proposals](./docs/proposals/) |

To preview the site locally:

```bash
python3 -m venv bin/docs-venv && bin/docs-venv/bin/pip install -r hack/docs/requirements.txt
bin/docs-venv/bin/mkdocs serve     # http://127.0.0.1:8000
```

The API reference page is generated from the Go types: run `make api-docs` after editing `api/`.
