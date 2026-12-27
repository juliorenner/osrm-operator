# osrm-operator

A Kubernetes operator for [OSRM](https://github.com/Project-OSRM/osrm-backend), the Open Source
Routing Machine. You describe one routing server. The operator builds the map data, serves it, and
upgrades it with no downtime.

!!! warning "Alpha"
    The API is `v1alpha1`. It may change between releases without a migration path. Try the
    operator on a test cluster first.

## What it does

You create one `OSRMDeployment`: a region, a profile, a map date, an OSRM version and a pod count.
The operator then does this:

| Step | What happens |
| --- | --- |
| Build | It downloads the map extract from [Geofabrik](https://download.geofabrik.de/), compiles it in a Job, and keeps the result as a VolumeSnapshot. Each build is an `OSRMDataset`. |
| Serve | It runs `osrm-routed` pods behind a ClusterIP Service. Each pod gets its own disk, restored from the snapshot. |
| Upgrade | When you change the map date or the OSRM version, it builds a new dataset. The old one keeps serving. Then the pods roll to the new one. |
| Protect | If the new pods do not become ready, the pods go back to the old dataset. The operator retries as `spec.swapRetry` says (3 times by default). |
| Roll back | It keeps the last served dataset (`spec.history.limit`, 1 by default), so going back needs no rebuild. |

The operator stops at the ClusterIP Service. Ingress, Gateway, DNS and TLS stay with your platform
([why](design/decisions.md#exposure-stops-at-the-service)).

## Where to start

| You want to | Read |
| --- | --- |
| Try it on your laptop | [Getting started](getting-started.md) |
| Install it on a cluster | [Install](install.md) |
| Understand how it works | [Architecture](concepts/architecture.md) and [Storage](concepts/storage.md) |
| Look up a field | [API reference](reference/api.md) |
| Find out why something is not ready | [Troubleshooting](operations/troubleshooting.md) |
| Know why it is built this way | [Design decisions](design/decisions.md) |

## Terms used in these docs

| Term | Meaning |
| --- | --- |
| Region | A Geofabrik extract path, such as `europe/monaco`. |
| Profile | The OSRM travel mode: `car`, `bicycle` or `foot`. |
| Source date | The date of a Geofabrik extract, as `YYMMDD`. `260815` is 15 August 2026. |
| Backend version | The tag of the `ghcr.io/project-osrm/osrm-backend` image, such as `v6.0.0`. |
| Dataset | One compiled build of one region, profile, date and version: an `OSRMDataset` object. |
| Swap | Moving the serving pods from one dataset to another. |
| Served dataset | The dataset the pods run now. It can differ from the one the spec asks for. |
