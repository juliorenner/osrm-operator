# Download responsibly

The operator downloads map extracts from [download.geofabrik.de](https://download.geofabrik.de/), a
free service run by Geofabrik. In the post
[Download responsibly!](https://blog.geofabrik.de/index.php/2025/09/10/download-responsibly/)
they ask users not to download the same large files again and again. Geofabrik blocks addresses
that download too much. The block is automatic, and it comes back if the volume comes back. It hits
everyone behind the same address, not only the operator. Geofabrik publishes no exact limit. While
this operator was tested, a cluster was blocked after it downloaded more than 160 GB in a few days.

## When the operator downloads

| Action | Request to Geofabrik |
| --- | --- |
| A dataset build | One `.pbf` of the whole region, plus its small `.md5`. The `download` init container of the compile Job fetches them. |
| A retried build pod | Only what is missing. The pod keeps a `.pbf` that matches its checksum and resumes a partial one. It downloads the whole file again only when the partial one cannot be resumed. |
| An upstream check ([scheduled upgrades](../tasks/scheduled-upgrades.md)) | Small `HEAD` requests for up to 10 dated file names. A build, and so a full download, follows when a newer date exists, or when a new deployment has nothing to serve yet. |
| Starting, restarting or scaling serving pods | None. Each pod restores the compiled data from a VolumeSnapshot. |
| A rollback to a kept dataset, scale to zero and back | None by itself. The kept snapshot is used. A schedule slot missed at zero is checked on the scale-up, and a newer date then builds. |

Every new dataset is a full download. A spec that matches a kept dataset (a rollback) reuses its
snapshot instead. A new dataset comes from:

- a new `OSRMDeployment`, or one deleted and created again;
- an edit of `sourceDate`, `backendVersion`, `algorithm` or `job` (raising the build memory after an
  OOM kill downloads the region again);
- each new date a schedule finds;
- the same region built in several namespaces or clusters.

The operator does not fetch only the changes since the last build. Each build downloads the whole
extract.

## What to do

- **A schedule runs at most once a month.** Geofabrik publishes new extracts about every day, so the
  API rejects a faster schedule, such as a daily or weekly one. `"0 3 1 * *"` checks on the 1st of
  every month at 03:00. A faster schedule saved before this limit keeps its rate until you edit it,
  so change it. See [Schedule upgrades](../tasks/scheduled-upgrades.md#turn-it-on).
- **Test with a small region,** such as `europe/monaco`.
- **Do not build large regions in CI.** A pipeline that creates a deployment on each run downloads
  the region on each run.
- **Keep a built dataset.** Scale to zero ([Scale to zero](../tasks/scale-to-zero.md)) instead of
  deleting and building again.
- **Build each region and date once where you can,** not once per namespace or cluster.
- **Size the build before a large region,** so an OOM kill and a `job` edit do not cost a second
  download. See [Measured results](measured-results.md#region-sizes-and-build).
- **Expect a block** if you repeat large downloads.

## If you are blocked

- Connections to every address of `download.geofabrik.de` are refused.
- A build fails at the `download` step after its retries, with reason `CompileJobFailed`.
  `kubectl logs job/<dataset>-compile -c download` shows the refused connection.
- An upstream check fails with `UpstreamCheckFailed`.
- Pods that already serve keep serving. Nothing is downloaded at serving time.

Reduce the download volume first. Then, if the block stays, contact Geofabrik.
