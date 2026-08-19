package snapshot

// GetSnapshotName returns the name of the dataset's VolumeSnapshot: the bare dataset
// name (ADR-0002). Both BuildSnapshot and consumers restoring from the snapshot (the
// serving builder's ephemeral-volume dataSource) must call this instead of hard-coding
// the derivation.
func GetSnapshotName(datasetName string) string {
	return datasetName
}
