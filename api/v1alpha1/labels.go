package v1alpha1

import "k8s.io/apimachinery/pkg/labels"

// DatasetLabel is stamped on every resource an OSRMDataset owns (the compile Job, build
// PVC, and VolumeSnapshot), valued with the dataset name, so all of a dataset's resources
// can be selected together.
const DatasetLabel = "osrm.juliorenner/dataset"

// DatasetLabels returns the standard labels for a resource owned by the named dataset.
func DatasetLabels(datasetName string) map[string]string {
	return map[string]string{DatasetLabel: datasetName}
}

// DeploymentLabel is stamped on every serving resource an OSRMDeployment owns (the
// serving Deployment, its pods, and the Service), valued with the deployment name, so
// all of a deployment's resources can be selected together. It also serves as the
// serving Deployment's pod selector.
const DeploymentLabel = "osrm.juliorenner/deployment"

// DeploymentLabels returns the standard labels for a resource owned by the named
// OSRMDeployment.
func DeploymentLabels(deploymentName string) map[string]string {
	return map[string]string{DeploymentLabel: deploymentName}
}

// DeploymentSelector returns DeploymentLabels serialized as a selector string. It is
// what status.selector carries for the scale subresource, where an autoscaler reads
// the selector as a string rather than as a structured LabelSelector.
func DeploymentSelector(deploymentName string) string {
	return labels.Set(DeploymentLabels(deploymentName)).String()
}
