/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/compiler"
	"github.com/juliorenner/osrm-operator/internal/snapshot"
	"github.com/juliorenner/osrm-operator/internal/storage"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	ctrl "sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// Shared fixture values for the controller test package (goconst).
const (
	testProfileCar       = "car"
	testStorageClassName = "standard"
	resourceNamespace    = "default"
	testCSIDriver        = "test.csi.example.com"
	testRegionMonaco     = "europe/monaco"
	// Scheduling fixture values: one selector label and taint key, with two
	// distinct pools so specs can tell the build pair from the serving pair.
	testPoolLabelKey       = "pool"
	testSchedulingTaintKey = "dedicated"
	testBuildPool          = "osrm-build"
	testServePool          = "osrm-serve"
)

// quantityPtr parses a quantity literal into the pointer form the
// ComputeResources leaves take; panics on a bad literal like MustParse.
func quantityPtr(value string) *resource.Quantity {
	q := resource.MustParse(value)
	return &q
}

func unitScheme(t *testing.T) *runtime.Scheme {
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		osrmv1alpha1.AddToScheme, corev1.AddToScheme, batchv1.AddToScheme,
		storagev1.AddToScheme, snapshotv1.AddToScheme,
	} {
		if err := add(s); err != nil {
			t.Fatalf("failed to build scheme: %v", err)
		}
	}
	return s
}

func unitDataset() *osrmv1alpha1.OSRMDataset {
	return &osrmv1alpha1.OSRMDataset{
		ObjectMeta: metav1.ObjectMeta{Name: "ds", Namespace: resourceNamespace, UID: "uid"},
		Spec: osrmv1alpha1.OSRMDatasetSpec{
			Region:     "europe/germany",
			Profile:    testProfileCar,
			SourceDate: "260713",
			Storage: osrmv1alpha1.StorageSpec{
				StorageClassName: testStorageClassName,
				Size:             resource.MustParse("10Gi"),
			},
		},
	}
}

func newFakeReconciler(c client.Client, s *runtime.Scheme, rec events.EventRecorder) *OSRMDatasetReconciler {
	return &OSRMDatasetReconciler{
		Client:          c,
		Scheme:          s,
		StorageHandler:  storage.New(c, s),
		CompilerHandler: compiler.New(c, c, s),
		SnapshotHandler: snapshot.New(c, s),
		Recorder:        rec,
	}
}

// drainEvent returns the next buffered event string, or "" if none.
func drainEvent(rec *events.FakeRecorder) string {
	select {
	case e := <-rec.Events:
		return e
	default:
		return ""
	}
}

func readyReason(t *testing.T, c client.Client, ds *osrmv1alpha1.OSRMDataset) string {
	t.Helper()
	got := &osrmv1alpha1.OSRMDataset{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace}, got); err != nil {
		t.Fatalf("get dataset: %v", err)
	}
	cond := meta.FindStatusCondition(got.Status.Conditions, string(osrmv1alpha1.ConditionReady))
	if cond == nil {
		t.Fatal("expected a Ready condition")
	}
	if cond.Status != metav1.ConditionFalse {
		t.Errorf("Ready status = %q, want False", cond.Status)
	}
	return cond.Reason
}

func TestReconcileJobFailed(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()
	failedJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:            compiler.GetCompileJobName(ds.Name),
			Namespace:       ds.Namespace,
			OwnerReferences: []metav1.OwnerReference{datasetOwnerRef(ds)},
		},
		Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{
			{Type: batchv1.JobFailed, Status: corev1.ConditionTrue},
		}},
	}

	s := unitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, failedJob, ownedBuildPVC(ds), wffcStorageClass(), defaultSnapshotClass()).
		Build()

	result, err := newFakeReconciler(c, s, rec).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != (ctrl.Result{}) {
		t.Errorf("result = %+v, want no requeue (terminal failure)", result)
	}
	if reason := readyReason(t, c, ds); reason != string(osrmv1alpha1.ReasonCompileJobFailed) {
		t.Errorf("Ready reason = %q, want %q", reason, osrmv1alpha1.ReasonCompileJobFailed)
	}
	if e := drainEvent(rec); !strings.Contains(e, string(EventCompileJobFailed)) {
		t.Errorf("event %q should mention %q", e, EventCompileJobFailed)
	}
	// A failed compile is a terminal failure: Finished=True (Ready stays False), and
	// the build PVC is reclaimed — the partial data is never reused.
	assertFinished(t, c, ds, metav1.ConditionTrue)
	assertBuildPVCGone(t, c, ds)
}

