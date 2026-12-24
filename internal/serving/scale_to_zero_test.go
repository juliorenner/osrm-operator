package serving

import (
	"context"
	"errors"
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/snapshot"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestWantsZeroReplicas(t *testing.T) {
	for _, tc := range []struct {
		name     string
		replicas *int32
		want     bool
	}{
		// An unset count is the CRD default of 1, not zero.
		{name: "unset", replicas: nil, want: false},
		{name: "zero", replicas: ptr.To(int32(0)), want: true},
		{name: "one", replicas: ptr.To(int32(1)), want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dep := newDeployment()
			dep.Spec.Serving.Replicas = tc.replicas
			if got := WantsZeroReplicas(dep); got != tc.want {
				t.Errorf("WantsZeroReplicas = %v, want %v", got, tc.want)
			}
		})
	}
}

// markServedIn records ds as served, the way a completed rollout does.
func markServedIn(dep *osrmv1alpha1.OSRMDeployment, ds *osrmv1alpha1.OSRMDataset) {
	dep.Status.Served = osrmv1alpha1.ServedStatus{
		Dataset:        ds.Name,
		SourceDate:     ds.Spec.SourceDate,
		BackendVersion: ds.Spec.BackendVersion,
		Algorithm:      ds.Spec.AlgorithmOrDefault(),
	}
}

func TestScaleToZero(t *testing.T) {
	const targetName = "croatia-routing-target"
	for _, tc := range []struct {
		name string
		// seed builds the CR, already at zero, and the objects the fake client holds.
		seed func(t *testing.T, dep *osrmv1alpha1.OSRMDeployment) []client.Object
		// wantSnapshot is the dataset the template at zero restores from; "" means no
		// apply happened.
		wantSnapshot string
		wantErr      error
		wantDeploy   bool
		wantPodsKept bool
	}{
		{
			name: "no serving Deployment: nothing is created",
			seed: func(t *testing.T, dep *osrmv1alpha1.OSRMDeployment) []client.Object {
				return []client.Object{builtDatasetNamed(dep, servedDatasetName)}
			},
		},
		{
			name: "a foreign Deployment is a conflict",
			seed: func(t *testing.T, dep *osrmv1alpha1.OSRMDeployment) []client.Object {
				return []client.Object{&appsv1.Deployment{
					ObjectMeta: metav1.ObjectMeta{Name: GetServingName(dep), Namespace: dep.Namespace}}}
			},
			wantErr: ErrDeploymentConflict,
		},
		{
			name: "served dataset recorded: applied at zero on it",
			seed: func(t *testing.T, dep *osrmv1alpha1.OSRMDeployment) []client.Object {
				served := builtDatasetNamed(dep, servedDatasetName)
				markServedIn(dep, served)
				return []client.Object{served, liveDeployment(t, dep, served, completeRollout)}
			},
			wantSnapshot: servedDatasetName, wantDeploy: true,
		},
		{
			name: "a swap rolling out: back on the served dataset",
			seed: func(t *testing.T, dep *osrmv1alpha1.OSRMDeployment) []client.Object {
				served := builtDatasetNamed(dep, servedDatasetName)
				target := builtDatasetNamed(dep, targetName)
				markServedIn(dep, served)
				return []client.Object{served, target, liveDeployment(t, dep, target, incompleteRollout)}
			},
			wantSnapshot: servedDatasetName, wantDeploy: true,
		},
		{
			name: "nothing recorded: the template's dataset",
			seed: func(t *testing.T, dep *osrmv1alpha1.OSRMDeployment) []client.Object {
				target := builtDatasetNamed(dep, targetName)
				return []client.Object{target, liveDeployment(t, dep, target, incompleteRollout)}
			},
			wantSnapshot: targetName, wantDeploy: true,
		},
		{
			name: "served dataset deleted by hand: applied from status.served",
			seed: func(t *testing.T, dep *osrmv1alpha1.OSRMDeployment) []client.Object {
				served := builtDatasetNamed(dep, servedDatasetName)
				markServedIn(dep, served)
				return []client.Object{liveDeployment(t, dep, served, completeRollout)}
			},
			wantSnapshot: servedDatasetName, wantDeploy: true,
		},
		{
			name: "nothing recorded and the template's dataset is gone: pods kept",
			seed: func(t *testing.T, dep *osrmv1alpha1.OSRMDeployment) []client.Object {
				gone := builtDatasetNamed(dep, targetName)
				return []client.Object{liveDeployment(t, dep, gone, completeRollout)}
			},
			wantDeploy: true, wantPodsKept: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			dep := newDeployment()
			objs := tc.seed(t, dep)
			dep.Spec.Serving.Replicas = ptr.To(int32(0))
			h := setup(t, append(objs, dep)...)

			got, err := h.ScaleToZero(ctx, dep)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if (got.Deploy != nil) != tc.wantDeploy {
				t.Errorf("Deploy returned = %v, want %v", got.Deploy != nil, tc.wantDeploy)
			}
			if got.PodsKept != tc.wantPodsKept {
				t.Errorf("PodsKept = %v, want %v", got.PodsKept, tc.wantPodsKept)
			}
			if !tc.wantDeploy && tc.wantErr == nil {
				key := client.ObjectKey{Name: GetServingName(dep), Namespace: dep.Namespace}
				if err := h.k8s.client.Get(ctx, key, &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
					t.Errorf("serving Deployment get err = %v, want NotFound: none is created at zero", err)
				}
			}
			if tc.wantSnapshot == "" {
				return
			}
			live := appliedDeployment(ctx, t, h, dep)
			if replicas := ptr.Deref(live.Spec.Replicas, -1); replicas != 0 {
				t.Errorf("replicas = %d, want 0", replicas)
			}
			if want := snapshot.GetSnapshotName(tc.wantSnapshot); snapshotOf(t, live) != want {
				t.Errorf("template restores from %q, want %q", snapshotOf(t, live), want)
			}
		})
	}
}
