package compiler

import (
	"context"
	"errors"
	"testing"
	"time"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// withoutDatasetOwner strips the Job's owner references: a Job carrying the
// expected name but not controlled by this dataset.
func withoutDatasetOwner(job *batchv1.Job) *batchv1.Job {
	job.OwnerReferences = nil
	return job
}

// adoptedByAnotherJob points the pod's controller reference at a different Job
// that merely reuses the compile Job's name.
func adoptedByAnotherJob(pod *corev1.Pod) *corev1.Pod {
	ref := pod.OwnerReferences[0]
	ref.UID = "a-different-job-uid"
	pod.OwnerReferences = []metav1.OwnerReference{ref}
	return pod
}

func podNames(t *testing.T, c client.Client, ds *osrmv1alpha1.OSRMDataset) []string {
	t.Helper()
	pods := &corev1.PodList{}
	if err := c.List(context.Background(), pods, client.InNamespace(ds.Namespace)); err != nil {
		t.Fatalf("listing pods: %v", err)
	}
	names := make([]string, 0, len(pods.Items))
	for i := range pods.Items {
		names = append(names, pods.Items[i].Name)
	}
	return names
}

func TestReclaimPods(t *testing.T) {
	created := time.Now()

	tests := []struct {
		name        string
		objects     func(ds *osrmv1alpha1.OSRMDataset) []client.Object
		wantPending bool
		wantKept    []string
	}{
		{
			name: "deletes the pods the compile Job owns",
			objects: func(ds *osrmv1alpha1.OSRMDataset) []client.Object {
				return []client.Object{
					policyFailedJob(ds),
					failedJobPod(ds, "test-ds-compile-a", created),
					failedJobPod(ds, "test-ds-compile-b", created),
				}
			},
			wantPending: true,
			wantKept:    nil,
		},
		{
			name: "keeps a labeled pod with no controller owner",
			objects: func(ds *osrmv1alpha1.OSRMDataset) []client.Object {
				return []client.Object{
					policyFailedJob(ds),
					withoutJobOwner(failedJobPod(ds, "forged", created)),
				}
			},
			wantPending: false,
			wantKept:    []string{"forged"},
		},
		{
			name: "keeps a pod controlled by a different Job of the same name",
			objects: func(ds *osrmv1alpha1.OSRMDataset) []client.Object {
				return []client.Object{
					policyFailedJob(ds),
					adoptedByAnotherJob(failedJobPod(ds, "another-jobs-pod", created)),
				}
			},
			wantPending: false,
			wantKept:    []string{"another-jobs-pod"},
		},
		{
			name: "keeps everything when the Job is not controlled by the dataset",
			objects: func(ds *osrmv1alpha1.OSRMDataset) []client.Object {
				return []client.Object{
					withoutDatasetOwner(policyFailedJob(ds)),
					failedJobPod(ds, "not-ours", created),
				}
			},
			wantPending: false,
			wantKept:    []string{"not-ours"},
		},
		{
			name: "is a no-op when the Job is already collected",
			objects: func(ds *osrmv1alpha1.OSRMDataset) []client.Object {
				return []client.Object{}
			},
			wantPending: false,
			wantKept:    nil,
		},
		{
			name: "is a no-op when the Job has no pods left",
			objects: func(ds *osrmv1alpha1.OSRMDataset) []client.Object {
				return []client.Object{policyFailedJob(ds)}
			},
			wantPending: false,
			wantKept:    nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ds := newOSRMDataset()
			h := setup(t, tc.objects(ds)...)

			pending, err := h.ReclaimPods(context.Background(), ds)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if pending != tc.wantPending {
				t.Errorf("pending = %v, want %v", pending, tc.wantPending)
			}

			kept := podNames(t, h.k8s.client, ds)
			if len(kept) != len(tc.wantKept) {
				t.Fatalf("surviving pods = %v, want %v", kept, tc.wantKept)
			}
			for i := range kept {
				if kept[i] != tc.wantKept[i] {
					t.Errorf("surviving pods = %v, want %v", kept, tc.wantKept)
				}
			}
		})
	}
}

// A delete that fails must report no reclaim, so the caller raises it rather than
// recording a cleanup that did not happen.
func TestReclaimPodsReportsADeleteFailure(t *testing.T) {
	ds := newOSRMDataset()
	wantErr := errors.New("boom")

	h := setupWithInterceptor(t, interceptor.Funcs{
		Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
			return wantErr
		},
	}, policyFailedJob(ds), failedJobPod(ds, "test-ds-compile-a", time.Now()))

	pending, err := h.ReclaimPods(context.Background(), ds)
	if !errors.Is(err, wantErr) {
		t.Fatalf("err = %v, want it to wrap %v", err, wantErr)
	}
	if pending {
		t.Error("pending = true after a failed delete, want false")
	}
}

// A pod already gone is a race, not a failure: the next pass re-lists.
func TestReclaimPodsToleratesAnAlreadyDeletedPod(t *testing.T) {
	ds := newOSRMDataset()

	h := setupWithInterceptor(t, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			// Delete twice: the second call is the NotFound the handler must tolerate.
			_ = c.Delete(ctx, obj, opts...)
			return c.Delete(ctx, obj, opts...)
		},
	}, policyFailedJob(ds), failedJobPod(ds, "test-ds-compile-a", time.Now()))

	pending, err := h.ReclaimPods(context.Background(), ds)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !pending {
		t.Error("pending = false, want true after asking a pod to go")
	}
	if err := h.k8s.client.Get(context.Background(),
		types.NamespacedName{Name: "test-ds-compile-a", Namespace: ds.Namespace}, &corev1.Pod{}); err == nil {
		t.Error("the pod should be gone")
	}
}