// assertBuildPVCGone checks the build PVC was reclaimed: on every terminal outcome the
// disk behind it must not outlive the build.
func assertBuildPVCGone(t *testing.T, c client.Client, ds *osrmv1alpha1.OSRMDataset) {
	t.Helper()
	pvc := &corev1.PersistentVolumeClaim{}
	err := c.Get(context.Background(),
		types.NamespacedName{Name: storage.GetBuildStorageName(ds.Name), Namespace: ds.Namespace}, pvc)
	if !apierrors.IsNotFound(err) {
		t.Errorf("build PVC should be deleted on a terminal outcome, get err = %v", err)
	}
}

// failedSnapshot is the dataset's VolumeSnapshot after the CSI driver reported an error.
func failedSnapshot(ds *osrmv1alpha1.OSRMDataset) *snapshotv1.VolumeSnapshot {
	snap := readySnapshot(ds)
	snap.Status = &snapshotv1.VolumeSnapshotStatus{Error: &snapshotv1.VolumeSnapshotError{
		Message: ptr.To("snapshot controller: failed to create snapshot content"),
	}}
	return snap
}

// A failed snapshot is terminal like a failed compile, and reclaims the build PVC the
// same way.
func TestReconcileSnapshotFailedReclaimsBuildPVC(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()

	s := unitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, succeededJob(ds), failedSnapshot(ds), ownedBuildPVC(ds), wffcStorageClass(), defaultSnapshotClass()).
		Build()

	result, err := newFakeReconciler(c, s, rec).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != (ctrl.Result{}) {
		t.Errorf("result = %+v, want no requeue (terminal failure)", result)
	}
	if reason := readyReason(t, c, ds); reason != string(osrmv1alpha1.ReasonSnapshotFailed) {
		t.Errorf("Ready reason = %q, want %q", reason, osrmv1alpha1.ReasonSnapshotFailed)
	}
	assertFinished(t, c, ds, metav1.ConditionTrue)
	assertBuildPVCGone(t, c, ds)
}

// A terminal failure whose PVC delete fails must not become Finished: the terminal
// short-circuit would strand the leaked disk. It surfaces BuildVolumeCleanupFailed and
// returns an error so the pass — and the delete — is retried.
func TestReconcileTerminalFailureCleanupFailedIsNotTerminal(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()
	failedJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:            compiler.GetCompileJobName(ds.Name),
			Namespace:       ds.Namespace,
			OwnerReferences: []metav1.OwnerReference{datasetOwnerRef(ds)},
		},
		Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{
			{Type: batchv1.JobFailed, Status: corev1.ConditionTrue},
		}},
	}

	s := unitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, failedJob, ownedBuildPVC(ds), wffcStorageClass(), defaultSnapshotClass()).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object,
				opts ...client.DeleteOption) error {
				if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
					return apierrors.NewInternalError(errors.New("boom"))
				}
				return cl.Delete(ctx, obj, opts...)
			},
		}).
		Build()

	_, err := newFakeReconciler(c, s, rec).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err == nil {
		t.Fatal("expected an error so the cleanup is retried with backoff")
	}
	if reason := readyReason(t, c, ds); reason != string(osrmv1alpha1.ReasonBuildVolumeCleanupFailed) {
		t.Errorf("Ready reason = %q, want %q", reason, osrmv1alpha1.ReasonBuildVolumeCleanupFailed)
	}
	assertFinished(t, c, ds, metav1.ConditionFalse)
}

func TestReconcileSourceNotFound(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()
	// A compile Job that failed via the podFailurePolicy FailJob rule (curl 404 on a
	// missing dated extract) — attributed from the failed pod's download termination
	// and surfaced distinctly as SourceNotFound.
	failedJob := failedDatasetCompileJob(ds)
	failedPod := failedCompilePod(ds, func(pod *corev1.Pod) {
		pod.Status.InitContainerStatuses = []corev1.ContainerStatus{{
			Name: compileDownloadContainerName,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				Reason: "Error", ExitCode: 44, // the download script's dedicated source-not-found code
			}},
		}}
	})

	s := unitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, failedJob, failedPod, ownedBuildPVC(ds), wffcStorageClass(), defaultSnapshotClass()).
		Build()

	result, err := newFakeReconciler(c, s, rec).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != (ctrl.Result{}) {
		t.Errorf("result = %+v, want no requeue (terminal failure, no retry)", result)
	}
	if reason := readyReason(t, c, ds); reason != string(osrmv1alpha1.ReasonSourceNotFound) {
		t.Errorf("Ready reason = %q, want %q", reason, osrmv1alpha1.ReasonSourceNotFound)
	}
	if e := drainEvent(rec); !strings.Contains(e, string(EventSourceNotFound)) {
		t.Errorf("event %q should mention %q", e, EventSourceNotFound)
	}
	// SourceNotFound is terminal: Finished=True so the short-circuit stops any further
	// work (incl. a recompile after the failed Job's TTL fires). The build PVC is
	// reclaimed: a failed target is kept as the swap's tombstone until a human acts, and
	// its disk must not be held for that long.
	assertFinished(t, c, ds, metav1.ConditionTrue)
	assertBuildPVCGone(t, c, ds)
}

