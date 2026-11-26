package serving

import (
	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
)

// GetServingName returns the name of the OSRMDeployment's serving Deployment.
func GetServingName(dep *osrmv1alpha1.OSRMDeployment) string {
	return dep.Name
}

// GetServiceName returns the name of the OSRMDeployment's Service.
func GetServiceName(dep *osrmv1alpha1.OSRMDeployment) string {
	return dep.Name
}

// GetAutoscalerName returns the name of the OSRMDeployment's HorizontalPodAutoscaler.
func GetAutoscalerName(dep *osrmv1alpha1.OSRMDeployment) string {
	return dep.Name
}

// GetDisruptionBudgetName returns the name of the OSRMDeployment's
// PodDisruptionBudget.
func GetDisruptionBudgetName(dep *osrmv1alpha1.OSRMDeployment) string {
	return dep.Name
}
