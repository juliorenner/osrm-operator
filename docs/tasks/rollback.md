# Roll back

After a completed swap the operator keeps the dataset it moved away from, with its snapshot, as long
as `spec.history.limit` is above 0 (it is 1 by default). Rolling back is a normal swap to data that
still exists: no rebuild.

The design is in [proposal 0008](../proposals/0008-dataset-history-rollback.md).

## What is kept

```yaml
spec:
  history:
    limit: 1    # previous datasets to keep: 0 to 3, default 1
```

- The newest kept datasets are listed in `status.history`, newest first.
- Only datasets that served traffic are kept. A failed build, or a swap that was given up on, is
  never kept.
- The oldest kept dataset is deleted only once the rollout to the new dataset is complete: every pod
  on it and available. Until then the new, the served and the kept datasets all exist, with their
  snapshots.
- Lowering `limit` drops entries from `status.history` at once. Their datasets are deleted once no
  pod can still restore from them.
- Each kept dataset costs one VolumeSnapshot. Set `limit: 0` to keep none.

## Go back

```bash
kubectl get osrmdeployment monaco -o jsonpath='{.status.history}'   # what you can go back to
kubectl patch osrmdeployment monaco --type merge \
  -p '{"spec":{"dataset":{"sourceDate":"<a date from status.history>"}}}'
```

Set `spec.dataset` back to the values of the entry: `sourceDate`, and `backendVersion` and
`algorithm` if those changed too. The `job` settings are part of what identifies a dataset, so they
must also match. The kept `OSRMDataset` named by the entry holds them in its `spec.job`.

With a `limit` above 0, the dataset you leave becomes the kept one, so you can go forward again the
same way. With `limit: 0` it is deleted, and going forward again needs a rebuild.

`kubectl get osrmdeployment -o wide` shows the date of the newest kept dataset as `PREVIOUS`.

| `status.history[]` field | Meaning |
| --- | --- |
| `dataset` | The kept `OSRMDataset`. |
| `sourceDate`, `backendVersion`, `algorithm` | The values that built it. |
| `servedUntil` | When a swap moved the pods off it. |

## On a tracking deployment, a rollback pins

Setting `sourceDate` on a deployment with `spec.upgrade.schedule` stops scheduled upgrades until you
remove `sourceDate` ([Schedule upgrades](scheduled-upgrades.md#pin-and-unpin)). Nothing else pins:
a failed check, build or swap never changes the spec.

The risk is a forgotten pin: the region stays on old data, with no error.

- **See it:** `TRACKING` shows `Pinned` in `kubectl get osrmdeployment -o wide`.
- **Resume:** wait until `SERVING` shows the pinned date, then remove `sourceDate`. The deployment
  keeps the served date and checks upstream at the next slot of the schedule. If you remove the pin
  before the rollback swap completes, the deployment stays on the date it was still serving: the one
  you rolled back from.
- **Caveat:** that next check takes the newest date upstream. If it is still the bad date you rolled
  back from, the operator goes back to it, with no build, because that dataset is still kept. Keep
  the pin until upstream publishes a newer date.

## Limits

- A rollback restores every pod from the kept snapshot, so it is subject to the same restore limits
  as any swap ([Storage limits](../concepts/storage.md#limits-to-know)).
- There is no automatic rollback after a bad but healthy dataset. The operator only reverts a swap
  whose pods do not start ([Recover from a failed swap](failed-swaps.md)).