func TestReconcileTransientBuildVolumeError(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()

	s := unitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds).
		WithInterceptorFuncs(interceptor.Funcs{
			// Fail only PVC reads; the dataset Get must still succeed.
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey,
				obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
					return apierrors.NewInternalError(errors.New("boom"))
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}).
		Build()

	result, err := newFakeReconciler(c, s, rec).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err == nil {
		t.Fatal("expected an error so the request is requeued with backoff")
	}
	if result != (ctrl.Result{}) {
		t.Errorf("result = %+v, want empty (backoff comes from the returned error)", result)
	}
	if reason := readyReason(t, c, ds); reason != string(osrmv1alpha1.ReasonBuildVolumeSyncFailed) {
		t.Errorf("Ready reason = %q, want %q", reason, osrmv1alpha1.ReasonBuildVolumeSyncFailed)
	}
	if e := drainEvent(rec); !strings.Contains(e, string(EventBuildVolumeSyncFailed)) {
		t.Errorf("event %q should mention %q", e, EventBuildVolumeSyncFailed)
	}
}

// readyCondition returns the dataset's Ready condition without asserting its status.
func readyCondition(t *testing.T, c client.Client, ds *osrmv1alpha1.OSRMDataset) *metav1.Condition {
	t.Helper()
	got := &osrmv1alpha1.OSRMDataset{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace}, got); err != nil {
		t.Fatalf("get dataset: %v", err)
	}
	cond := meta.FindStatusCondition(got.Status.Conditions, string(osrmv1alpha1.ConditionReady))
	if cond == nil {
		t.Fatal("expected a Ready condition")
	}
	return cond
}

// assertFinished asserts the dataset's Finished condition has the expected status.
func assertFinished(t *testing.T, c client.Client, ds *osrmv1alpha1.OSRMDataset, want metav1.ConditionStatus) {
	t.Helper()
	got := &osrmv1alpha1.OSRMDataset{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace}, got); err != nil {
		t.Fatalf("get dataset: %v", err)
	}
	cond := meta.FindStatusCondition(got.Status.Conditions, string(osrmv1alpha1.ConditionFinished))
	if cond == nil {
		t.Fatal("expected a Finished condition")
	}
	if cond.Status != want {
		t.Errorf("Finished status = %q, want %q", cond.Status, want)
	}
}

// datasetOwnerRef is a controller owner reference to the dataset, so the handlers'
// IsControlledBy ownership check treats the seeded resource as owned.
func datasetOwnerRef(ds *osrmv1alpha1.OSRMDataset) metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion: "osrm.juliorenner/v1alpha1",
		Kind:       "OSRMDataset",
		Name:       ds.Name,
		UID:        ds.UID,
		Controller: new(true),
	}
}

// succeededJob is a compile Job carrying JobComplete=True, so reconcile advances to Step 3.
func succeededJob(ds *osrmv1alpha1.OSRMDataset) *batchv1.Job {
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:            compiler.GetCompileJobName(ds.Name),
			Namespace:       ds.Namespace,
			OwnerReferences: []metav1.OwnerReference{datasetOwnerRef(ds)},
		},
		Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{
			{Type: batchv1.JobComplete, Status: corev1.ConditionTrue},
		}},
	}
}

func readySnapshot(ds *osrmv1alpha1.OSRMDataset) *snapshotv1.VolumeSnapshot {
	ready := true
	return &snapshotv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:            ds.Name,
			Namespace:       ds.Namespace,
			OwnerReferences: []metav1.OwnerReference{datasetOwnerRef(ds)},
		},
		Status: &snapshotv1.VolumeSnapshotStatus{ReadyToUse: &ready},
	}
}

