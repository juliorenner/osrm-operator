package v1alpha1

// DatasetLabel is stamped on every resource an OSRMDataset owns (the compile Job, build
// PVC, and VolumeSnapshot), valued with the dataset name, so all of a dataset's resources
// can be selected together.
const DatasetLabel = "osrm.juliorenner/dataset"

// DatasetLabels returns the standard labels for a resource owned by the named dataset.
func DatasetLabels(datasetName string) map[string]string {
	return map[string]string{DatasetLabel: datasetName}
}
