package serving

import (
	"context"
	"fmt"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// WantsZeroReplicas reports whether spec.serving.replicas is 0.
func WantsZeroReplicas(dep *osrmv1alpha1.OSRMDeployment) bool {
	return ptr.Deref(dep.Spec.Serving.Replicas, defaultReplicas) == 0
}

// ZeroReplicasOutcome is what ScaleToZero reports.
type ZeroReplicasOutcome struct {
	// Deploy is the serving Deployment as the server last saw it; nil when none
	// exists.
	Deploy *appsv1.Deployment
	// PodsKept means the serving Deployment could not be applied at zero, so its
	// pods keep running: no dataset is recorded as served, and the one its template
	// restores from is gone.
	PodsKept bool
}

// ScaleToZero applies the serving Deployment at the spec's count of 0 and writes
// nothing else: no Service, autoscaler or budget, and no swap. With no serving
// Deployment there are no pods, so none is created.
func (h *ServingHandler) ScaleToZero(ctx context.Context,
	dep *osrmv1alpha1.OSRMDeployment) (ZeroReplicasOutcome, error) {
	key := client.ObjectKey{Name: GetServingName(dep), Namespace: dep.Namespace}
	live, _, err := h.k8s.getDeployment(ctx, key)
	if err != nil {
		return ZeroReplicasOutcome{}, fmt.Errorf("retrieving serving deployment: %w", err)
	}
	if live == nil {
		return ZeroReplicasOutcome{}, nil
	}
	if !metav1.IsControlledBy(live, dep) {
		return ZeroReplicasOutcome{}, ErrDeploymentConflict
	}
	ds, err := h.datasetToKeepAtZero(ctx, dep, live)
	if err != nil {
		return ZeroReplicasOutcome{}, fmt.Errorf("resolving the dataset to keep at zero: %w", err)
	}
	if ds == nil {
		return ZeroReplicasOutcome{Deploy: live, PodsKept: true}, nil
	}
	deploy, err := h.k8s.applyDeployment(ctx, dep, ds, true)
	if err != nil {
		return ZeroReplicasOutcome{}, fmt.Errorf("applying deployment at zero replicas: %w", err)
	}
	return ZeroReplicasOutcome{Deploy: deploy}, nil
}

// datasetToKeepAtZero is the served dataset, not the live template's: after a swap cut
// short at zero, the next pass would read the template's dataset as served, unproven.
// It comes from status.served, so a served dataset deleted by hand still lets pods go.
func (h *ServingHandler) datasetToKeepAtZero(ctx context.Context, dep *osrmv1alpha1.OSRMDeployment,
	live *appsv1.Deployment) (*osrmv1alpha1.OSRMDataset, error) {
	if dep.Status.Served.Dataset != "" {
		return servedDatasetFromStatus(dep), nil
	}
	return h.datasetRestoredBy(ctx, dep, live)
}

// servedDatasetFromStatus is the served dataset as status.served records it: the
// fields the serving pod spec is built from.
func servedDatasetFromStatus(dep *osrmv1alpha1.OSRMDeployment) *osrmv1alpha1.OSRMDataset {
	served := dep.Status.Served
	return &osrmv1alpha1.OSRMDataset{
		ObjectMeta: metav1.ObjectMeta{Name: served.Dataset, Namespace: dep.Namespace},
		Spec: osrmv1alpha1.OSRMDatasetSpec{
			Region:         dep.Spec.Dataset.Region,
			SourceDate:     served.SourceDate,
			BackendVersion: served.BackendVersion,
			Algorithm:      served.Algorithm,
		},
	}
}