func TestReconcileSnapshotReady(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()

	s := unitScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, succeededJob(ds), readySnapshot(ds), wffcStorageClass(), defaultSnapshotClass()).
		Build()

	result, err := newFakeReconciler(c, s, events.NewFakeRecorder(10)).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != (ctrl.Result{}) {
		t.Errorf("result = %+v, want no requeue", result)
	}

	cond := readyCondition(t, c, ds)
	if cond.Status != metav1.ConditionTrue {
		t.Errorf("Ready status = %q, want True", cond.Status)
	}
	if cond.Reason != string(osrmv1alpha1.ReasonSucceeded) {
		t.Errorf("Ready reason = %q, want %q", cond.Reason, osrmv1alpha1.ReasonSucceeded)
	}

	// A successful build is terminal: Finished=True.
	assertFinished(t, c, ds, metav1.ConditionTrue)

	// Step 4 — the build PVC (created in Step 1) must be reclaimed once the snapshot is durable.
	pvc := &corev1.PersistentVolumeClaim{}
	err = c.Get(ctx, types.NamespacedName{Name: storage.GetBuildStorageName(ds.Name), Namespace: ds.Namespace}, pvc)
	if !apierrors.IsNotFound(err) {
		t.Errorf("build PVC should be deleted after readyToUse, get err = %v", err)
	}
}

func TestReconcileTerminalShortCircuit(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()
	// Already finished: Finished=True (the short-circuit keys on Finished). No Job,
	// snapshot, or PVC seeded — a re-run of the pipeline would create them.
	meta.SetStatusCondition(&ds.Status.Conditions, metav1.Condition{
		Type:    string(osrmv1alpha1.ConditionFinished),
		Status:  metav1.ConditionTrue,
		Reason:  string(osrmv1alpha1.ReasonSucceeded),
		Message: "Dataset is ready",
	})

	s := unitScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds).
		Build()

	result, err := newFakeReconciler(c, s, events.NewFakeRecorder(10)).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// The one thing a terminal dataset still does is come back to reclaim its compile
	// pods (ADR-0001, 2026-11-11 amendment), so a dataset that just finished schedules
	// the remainder of that window. Everything else stays short-circuited.
	if result.RequeueAfter <= 0 || result.RequeueAfter > compilePodRetention {
		t.Errorf("RequeueAfter = %v, want the remainder of the %v pod-retention window",
			result.RequeueAfter, compilePodRetention)
	}

	// The pipeline must not re-run: no compile Job and no build PVC recreated.
	job := &batchv1.Job{}
	if err := c.Get(ctx, types.NamespacedName{Name: compiler.GetCompileJobName(ds.Name), Namespace: ds.Namespace}, job); !apierrors.IsNotFound(err) {
		t.Errorf("compile Job should not be created for a finished dataset, get err = %v", err)
	}
	pvc := &corev1.PersistentVolumeClaim{}
	if err := c.Get(ctx, types.NamespacedName{Name: storage.GetBuildStorageName(ds.Name), Namespace: ds.Namespace}, pvc); !apierrors.IsNotFound(err) {
		t.Errorf("build PVC should not be recreated for a finished dataset, get err = %v", err)
	}
}

func TestReconcileBuildVolumeCleanupFailed(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()

	s := unitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, succeededJob(ds), readySnapshot(ds), wffcStorageClass(), defaultSnapshotClass()).
		WithInterceptorFuncs(interceptor.Funcs{
			// Fail only the build-PVC delete; everything else proceeds normally.
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object,
				opts ...client.DeleteOption) error {
				if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
					return apierrors.NewInternalError(errors.New("boom"))
				}
				return cl.Delete(ctx, obj, opts...)
			},
		}).
		Build()

	result, err := newFakeReconciler(c, s, rec).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err == nil {
		t.Fatal("expected an error so the cleanup is retried with backoff")
	}
	if result != (ctrl.Result{}) {
		t.Errorf("result = %+v, want empty (backoff comes from the returned error)", result)
	}
	if reason := readyReason(t, c, ds); reason != string(osrmv1alpha1.ReasonBuildVolumeCleanupFailed) {
		t.Errorf("Ready reason = %q, want %q", reason, osrmv1alpha1.ReasonBuildVolumeCleanupFailed)
	}
	if e := drainEvent(rec); !strings.Contains(e, string(EventBuildVolumeCleanupFailed)) {
		t.Errorf("event %q should mention %q", e, EventBuildVolumeCleanupFailed)
	}
}

func TestReconcileSnapshotPending(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()

	s := unitScheme(t)
	// No snapshot seeded → reconcile creates it → SnapshotPending.
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, succeededJob(ds), wffcStorageClass(), defaultSnapshotClass()).
		Build()

	result, err := newFakeReconciler(c, s, events.NewFakeRecorder(10)).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != (ctrl.Result{}) {
		t.Errorf("result = %+v, want no requeue (Owns watch drives readiness)", result)
	}

	cond := readyCondition(t, c, ds)
	if cond.Status != metav1.ConditionFalse || cond.Reason != string(osrmv1alpha1.ReasonCreatingSnapshot) {
		t.Errorf("Ready = %q/%q, want False/%q", cond.Status, cond.Reason, osrmv1alpha1.ReasonCreatingSnapshot)
	}
	// Still in progress → not terminal.
	assertFinished(t, c, ds, metav1.ConditionFalse)

	snap := &snapshotv1.VolumeSnapshot{}
	if err := c.Get(ctx, types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace}, snap); err != nil {
		t.Errorf("expected the snapshot to have been created: %v", err)
	}
}

func TestReconcileSnapshotClassNotFound(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()
	className := "missing-class"
	ds.Spec.Storage.SnapshotClassName = &className

	s := unitScheme(t)
	// Succeeded Job + StorageClass, but the named VolumeSnapshotClass is not seeded —
	// the gate reports it before any further work.
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, succeededJob(ds), wffcStorageClass()).
		Build()

	result, err := newFakeReconciler(c, s, events.NewFakeRecorder(10)).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != terminalRequeueAfter {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, terminalRequeueAfter)
	}
	if cond := readyCondition(t, c, ds); cond.Reason != string(osrmv1alpha1.ReasonSnapshotClassNotFound) {
		t.Errorf("Ready reason = %q, want %q", cond.Reason, osrmv1alpha1.ReasonSnapshotClassNotFound)
	}
	// Auto-retried (RequeueAfter) config error → NOT terminal, so the short-circuit never
	// strands a dataset that recovers once the user installs the snapshot class.
	assertFinished(t, c, ds, metav1.ConditionFalse)
}

func TestReconcileCompileJobConflict(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()
	// A same-named compile Job the dataset does NOT own → conflict, not adoption.
	foreign := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: compiler.GetCompileJobName(ds.Name), Namespace: ds.Namespace},
	}

	s := unitScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, foreign, wffcStorageClass(), defaultSnapshotClass()).
		Build()

	result, err := newFakeReconciler(c, s, events.NewFakeRecorder(10)).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != terminalRequeueAfter {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, terminalRequeueAfter)
	}
	if reason := readyReason(t, c, ds); reason != string(osrmv1alpha1.ReasonCompileJobConflict) {
		t.Errorf("Ready reason = %q, want %q", reason, osrmv1alpha1.ReasonCompileJobConflict)
	}
	assertFinished(t, c, ds, metav1.ConditionFalse)
}

// ownedBuildPVC is the dataset's build PVC as Step 1 would create it, so the gate's
// PVC-exists scoping can be exercised.
func ownedBuildPVC(ds *osrmv1alpha1.OSRMDataset) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:            storage.GetBuildStorageName(ds.Name),
			Namespace:       ds.Namespace,
			OwnerReferences: []metav1.OwnerReference{datasetOwnerRef(ds)},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: &ds.Spec.Storage.StorageClassName,
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: ds.Spec.Storage.Size},
			},
		},
	}
}

func TestReconcileGateStorageClassNotFound(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()

	s := unitScheme(t)
	rec := events.NewFakeRecorder(10)
	// No StorageClass seeded: the gate must block before any build work starts.
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds).
		Build()

	result, err := newFakeReconciler(c, s, rec).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != terminalRequeueAfter {
		t.Errorf("RequeueAfter = %v, want %v (polling gate)", result.RequeueAfter, terminalRequeueAfter)
	}
	if reason := readyReason(t, c, ds); reason != string(osrmv1alpha1.ReasonStorageClassNotFound) {
		t.Errorf("Ready reason = %q, want %q", reason, osrmv1alpha1.ReasonStorageClassNotFound)
	}
	if e := drainEvent(rec); !strings.Contains(e, string(EventBuildStorageClassNotFound)) {
		t.Errorf("event %q should mention %q", e, EventStorageClassNotFound)
	}
	// The gate never yields Finished=True (KTD4): the derived Finished stays False so
	// the terminal short-circuit cannot strand a dataset that heals.
	assertFinished(t, c, ds, metav1.ConditionFalse)

	// No build work may have started.
	pvc := &corev1.PersistentVolumeClaim{}
	if err := c.Get(ctx, types.NamespacedName{Name: storage.GetBuildStorageName(ds.Name), Namespace: ds.Namespace}, pvc); !apierrors.IsNotFound(err) {
		t.Errorf("build PVC should not be created while the gate blocks, get err = %v", err)
	}
}

func TestReconcileGateSnapshotAPIMissing(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()
	noMatch := &meta.NoKindMatchError{GroupKind: schema.GroupKind{
		Group: "snapshot.storage.k8s.io", Kind: "VolumeSnapshotClass",
	}}

	s := unitScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, wffcStorageClass()).
		WithInterceptorFuncs(interceptor.Funcs{
			// The snapshot.storage.k8s.io API group is not installed at all.
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList,
				opts ...client.ListOption) error {
				if _, ok := list.(*snapshotv1.VolumeSnapshotClassList); ok {
					return noMatch
				}
				return cl.List(ctx, list, opts...)
			},
		}).
		Build()

	result, err := newFakeReconciler(c, s, events.NewFakeRecorder(10)).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != terminalRequeueAfter {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, terminalRequeueAfter)
	}
	if reason := readyReason(t, c, ds); reason != string(osrmv1alpha1.ReasonSnapshotAPIMissing) {
		t.Errorf("Ready reason = %q, want %q", reason, osrmv1alpha1.ReasonSnapshotAPIMissing)
	}
	assertFinished(t, c, ds, metav1.ConditionFalse)
}

func TestReconcileGateNoDefaultSnapshotClass(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()

	s := unitScheme(t)
	// StorageClass OK, but no VolumeSnapshotClass carries the default annotation.
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, wffcStorageClass()).
		Build()

	result, err := newFakeReconciler(c, s, events.NewFakeRecorder(10)).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != terminalRequeueAfter {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, terminalRequeueAfter)
	}
	if reason := readyReason(t, c, ds); reason != string(osrmv1alpha1.ReasonSnapshotClassNotFound) {
		t.Errorf("Ready reason = %q, want %q", reason, osrmv1alpha1.ReasonSnapshotClassNotFound)
	}
	assertFinished(t, c, ds, metav1.ConditionFalse)

	pvc := &corev1.PersistentVolumeClaim{}
	if err := c.Get(ctx, types.NamespacedName{Name: storage.GetBuildStorageName(ds.Name), Namespace: ds.Namespace}, pvc); !apierrors.IsNotFound(err) {
		t.Errorf("build PVC should not be created while the gate blocks, get err = %v", err)
	}
}

func TestReconcileGateSelfHeals(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()

	s := unitScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds).
		Build()
	r := newFakeReconciler(c, s, events.NewFakeRecorder(10))
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace}}

	// Blocked at the gate first.
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if reason := readyReason(t, c, ds); reason != string(osrmv1alpha1.ReasonStorageClassNotFound) {
		t.Fatalf("Ready reason = %q, want %q", reason, osrmv1alpha1.ReasonStorageClassNotFound)
	}

	// The admin fixes the cluster: SC + default snapshot class appear. The next poll
	// must resume the build without any CR edits (KTD4).
	if err := c.Create(ctx, wffcStorageClass()); err != nil {
		t.Fatalf("create StorageClass: %v", err)
	}
	if err := c.Create(ctx, defaultSnapshotClass()); err != nil {
		t.Fatalf("create VolumeSnapshotClass: %v", err)
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if reason := readyReason(t, c, ds); reason != string(osrmv1alpha1.ReasonCompiling) {
		t.Errorf("Ready reason = %q, want %q (build resumed)", reason, osrmv1alpha1.ReasonCompiling)
	}
	pvc := &corev1.PersistentVolumeClaim{}
	if err := c.Get(ctx, types.NamespacedName{Name: storage.GetBuildStorageName(ds.Name), Namespace: ds.Namespace}, pvc); err != nil {
		t.Errorf("build PVC should exist after the gate clears: %v", err)
	}
}

func TestReconcileStep3SnapshotClassNotFoundPastGate(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()
	className := "vanished-mid-build"
	ds.Spec.Storage.SnapshotClassName = &className

	s := unitScheme(t)
	rec := events.NewFakeRecorder(10)
	// The gate is skipped (build PVC exists) and the compile succeeded, but the named
	// snapshot class disappeared mid-build: Step 3's own mapping must surface the
	// same reason and detailed message the gate would have.
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, ownedBuildPVC(ds), succeededJob(ds)).
		Build()

	result, err := newFakeReconciler(c, s, rec).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != terminalRequeueAfter {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, terminalRequeueAfter)
	}
	cond := readyCondition(t, c, ds)
	if cond.Reason != string(osrmv1alpha1.ReasonSnapshotClassNotFound) {
		t.Errorf("Ready reason = %q, want %q", cond.Reason, osrmv1alpha1.ReasonSnapshotClassNotFound)
	}
	if !strings.Contains(cond.Message, className) {
		t.Errorf("message %q should name the missing class %q", cond.Message, className)
	}
	if e := drainEvent(rec); !strings.Contains(e, string(EventSnapshotClassNotFound)) {
		t.Errorf("event %q should mention %q", e, EventSnapshotClassNotFound)
	}
	assertFinished(t, c, ds, metav1.ConditionFalse)
}

func TestReconcileGateSkippedOncePVCExists(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()

	s := unitScheme(t)
	// The build PVC already exists and the compile succeeded, but the StorageClass is
	// gone (deleted mid-build — it is only needed at provisioning). The gate must NOT
	// re-run and stall the build: reconcile proceeds to the snapshot step.
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, ownedBuildPVC(ds), succeededJob(ds)).
		Build()

	result, err := newFakeReconciler(c, s, events.NewFakeRecorder(10)).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != (ctrl.Result{}) {
		t.Errorf("result = %+v, want no requeue", result)
	}
	if reason := readyReason(t, c, ds); reason != string(osrmv1alpha1.ReasonCreatingSnapshot) {
		t.Errorf("Ready reason = %q, want %q (gate skipped, build progressed)", reason, osrmv1alpha1.ReasonCreatingSnapshot)
	}
}

func TestReconcileSnapshotConflict(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()
	// Owned, succeeded Job → advance to Step 3; a same-named Snapshot the dataset does NOT own.
	foreign := &snapshotv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: ds.Name, Namespace: ds.Namespace},
	}

	s := unitScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, succeededJob(ds), foreign, wffcStorageClass(), defaultSnapshotClass()).
		Build()

	result, err := newFakeReconciler(c, s, events.NewFakeRecorder(10)).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != terminalRequeueAfter {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, terminalRequeueAfter)
	}
	if reason := readyReason(t, c, ds); reason != string(osrmv1alpha1.ReasonSnapshotConflict) {
		t.Errorf("Ready reason = %q, want %q", reason, osrmv1alpha1.ReasonSnapshotConflict)
	}
	assertFinished(t, c, ds, metav1.ConditionFalse)
}

// finishedDataset returns a dataset already terminal, with Finished stamped
// finishedAgo in the past — the shape every pass after a build sees.
func finishedDataset(finishedAgo time.Duration) *osrmv1alpha1.OSRMDataset {
	ds := unitDataset()
	ds.Status.Conditions = []metav1.Condition{
		{
			Type:               string(osrmv1alpha1.ConditionFinished),
			Status:             metav1.ConditionTrue,
			Reason:             string(osrmv1alpha1.ReasonSucceeded),
			LastTransitionTime: metav1.NewTime(time.Now().Add(-finishedAgo)),
		},
	}
	return ds
}

// compilePod returns a pod of the dataset's compile Job, matched the way the
// handler finds them: the job-name label plus the Job as controller owner.
func compilePod(ds *osrmv1alpha1.OSRMDataset, job *batchv1.Job, name string) *corev1.Pod {
	controller := true
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ds.Namespace,
			Labels:    map[string]string{batchv1.JobNameLabel: compiler.GetCompileJobName(ds.Name)},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "batch/v1", Kind: "Job", Name: job.Name, UID: job.UID, Controller: &controller,
			}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodSucceeded},
	}
}

func compilePodExists(t *testing.T, c client.Client, ds *osrmv1alpha1.OSRMDataset, name string) bool {
	t.Helper()
	err := c.Get(context.Background(), types.NamespacedName{Name: name, Namespace: ds.Namespace}, &corev1.Pod{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("unexpected error reading pod: %v", err)
	}
	return err == nil
}

// Inside the retention window the pods stay: a log collector, or a person running
// kubectl logs, still has them. The pass only schedules its own return.
func TestReconcileKeepsCompilePodsInsideRetentionWindow(t *testing.T) {
	ctx := context.Background()
	ds := finishedDataset(10 * time.Minute)
	job := succeededJob(ds)
	pod := compilePod(ds, job, "ds-compile-keep")

	s := unitScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, job, pod).
		Build()

	result, err := newFakeReconciler(c, s, events.NewFakeRecorder(10)).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter <= 0 || result.RequeueAfter > compilePodRetention {
		t.Errorf("RequeueAfter = %v, want the remainder of the %v window", result.RequeueAfter, compilePodRetention)
	}
	if !compilePodExists(t, c, ds, pod.Name) {
		t.Error("compile pod was deleted inside the retention window")
	}
}

// Past the window the pods go, which is what releases the build PVC they pin.
func TestReconcileReclaimsCompilePodsAfterRetentionWindow(t *testing.T) {
	ctx := context.Background()
	ds := finishedDataset(compilePodRetention + time.Minute)
	job := succeededJob(ds)
	pod := compilePod(ds, job, "ds-compile-reclaim")

	s := unitScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, job, pod).
		Build()

	result, err := newFakeReconciler(c, s, events.NewFakeRecorder(10)).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// A delete only asks the pod to go, so the pass polls rather than declaring victory.
	if result.RequeueAfter <= 0 {
		t.Errorf("result = %+v, want a requeue until the pods are observed gone", result)
	}
	if compilePodExists(t, c, ds, pod.Name) {
		t.Error("compile pod outlived the retention window")
	}

	// Second pass: nothing left, so the dataset finally goes quiet.
	result, err = newFakeReconciler(c, s, events.NewFakeRecorder(10)).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error on the second pass: %v", err)
	}
	if result != (ctrl.Result{}) {
		t.Errorf("result = %+v, want no requeue once no pods remain", result)
	}
}

// A delete cannot be taken back, so the reclaim must verify ownership and not trust
// the client-forgeable job-name label: a labeled pod this Job does not control is
// someone else's workload.
func TestReconcileReclaimLeavesForeignPodsAlone(t *testing.T) {
	ctx := context.Background()
	ds := finishedDataset(compilePodRetention + time.Minute)
	job := succeededJob(ds)

	ours := compilePod(ds, job, "ds-compile-ours")
	// Same label, no controller owner at all — a bare pod someone created.
	orphan := compilePod(ds, job, "someone-elses-pod")
	orphan.OwnerReferences = nil
	// Same label, controlled by a different Job that merely reuses the name.
	foreignJob := succeededJob(ds)
	foreignJob.UID = "a-different-job"
	adopted := compilePod(ds, foreignJob, "another-jobs-pod")

	s := unitScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, job, ours, orphan, adopted).
		Build()

	if _, err := newFakeReconciler(c, s, events.NewFakeRecorder(10)).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if compilePodExists(t, c, ds, ours.Name) {
		t.Error("the dataset's own compile pod should have been reclaimed")
	}
	if !compilePodExists(t, c, ds, orphan.Name) {
		t.Error("deleted an unowned pod that merely carried the job-name label")
	}
	if !compilePodExists(t, c, ds, adopted.Name) {
		t.Error("deleted a pod controlled by a different Job of the same name")
	}
}

// The Job itself is checked too: one this dataset does not control is not ours, and
// neither are its pods.
func TestReconcileReclaimIgnoresAForeignJob(t *testing.T) {
	ctx := context.Background()
	ds := finishedDataset(compilePodRetention + time.Minute)
	job := succeededJob(ds)
	job.OwnerReferences = nil
	pod := compilePod(ds, job, "not-our-job-pod")

	s := unitScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, job, pod).
		Build()

	result, err := newFakeReconciler(c, s, events.NewFakeRecorder(10)).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != (ctrl.Result{}) {
		t.Errorf("result = %+v, want no requeue for a Job we do not own", result)
	}
	if !compilePodExists(t, c, ds, pod.Name) {
		t.Error("deleted a pod belonging to a Job this dataset does not control")
	}
}

// The invariant the terminal short-circuit exists for: a Finished dataset whose Job
// has already been collected by its TTL must not rebuild anything. The cleanup
// carve-out must not become a path back into the build steps.
func TestReconcileFinishedDatasetNeverRecompiles(t *testing.T) {
	ctx := context.Background()
	ds := finishedDataset(compilePodRetention + time.Hour)

	s := unitScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, wffcStorageClass(), defaultSnapshotClass()).
		Build()

	result, err := newFakeReconciler(c, s, events.NewFakeRecorder(10)).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != (ctrl.Result{}) {
		t.Errorf("result = %+v, want no requeue", result)
	}

	jobs := &batchv1.JobList{}
	if err := c.List(ctx, jobs, client.InNamespace(ds.Namespace)); err != nil {
		t.Fatalf("listing jobs: %v", err)
	}
	if len(jobs.Items) != 0 {
		t.Errorf("a Finished dataset recreated %d compile Job(s)", len(jobs.Items))
	}
	pvcs := &corev1.PersistentVolumeClaimList{}
	if err := c.List(ctx, pvcs, client.InNamespace(ds.Namespace)); err != nil {
		t.Fatalf("listing pvcs: %v", err)
	}
	if len(pvcs.Items) != 0 {
		t.Errorf("a Finished dataset recreated %d build PVC(s)", len(pvcs.Items))
	}
}
