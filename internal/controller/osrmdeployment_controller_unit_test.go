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

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/dataset"
	"github.com/juliorenner/osrm-operator/internal/serving"
	"github.com/juliorenner/osrm-operator/internal/snapshot"
	"github.com/juliorenner/osrm-operator/internal/storage"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	ctrl "sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const testBackendVersion = "v6.0.0"

func deployUnitScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		osrmv1alpha1.AddToScheme, corev1.AddToScheme, appsv1.AddToScheme,
		storagev1.AddToScheme, snapshotv1.AddToScheme,
	} {
		if err := add(s); err != nil {
			t.Fatalf("failed to build scheme: %v", err)
		}
	}
	return s
}

func unitOSRMDeployment() *osrmv1alpha1.OSRMDeployment {
	return &osrmv1alpha1.OSRMDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "dep", Namespace: resourceNamespace, UID: "dep-uid"},
		Spec: osrmv1alpha1.OSRMDeploymentSpec{
			Dataset: osrmv1alpha1.DatasetSpec{
				Region:         "europe/croatia",
				Profile:        testProfileCar,
				BackendVersion: testBackendVersion,
				SourceDate:     "260713",
			},
			Storage: osrmv1alpha1.StorageSpec{
				StorageClassName: testStorageClassName,
				Size:             resource.MustParse("10Gi"),
			},
		},
	}
}

// wffcStorageClass is the happy-path StorageClass: WaitForFirstConsumer binding.
func wffcStorageClass() *storagev1.StorageClass {
	mode := storagev1.VolumeBindingWaitForFirstConsumer
	return &storagev1.StorageClass{
		ObjectMeta:        metav1.ObjectMeta{Name: testStorageClassName},
		Provisioner:       testCSIDriver,
		VolumeBindingMode: &mode,
	}
}

// defaultSnapshotClass is a VolumeSnapshotClass annotated as the cluster default.
func defaultSnapshotClass() *snapshotv1.VolumeSnapshotClass {
	return &snapshotv1.VolumeSnapshotClass{
		ObjectMeta: metav1.ObjectMeta{
			Name: "default-snapclass",
			Annotations: map[string]string{
				"snapshot.storage.kubernetes.io/is-default-class": "true",
			},
		},
		Driver:         testCSIDriver,
		DeletionPolicy: snapshotv1.VolumeSnapshotContentDelete,
	}
}

func newDeployReconciler(c client.Client, s *runtime.Scheme, rec events.EventRecorder) *OSRMDeploymentReconciler {
	// The fake client serves as both the cached client and the uncached reader.
	return newDeployReconcilerWithUncached(c, c, s, rec)
}

// newDeployReconcilerWithUncached wires a distinct uncached reader, letting tests
// diverge the GC release gate's view of the serving Deployment from the cache's.
func newDeployReconcilerWithUncached(c client.Client, uncached client.Reader,
	s *runtime.Scheme, rec events.EventRecorder) *OSRMDeploymentReconciler {
	return &OSRMDeploymentReconciler{
		Client:         c,
		APIReader:      uncached,
		Scheme:         s,
		StorageHandler: storage.New(c, s),
		DatasetHandler: dataset.New(c, s),
		ServingHandler: serving.New(c, uncached),
		Recorder:       rec,
	}
}

func deployFakeClientBuilder(s *runtime.Scheme) *fake.ClientBuilder {
	return fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDeployment{}, &osrmv1alpha1.OSRMDataset{})
}

func reconcileDeploy(t *testing.T, r *OSRMDeploymentReconciler,
	dep *osrmv1alpha1.OSRMDeployment) (ctrl.Result, error) {
	t.Helper()
	return r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: dep.Name, Namespace: dep.Namespace},
	})
}

// deployReadyCondition fetches the OSRMDeployment and returns its Ready condition.
func deployReadyCondition(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment) *metav1.Condition {
	t.Helper()
	got := getDeploy(t, c, dep)
	cond := meta.FindStatusCondition(got.Status.Conditions, string(ConditionReady))
	if cond == nil {
		t.Fatal("expected a Ready condition")
	}
	return cond
}

func getDeploy(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment) *osrmv1alpha1.OSRMDeployment {
	t.Helper()
	got := &osrmv1alpha1.OSRMDeployment{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: dep.Name, Namespace: dep.Namespace}, got); err != nil {
		t.Fatalf("get OSRMDeployment: %v", err)
	}
	return got
}

func assertDeployReadyFalse(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment,
	wantReason OSRMDeploymentConditionReason) {
	t.Helper()
	cond := deployReadyCondition(t, c, dep)
	if cond.Status != metav1.ConditionFalse {
		t.Errorf("Ready status = %q, want False", cond.Status)
	}
	if cond.Reason != string(wantReason) {
		t.Errorf("Ready reason = %q, want %q", cond.Reason, wantReason)
	}
}

// deploymentOwnerRef is a controller owner reference to the OSRMDeployment, so
// IsControlledBy ownership checks treat seeded resources as owned.
func deploymentOwnerRef(dep *osrmv1alpha1.OSRMDeployment) metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion: "osrm.juliorenner/v1alpha1",
		Kind:       "OSRMDeployment",
		Name:       dep.Name,
		UID:        dep.UID,
		Controller: ptr.To(true),
	}
}

// ownedDataset is the target dataset as the controller would create it: at the
// deterministic name, controller-owned, spec mirrored from the deployment. It carries
// no conditions (not yet built).
func ownedDataset(dep *osrmv1alpha1.OSRMDeployment) *osrmv1alpha1.OSRMDataset {
	return &osrmv1alpha1.OSRMDataset{
		ObjectMeta: metav1.ObjectMeta{
			Name:            dataset.GetTargetDatasetName(dep),
			Namespace:       dep.Namespace,
			Labels:          osrmv1alpha1.DeploymentLabels(dep.Name),
			OwnerReferences: []metav1.OwnerReference{deploymentOwnerRef(dep)},
		},
		Spec: osrmv1alpha1.OSRMDatasetSpec{
			Region:         dep.Spec.Dataset.Region,
			Profile:        dep.Spec.Dataset.Profile,
			SourceDate:     dep.Spec.Dataset.SourceDate,
			BackendVersion: dep.Spec.Dataset.BackendVersion,
			Storage:        dep.Spec.Storage,
		},
	}
}

// builtDataset is an ownedDataset that finished building successfully
// (Ready=True + Finished=True).
func builtDataset(dep *osrmv1alpha1.OSRMDeployment) *osrmv1alpha1.OSRMDataset {
	ds := ownedDataset(dep)
	for _, condType := range []OSRMDatasetConditionName{ConditionReady, ConditionFinished} {
		meta.SetStatusCondition(&ds.Status.Conditions, metav1.Condition{
			Type: string(condType), Status: metav1.ConditionTrue,
			Reason: string(ReasonSucceeded), Message: "Dataset built",
		})
	}
	return ds
}

// failedDataset is an ownedDataset that failed terminally: it Finished without
// becoming Ready because the pinned date has no extract upstream (SourceNotFound).
func failedDataset(dep *osrmv1alpha1.OSRMDeployment) *osrmv1alpha1.OSRMDataset {
	ds := ownedDataset(dep)
	meta.SetStatusCondition(&ds.Status.Conditions, metav1.Condition{
		Type: string(ConditionReady), Status: metav1.ConditionFalse,
		Reason: string(ReasonSourceNotFound), Message: "No source extract found",
	})
	meta.SetStatusCondition(&ds.Status.Conditions, metav1.Condition{
		Type: string(ConditionFinished), Status: metav1.ConditionTrue,
		Reason: string(ReasonSourceNotFound), Message: "No source extract found",
	})
	return ds
}

func TestDeployReconcileStorageClassNotFound(t *testing.T) {
	dep := unitOSRMDeployment()
	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	// No StorageClass seeded.
	c := deployFakeClientBuilder(s).WithObjects(dep).Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != terminalRequeueAfter {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, terminalRequeueAfter)
	}
	assertDeployReadyFalse(t, c, dep, DeployReasonStorageClassNotFound)

	// Nothing downstream may exist: no dataset, no serving Deployment.
	ds := &osrmv1alpha1.OSRMDataset{}
	if err := c.Get(context.Background(), types.NamespacedName{
		Name: dataset.GetTargetDatasetName(dep), Namespace: dep.Namespace}, ds); !apierrors.IsNotFound(err) {
		t.Errorf("dataset should not be created, get err = %v", err)
	}
	assertNoServingDeployment(t, c, dep)
}

func TestDeployReconcileStorageClassImmediateBinding(t *testing.T) {
	dep := unitOSRMDeployment()
	sc := wffcStorageClass()
	mode := storagev1.VolumeBindingImmediate
	sc.VolumeBindingMode = &mode

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).WithObjects(dep, sc).Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != terminalRequeueAfter {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, terminalRequeueAfter)
	}
	assertDeployReadyFalse(t, c, dep, DeployReasonStorageClassMisconfigured)
	cond := deployReadyCondition(t, c, dep)
	if !strings.Contains(cond.Message, "volumeBindingMode") {
		t.Errorf("message %q should name the misconfigured field volumeBindingMode", cond.Message)
	}
	// The blocked swap is also surfaced as dataset currency: the target cannot be
	// built until the class is corrected.
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, DeployReasonStorageClassMisconfigured)
}

func TestDeployReconcileRelaysDatasetGateReason(t *testing.T) {
	dep := unitOSRMDeployment()
	// The owned dataset is blocked on a build prerequisite it now validates itself
	// (the deployment no longer checks snapshot classes). The deployment must relay
	// the dataset's reason through its DatasetNotReady message (R6) so
	// `kubectl get osrmdeployments` stays diagnosable.
	ds := ownedDataset(dep)
	meta.SetStatusCondition(&ds.Status.Conditions, metav1.Condition{
		Type: string(ConditionReady), Status: metav1.ConditionFalse,
		Reason:  string(ReasonSnapshotClassNotFound),
		Message: "No default VolumeSnapshotClass found",
	})

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).WithObjects(dep, wffcStorageClass(), ds).Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != (ctrl.Result{}) {
		t.Errorf("result = %+v, want no requeue (the dataset watch wakes us)", result)
	}
	assertDeployReadyFalse(t, c, dep, DeployReasonDatasetNotReady)
	cond := deployReadyCondition(t, c, dep)
	if !strings.Contains(cond.Message, string(ReasonSnapshotClassNotFound)) {
		t.Errorf("message %q should relay the dataset's reason %q", cond.Message, ReasonSnapshotClassNotFound)
	}
}

func TestDeployReconcileCreatesDataset(t *testing.T) {
	ctx := context.Background()
	dep := unitOSRMDeployment()
	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).WithObjects(dep, wffcStorageClass(), defaultSnapshotClass()).Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != (ctrl.Result{}) {
		t.Errorf("result = %+v, want no requeue (the dataset watch wakes us)", result)
	}

	name := dataset.GetTargetDatasetName(dep)
	ds := &osrmv1alpha1.OSRMDataset{}
	if err := c.Get(ctx, types.NamespacedName{Name: name, Namespace: dep.Namespace}, ds); err != nil {
		t.Fatalf("expected the dataset to have been created: %v", err)
	}
	if !metav1.IsControlledBy(ds, dep) {
		t.Error("dataset should carry a controller owner-ref to the OSRMDeployment")
	}
	if ds.Spec.Region != dep.Spec.Dataset.Region ||
		ds.Spec.Profile != dep.Spec.Dataset.Profile ||
		ds.Spec.SourceDate != dep.Spec.Dataset.SourceDate ||
		ds.Spec.BackendVersion != dep.Spec.Dataset.BackendVersion {
		t.Errorf("dataset spec %+v does not mirror the deployment's dataset spec %+v",
			ds.Spec, dep.Spec.Dataset)
	}
	if ds.Spec.Storage.StorageClassName != dep.Spec.Storage.StorageClassName ||
		!ds.Spec.Storage.Size.Equal(dep.Spec.Storage.Size) {
		t.Errorf("dataset storage %+v should copy the deployment's storage %+v",
			ds.Spec.Storage, dep.Spec.Storage)
	}

	// The served* triple only updates once serving is actually Ready — a dataset
	// that is merely created (still building) must not be reported as served.
	if got := getDeploy(t, c, dep); got.Status.Served.Dataset != "" {
		t.Errorf("status.servedDataset = %q, want empty until serving is Ready", got.Status.Served.Dataset)
	}
	assertDeployReadyFalse(t, c, dep, DeployReasonDatasetNotReady)
}

func TestDeployReconcileDatasetNotReady(t *testing.T) {
	dep := unitOSRMDeployment()
	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ownedDataset(dep)).
		Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != (ctrl.Result{}) {
		t.Errorf("result = %+v, want no requeue (the dataset watch wakes us)", result)
	}
	assertDeployReadyFalse(t, c, dep, DeployReasonDatasetNotReady)
	assertNoServingDeployment(t, c, dep)
}

func TestDeployReconcileDatasetReadyCreatesServing(t *testing.T) {
	ctx := context.Background()
	dep := unitOSRMDeployment()
	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), builtDataset(dep)).
		Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != (ctrl.Result{}) {
		t.Errorf("result = %+v, want no requeue (Owns watch drives readiness)", result)
	}

	deploy := &appsv1.Deployment{}
	if err := c.Get(ctx, types.NamespacedName{Name: dep.Name, Namespace: dep.Namespace}, deploy); err != nil {
		t.Fatalf("expected the serving Deployment to have been created: %v", err)
	}
	if !metav1.IsControlledBy(deploy, dep) {
		t.Error("serving Deployment should carry a controller owner-ref to the OSRMDeployment")
	}
	svc := &corev1.Service{}
	if err := c.Get(ctx, types.NamespacedName{Name: dep.Name, Namespace: dep.Namespace}, svc); err != nil {
		t.Fatalf("expected the Service to have been created: %v", err)
	}
	if !metav1.IsControlledBy(svc, dep) {
		t.Error("Service should carry a controller owner-ref to the OSRMDeployment")
	}

	// Fresh Deployment, no available replicas yet → Deploying.
	assertDeployReadyFalse(t, c, dep, DeployReasonDeploying)
}

func TestDeployReconcileServingAvailable(t *testing.T) {
	dep := unitOSRMDeployment()
	// A live serving Deployment already rolled out: available and observed.
	liveDeploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:            dep.Name,
			Namespace:       dep.Namespace,
			OwnerReferences: []metav1.OwnerReference{deploymentOwnerRef(dep)},
		},
		Status: appsv1.DeploymentStatus{
			ObservedGeneration: 999,
			Replicas:           1,
			UpdatedReplicas:    1,
			AvailableReplicas:  1,
		},
	}

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), builtDataset(dep), liveDeploy).
		Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != (ctrl.Result{}) {
		t.Errorf("result = %+v, want no requeue", result)
	}

	cond := deployReadyCondition(t, c, dep)
	if cond.Status != metav1.ConditionTrue {
		t.Errorf("Ready status = %q, want True", cond.Status)
	}
	if cond.Reason != string(DeployReasonReady) {
		t.Errorf("Ready reason = %q, want %q", cond.Reason, DeployReasonReady)
	}

	got := getDeploy(t, c, dep)
	if got.Status.Served.Dataset != dataset.GetTargetDatasetName(dep) {
		t.Errorf("status.servedDataset = %q, want %q", got.Status.Served.Dataset, dataset.GetTargetDatasetName(dep))
	}
	if got.Status.Served.SourceDate != dep.Spec.Dataset.SourceDate {
		t.Errorf("status.servedSourceDate = %q, want %q", got.Status.Served.SourceDate, dep.Spec.Dataset.SourceDate)
	}
	if got.Status.Served.BackendVersion != testBackendVersion {
		t.Errorf("status.servedBackendVersion = %q, want %q", got.Status.Served.BackendVersion, testBackendVersion)
	}
	if got.Status.ServiceName != serving.GetServiceName(dep) {
		t.Errorf("status.serviceName = %q, want %q", got.Status.ServiceName, serving.GetServiceName(dep))
	}
}

func TestDeployReconcileDatasetConflict(t *testing.T) {
	ctx := context.Background()
	dep := unitOSRMDeployment()
	// A same-named dataset the deployment does NOT own → conflict, never adoption.
	foreign := ownedDataset(dep)
	foreign.OwnerReferences = nil

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), foreign).
		Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != terminalRequeueAfter {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, terminalRequeueAfter)
	}
	assertDeployReadyFalse(t, c, dep, DeployReasonDatasetConflict)
	if e := drainEvent(rec); !strings.Contains(e, string(EventDatasetConflict)) {
		t.Errorf("event %q should mention %q", e, EventDatasetConflict)
	}

	// The foreign dataset must not have been adopted.
	ds := &osrmv1alpha1.OSRMDataset{}
	if err := c.Get(ctx, types.NamespacedName{Name: foreign.Name, Namespace: foreign.Namespace}, ds); err != nil {
		t.Fatalf("get dataset: %v", err)
	}
	if len(ds.OwnerReferences) != 0 {
		t.Errorf("foreign dataset owner refs = %+v, want none (never adopt)", ds.OwnerReferences)
	}
	assertNoServingDeployment(t, c, dep)
}

func TestDeployReconcileDatasetFailed(t *testing.T) {
	dep := unitOSRMDeployment()
	// The owned dataset failed terminally: SourceNotFound + Finished=True.
	ds := failedDataset(dep)

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds).
		Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != terminalRequeueAfter {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, terminalRequeueAfter)
	}
	assertDeployReadyFalse(t, c, dep, DeployReasonDatasetFailed)
	cond := deployReadyCondition(t, c, dep)
	if !strings.Contains(cond.Message, string(ReasonSourceNotFound)) {
		t.Errorf("message %q should carry the dataset's own reason %q", cond.Message, ReasonSourceNotFound)
	}
	if e := drainEvent(rec); !strings.Contains(e, string(EventDatasetFailed)) {
		t.Errorf("event %q should mention %q", e, EventDatasetFailed)
	}
	assertNoServingDeployment(t, c, dep)
}

func TestDeployReconcileDeploymentConflict(t *testing.T) {
	dep := unitOSRMDeployment()
	// A same-named serving Deployment the OSRMDeployment does NOT own.
	foreign := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: dep.Name, Namespace: dep.Namespace},
	}

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), builtDataset(dep), foreign).
		Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != terminalRequeueAfter {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, terminalRequeueAfter)
	}
	assertDeployReadyFalse(t, c, dep, DeployReasonDeploymentConflict)
	if e := drainEvent(rec); !strings.Contains(e, string(EventDeploymentConflict)) {
		t.Errorf("event %q should mention %q", e, EventDeploymentConflict)
	}
}

func TestDeployReconcileIdempotent(t *testing.T) {
	ctx := context.Background()
	dep := unitOSRMDeployment()
	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).WithObjects(dep, wffcStorageClass(), defaultSnapshotClass()).Build()
	r := newDeployReconciler(c, s, rec)

	for range 2 {
		if _, err := reconcileDeploy(t, r, dep); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}

	list := &osrmv1alpha1.OSRMDatasetList{}
	if err := c.List(ctx, list, client.InNamespace(dep.Namespace)); err != nil {
		t.Fatalf("list datasets: %v", err)
	}
	if len(list.Items) != 1 {
		t.Errorf("dataset count = %d, want exactly 1 (re-reconcile must be a no-op)", len(list.Items))
	}
}

// assertNoServingDeployment asserts the serving Deployment was not created.
func assertNoServingDeployment(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment) {
	t.Helper()
	deploy := &appsv1.Deployment{}
	err := c.Get(context.Background(), types.NamespacedName{Name: dep.Name, Namespace: dep.Namespace}, deploy)
	if !apierrors.IsNotFound(err) {
		t.Errorf("serving Deployment should not exist, get err = %v", err)
	}
}

// ---------------------------------------------------------------------------
// Swap-window fixtures and tests: the deployment already serves dataset A while
// the spec targets a different dataset B.
// ---------------------------------------------------------------------------

const (
	editedSourceDate     = "260801"
	editedBackendVersion = "v6.1.0"
)

// retargetDatasetSpec edits the mutable dataset intent (the swap trigger): a new
// sourceDate and backendVersion mint a new deterministic target-dataset name.
func retargetDatasetSpec(dep *osrmv1alpha1.OSRMDeployment) {
	dep.Spec.Dataset.SourceDate = editedSourceDate
	dep.Spec.Dataset.BackendVersion = editedBackendVersion
}

// markServed seeds the status the controller would have recorded after a completed
// rollout of ds.
func markServed(dep *osrmv1alpha1.OSRMDeployment, ds *osrmv1alpha1.OSRMDataset) {
	dep.Status.Served.Dataset = ds.Name
	dep.Status.Served.SourceDate = ds.Spec.SourceDate
	dep.Status.Served.BackendVersion = ds.Spec.BackendVersion
	dep.Status.ServiceName = serving.GetServiceName(dep)
}

// liveServingDeployment is the live serving Deployment mid-life fixtures seed:
// controller-owned, pod template restoring from ds's VolumeSnapshot, caller-chosen
// replicas and status.
func liveServingDeployment(dep *osrmv1alpha1.OSRMDeployment, ds *osrmv1alpha1.OSRMDataset,
	replicas int32, status appsv1.DeploymentStatus) *appsv1.Deployment {
	labels := osrmv1alpha1.DeploymentLabels(dep.Name)
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:            serving.GetServingName(dep),
			Namespace:       dep.Namespace,
			Labels:          labels,
			OwnerReferences: []metav1.OwnerReference{deploymentOwnerRef(dep)},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(replicas),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					Volumes: []corev1.Volume{{
						Name: "osrm-data",
						VolumeSource: corev1.VolumeSource{
							Ephemeral: &corev1.EphemeralVolumeSource{
								VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{
									Spec: corev1.PersistentVolumeClaimSpec{
										DataSource: &corev1.TypedLocalObjectReference{
											// Must match the group the serving builder writes
											// (serving's snapshotAPIGroup); a different string
											// makes ServedSnapshotName miss the volume entirely.
											APIGroup: ptr.To("snapshot.storage.k8s.io"),
											Kind:     "VolumeSnapshot",
											Name:     snapshot.GetSnapshotName(ds.Name),
										},
									},
								},
							},
						},
					}},
				},
			},
		},
		Status: status,
	}
}

// rolledOutStatus is the status of a Deployment whose rollout fully converged at one
// replica. The high observedGeneration keeps RolloutComplete true across the fake
// client's generation bumps.
func rolledOutStatus() appsv1.DeploymentStatus {
	return appsv1.DeploymentStatus{
		ObservedGeneration: 999,
		Replicas:           1,
		UpdatedReplicas:    1,
		AvailableReplicas:  1,
	}
}

// swapFixture is the mid-swap seed: the deployment serves dataset A (built; live
// Deployment rolled out at 1 replica; served* recorded) and the spec was then edited
// to target a new dataset identity B.
func swapFixture() (dep *osrmv1alpha1.OSRMDeployment, servedDS *osrmv1alpha1.OSRMDataset,
	live *appsv1.Deployment) {
	dep = unitOSRMDeployment()
	servedDS = builtDataset(dep)
	live = liveServingDeployment(dep, servedDS, 1, rolledOutStatus())
	markServed(dep, servedDS)
	retargetDatasetSpec(dep)
	return dep, servedDS, live
}

func assertDeployReadyTrue(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment) *metav1.Condition {
	t.Helper()
	cond := deployReadyCondition(t, c, dep)
	if cond.Status != metav1.ConditionTrue {
		t.Errorf("Ready = %q (%s: %s), want True", cond.Status, cond.Reason, cond.Message)
	}
	if cond.Reason != string(DeployReasonReady) {
		t.Errorf("Ready reason = %q, want %q", cond.Reason, DeployReasonReady)
	}
	return cond
}

func assertDatasetUpToDate(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment,
	wantStatus metav1.ConditionStatus, wantReason OSRMDeploymentConditionReason) *metav1.Condition {
	t.Helper()
	got := getDeploy(t, c, dep)
	cond := meta.FindStatusCondition(got.Status.Conditions, string(ConditionDatasetUpToDate))
	if cond == nil {
		t.Fatal("expected a DatasetUpToDate condition")
	}
	if cond.Status != wantStatus {
		t.Errorf("DatasetUpToDate = %q (%s: %s), want %q", cond.Status, cond.Reason, cond.Message, wantStatus)
	}
	if cond.Reason != string(wantReason) {
		t.Errorf("DatasetUpToDate reason = %q, want %q", cond.Reason, wantReason)
	}
	return cond
}

// servingSnapshotRef returns the VolumeSnapshot the live serving Deployment's pod
// template restores from — which dataset the apply payload was built from.
func servingSnapshotRef(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment) string {
	t.Helper()
	deploy := &appsv1.Deployment{}
	if err := c.Get(context.Background(),
		types.NamespacedName{Name: dep.Name, Namespace: dep.Namespace}, deploy); err != nil {
		t.Fatalf("get serving Deployment: %v", err)
	}
	name, ok := serving.ServedSnapshotName(deploy)
	if !ok {
		t.Fatal("serving Deployment has no snapshot-backed volume")
	}
	return name
}

// Build window: serving A with the spec retargeted to B — the target is created
// and builds while A keeps serving and Ready stays True; swap state lands on
// DatasetUpToDate and status.targetDataset.
func TestDeploySwapBuildWindowKeepsServing(t *testing.T) {
	ctx := context.Background()
	dep, servedDS, live := swapFixture()
	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).
		Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != (ctrl.Result{}) {
		t.Errorf("result = %+v, want no requeue (the dataset watch wakes us)", result)
	}

	targetName := dataset.GetTargetDatasetName(dep)
	target := &osrmv1alpha1.OSRMDataset{}
	if err := c.Get(ctx, types.NamespacedName{Name: targetName, Namespace: dep.Namespace}, target); err != nil {
		t.Fatalf("expected the target dataset to have been created: %v", err)
	}
	if !metav1.IsControlledBy(target, dep) {
		t.Error("target dataset should carry a controller owner-ref to the OSRMDeployment")
	}

	assertDeployReadyTrue(t, c, dep)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, DeployReasonBuildingDataset)

	got := getDeploy(t, c, dep)
	if got.Status.TargetDataset != targetName {
		t.Errorf("status.targetDataset = %q, want %q", got.Status.TargetDataset, targetName)
	}
	if got.Status.Served.Dataset != servedDS.Name ||
		got.Status.Served.SourceDate != servedDS.Spec.SourceDate ||
		got.Status.Served.BackendVersion != servedDS.Spec.BackendVersion {
		t.Errorf("served* = %q/%q/%q, want still %q/%q/%q (flip only on rollout completion)",
			got.Status.Served.Dataset, got.Status.Served.SourceDate, got.Status.Served.BackendVersion,
			servedDS.Name, servedDS.Spec.SourceDate, servedDS.Spec.BackendVersion)
	}
	if ref := servingSnapshotRef(t, c, dep); ref != snapshot.GetSnapshotName(servedDS.Name) {
		t.Errorf("apply payload snapshot = %q, want served dataset's %q", ref, snapshot.GetSnapshotName(servedDS.Name))
	}
}

// Repoint: the target built — the apply payload flips to the target's snapshot
// and image while the rollout runs; served* stays on A until completion.
func TestDeploySwapRepointsToBuiltTarget(t *testing.T) {
	ctx := context.Background()
	dep, servedDS, live := swapFixture()
	// The repoint just happened: no replica runs the new template yet, the old pod
	// still serves.
	live.Status = appsv1.DeploymentStatus{
		ObservedGeneration: 999,
		Replicas:           1,
		UpdatedReplicas:    0,
		AvailableReplicas:  1,
	}
	targetDS := builtDataset(dep)

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, targetDS, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if ref := servingSnapshotRef(t, c, dep); ref != snapshot.GetSnapshotName(targetDS.Name) {
		t.Errorf("apply payload snapshot = %q, want target dataset's %q", ref, snapshot.GetSnapshotName(targetDS.Name))
	}
	deploy := &appsv1.Deployment{}
	if err := c.Get(ctx, types.NamespacedName{Name: dep.Name, Namespace: dep.Namespace}, deploy); err != nil {
		t.Fatalf("get serving Deployment: %v", err)
	}
	if image := deploy.Spec.Template.Spec.Containers[0].Image; !strings.Contains(image, editedBackendVersion) {
		t.Errorf("serving image = %q, should run the target dataset's engine %q", image, editedBackendVersion)
	}

	assertDeployReadyTrue(t, c, dep)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, DeployReasonRollingOut)
	if got := getDeploy(t, c, dep); got.Status.Served.Dataset != servedDS.Name {
		t.Errorf("status.servedDataset = %q, want still %q while the rollout runs",
			got.Status.Served.Dataset, servedDS.Name)
	}
}

// Completion: the rollout onto the target converged — served* flips atomically,
// targetDataset clears, DatasetUpToDate turns True.
func TestDeploySwapCompletionFlipsServed(t *testing.T) {
	dep, servedDS, _ := swapFixture()
	targetDS := builtDataset(dep)
	live := liveServingDeployment(dep, targetDS, 1, rolledOutStatus())
	dep.Status.TargetDataset = targetDS.Name // as the previous pass recorded

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, targetDS, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDeployReadyTrue(t, c, dep)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, DeployReasonUpToDate)
	got := getDeploy(t, c, dep)
	if got.Status.Served.Dataset != targetDS.Name ||
		got.Status.Served.SourceDate != editedSourceDate ||
		got.Status.Served.BackendVersion != editedBackendVersion {
		t.Errorf("served* = %q/%q/%q, want the completed target %q/%q/%q",
			got.Status.Served.Dataset, got.Status.Served.SourceDate, got.Status.Served.BackendVersion,
			targetDS.Name, editedSourceDate, editedBackendVersion)
	}
	if got.Status.TargetDataset != "" {
		t.Errorf("status.targetDataset = %q, want cleared once served == target", got.Status.TargetDataset)
	}
}

// The target build failed terminally — serving continues, Ready stays True, and
// the failure lands on DatasetUpToDate with the dataset's own reason relayed.
func TestDeploySwapTargetFailedKeepsServing(t *testing.T) {
	dep, servedDS, live := swapFixture()
	targetDS := failedDataset(dep)

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, targetDS, live).
		Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != terminalRequeueAfter {
		t.Errorf("RequeueAfter = %v, want %v (no watch fires when a human fixes the source)",
			result.RequeueAfter, terminalRequeueAfter)
	}

	assertDeployReadyTrue(t, c, dep)
	cond := assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, DeployReasonTargetDatasetFailed)
	if !strings.Contains(cond.Message, string(ReasonSourceNotFound)) ||
		!strings.Contains(cond.Message, targetDS.Name) {
		t.Errorf("message %q should relay the target's name and its own reason %q",
			cond.Message, ReasonSourceNotFound)
	}
	if e := drainEvent(rec); !strings.Contains(e, string(EventDatasetFailed)) {
		t.Errorf("event %q should mention %q", e, EventDatasetFailed)
	}
	if ref := servingSnapshotRef(t, c, dep); ref != snapshot.GetSnapshotName(servedDS.Name) {
		t.Errorf("apply payload snapshot = %q, want still the served dataset's %q",
			ref, snapshot.GetSnapshotName(servedDS.Name))
	}
}

// A serving-config edit during a pending swap reconciles in place against the
// served dataset's identity — it never waits for the swap.
func TestDeployServingEditAppliesDuringSwap(t *testing.T) {
	ctx := context.Background()
	dep, servedDS, live := swapFixture()
	dep.Spec.Serving.Replicas = ptr.To(int32(3))

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	deploy := &appsv1.Deployment{}
	if err := c.Get(ctx, types.NamespacedName{Name: dep.Name, Namespace: dep.Namespace}, deploy); err != nil {
		t.Fatalf("get serving Deployment: %v", err)
	}
	if deploy.Spec.Replicas == nil || *deploy.Spec.Replicas != 3 {
		t.Errorf("replicas = %v, want 3 (serving edits apply mid-swap)", deploy.Spec.Replicas)
	}
	if ref := servingSnapshotRef(t, c, dep); ref != snapshot.GetSnapshotName(servedDS.Name) {
		t.Errorf("apply payload snapshot = %q, want still the served dataset's %q",
			ref, snapshot.GetSnapshotName(servedDS.Name))
	}
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, DeployReasonBuildingDataset)
}

// Mid-life unavailability: a previously-serving Deployment with zero available
// replicas is the serving-side Ready=False (reason Unavailable).
func TestDeployMidLifeUnavailable(t *testing.T) {
	dep := unitOSRMDeployment()
	ds := builtDataset(dep)
	markServed(dep, ds)
	live := liveServingDeployment(dep, ds, 1, appsv1.DeploymentStatus{
		ObservedGeneration: 999,
		Replicas:           1,
		UpdatedReplicas:    1,
		AvailableReplicas:  0,
	})

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDeployReadyFalse(t, c, dep, DeployReasonUnavailable)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, DeployReasonUpToDate)
}

// Partial capacity: an availability shortfall with at least one replica available
// keeps Ready=True and relays the Deployment's own counters in the message.
func TestDeployMidLifePartialCapacityStaysReady(t *testing.T) {
	dep := unitOSRMDeployment()
	dep.Spec.Serving.Replicas = ptr.To(int32(3))
	ds := builtDataset(dep)
	markServed(dep, ds)
	live := liveServingDeployment(dep, ds, 3, appsv1.DeploymentStatus{
		ObservedGeneration: 999,
		Replicas:           3,
		UpdatedReplicas:    3,
		AvailableReplicas:  1,
	})

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	cond := assertDeployReadyTrue(t, c, dep)
	if !strings.Contains(cond.Message, "1/3") {
		t.Errorf("Ready message %q should relay the shortfall from the Deployment's counters (1/3)",
			cond.Message)
	}
	assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, DeployReasonUpToDate)
}

// Serving-side conflict mid-swap: ownership of the serving Deployment is unclear, so
// the Ready=False conflict semantics are preserved even while a swap is pending —
// the single exception to keeping target-side state off Ready.
func TestDeployMidSwapDeploymentConflictStaysReadyFalse(t *testing.T) {
	dep, servedDS, _ := swapFixture()
	foreign := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: dep.Name, Namespace: dep.Namespace},
	}

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, foreign).
		Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != terminalRequeueAfter {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, terminalRequeueAfter)
	}
	assertDeployReadyFalse(t, c, dep, DeployReasonDeploymentConflict)
	if e := drainEvent(rec); !strings.Contains(e, string(EventDeploymentConflict)) {
		t.Errorf("event %q should mention %q", e, EventDeploymentConflict)
	}
}

// Resolution fallback: the live serving Deployment was deleted mid-swap — the served
// dataset resolves from status.servedDataset and the apply recreates the Deployment
// from it, never from the still-building target.
func TestDeployResolutionFallsBackToStatusServed(t *testing.T) {
	dep, servedDS, _ := swapFixture() // live Deployment NOT seeded

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if ref := servingSnapshotRef(t, c, dep); ref != snapshot.GetSnapshotName(servedDS.Name) {
		t.Errorf("recreated Deployment snapshot = %q, want the served dataset's %q",
			ref, snapshot.GetSnapshotName(servedDS.Name))
	}
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, DeployReasonBuildingDataset)
	// The recreated Deployment has no available replicas yet: traffic is down, which
	// is exactly the serving-side Unavailable state.
	assertDeployReadyFalse(t, c, dep, DeployReasonUnavailable)
}

// Resolution fallback: status.servedDataset names a dataset that no longer exists —
// nothing is served, so initial-deploy semantics apply and no payload is ever built
// from the missing object.
func TestDeployStaleServedStatusFallsBackToInitialDeploy(t *testing.T) {
	ctx := context.Background()
	dep := unitOSRMDeployment()
	dep.Status.Served.Dataset = "ghost-dataset"

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass()).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDeployReadyFalse(t, c, dep, DeployReasonDatasetNotReady)
	assertNoServingDeployment(t, c, dep)
	target := &osrmv1alpha1.OSRMDataset{}
	if err := c.Get(ctx, types.NamespacedName{
		Name: dataset.GetTargetDatasetName(dep), Namespace: dep.Namespace}, target); err != nil {
		t.Errorf("the target dataset should have been created: %v", err)
	}
}

// Live-template resolution (the primary path): status.servedDataset was never
// recorded, but the live serving Deployment's pod template restores from dataset A's
// snapshot with the rollout complete — A resolves as served from the template alone,
// so serving-mode semantics apply (Ready=True, the still-building target lands on
// DatasetUpToDate) and served* is recorded from the resolved dataset. With the
// status fallback empty, only the live path can explain this outcome.
func TestDeployLiveTemplateResolvesServedWithoutStatus(t *testing.T) {
	dep := unitOSRMDeployment()
	servedDS := builtDataset(dep)
	live := liveServingDeployment(dep, servedDS, 1, rolledOutStatus())
	// No markServed: the recorded served dataset stays empty on purpose.
	retargetDatasetSpec(dep)

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDeployReadyTrue(t, c, dep)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, DeployReasonBuildingDataset)
	got := getDeploy(t, c, dep)
	if got.Status.Served.Dataset != servedDS.Name ||
		got.Status.Served.SourceDate != servedDS.Spec.SourceDate ||
		got.Status.Served.BackendVersion != servedDS.Spec.BackendVersion {
		t.Errorf("served* = %q/%q/%q, want the template-resolved %q/%q/%q",
			got.Status.Served.Dataset, got.Status.Served.SourceDate, got.Status.Served.BackendVersion,
			servedDS.Name, servedDS.Spec.SourceDate, servedDS.Spec.BackendVersion)
	}
	if ref := servingSnapshotRef(t, c, dep); ref != snapshot.GetSnapshotName(servedDS.Name) {
		t.Errorf("apply payload snapshot = %q, want the served dataset's %q",
			ref, snapshot.GetSnapshotName(servedDS.Name))
	}
}

// Completion gate on live-template resolution: the pod template already references
// the CURRENT target's snapshot but no updated replica runs it yet — the target must
// not resolve as served. With no recorded served dataset either, initial-deploy
// semantics apply: Ready=False (Deploying) and served* stays empty; without the gate
// the pass would claim the target is served while only old pods answer traffic.
func TestDeployIncompleteRolloutDoesNotResolveTargetAsServed(t *testing.T) {
	dep := unitOSRMDeployment()
	targetDS := builtDataset(dep)
	// An old-ReplicaSet pod is still available, but zero replicas run the target's
	// template.
	live := liveServingDeployment(dep, targetDS, 1, appsv1.DeploymentStatus{
		ObservedGeneration: 999,
		Replicas:           1,
		UpdatedReplicas:    0,
		AvailableReplicas:  1,
	})

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), targetDS, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDeployReadyFalse(t, c, dep, DeployReasonDeploying)
	if got := getDeploy(t, c, dep); got.Status.Served.Dataset != "" {
		t.Errorf("status.servedDataset = %q, want empty until the rollout onto the target completes",
			got.Status.Served.Dataset)
	}
}

// Mid-life storage-prereq failure: a StorageClass deleted while serving blocks only
// the target side — serving continues, Ready stays True, target creation is skipped.
func TestDeployMidLifeStorageClassGoneBlocksSwapOnly(t *testing.T) {
	ctx := context.Background()
	dep, servedDS, live := swapFixture()

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	// No StorageClass seeded: it was deleted while serving.
	c := deployFakeClientBuilder(s).
		WithObjects(dep, defaultSnapshotClass(), servedDS, live).
		Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != terminalRequeueAfter {
		t.Errorf("RequeueAfter = %v, want %v (no watch fires when the class reappears)",
			result.RequeueAfter, terminalRequeueAfter)
	}

	assertDeployReadyTrue(t, c, dep)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, DeployReasonStorageClassNotFound)
	target := &osrmv1alpha1.OSRMDataset{}
	err = c.Get(ctx, types.NamespacedName{
		Name: dataset.GetTargetDatasetName(dep), Namespace: dep.Namespace}, target)
	if !apierrors.IsNotFound(err) {
		t.Errorf("target dataset must not be created while the storage prereq fails, get err = %v", err)
	}
}

// ---------------------------------------------------------------------------
// Dataset garbage collection: owned datasets outside the {served, target}
// keep-set are deleted once the serving rollout is observed complete on a
// fresh uncached read (ADR-0009 cascades their build artifacts).
// ---------------------------------------------------------------------------

// postSwapFixture is the completed-swap seed: dataset A (built under the original
// spec) was superseded — the spec was retargeted, dataset B built, the rollout onto B
// completed, and served* records B — while A is still owned and labeled.
func postSwapFixture() (dep *osrmv1alpha1.OSRMDeployment, oldDS, targetDS *osrmv1alpha1.OSRMDataset,
	live *appsv1.Deployment) {
	dep = unitOSRMDeployment()
	oldDS = builtDataset(dep)
	retargetDatasetSpec(dep)
	targetDS = builtDataset(dep)
	live = liveServingDeployment(dep, targetDS, 1, rolledOutStatus())
	markServed(dep, targetDS)
	return dep, oldDS, targetDS, live
}

// assertDatasetExists asserts the named OSRMDataset still exists.
func assertDatasetExists(t *testing.T, c client.Client, ds *osrmv1alpha1.OSRMDataset) {
	t.Helper()
	got := &osrmv1alpha1.OSRMDataset{}
	if err := c.Get(context.Background(),
		types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace}, got); err != nil {
		t.Errorf("dataset %q should still exist: %v", ds.Name, err)
	}
}

// assertDatasetGone asserts the named OSRMDataset was deleted.
func assertDatasetGone(t *testing.T, c client.Client, ds *osrmv1alpha1.OSRMDataset) {
	t.Helper()
	got := &osrmv1alpha1.OSRMDataset{}
	err := c.Get(context.Background(),
		types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace}, got)
	if !apierrors.IsNotFound(err) {
		t.Errorf("dataset %q should have been deleted, get err = %v", ds.Name, err)
	}
}

// Post-swap: the previously served dataset A is outside the keep-set and the
// rollout onto B is observed complete — A is deleted; the pass after A is already
// gone is a no-op (idempotent).
func TestDeployGCDeletesPreviousDatasetAfterSwap(t *testing.T) {
	dep, oldDS, targetDS, live := postSwapFixture()

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), oldDS, targetDS, live).
		Build()
	r := newDeployReconciler(c, s, rec)

	result, err := reconcileDeploy(t, r, dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != (ctrl.Result{}) {
		t.Errorf("result = %+v, want no requeue once the orphan is collected", result)
	}
	assertDatasetGone(t, c, oldDS)
	assertDatasetExists(t, c, targetDS)
	assertDeployReadyTrue(t, c, dep)

	// Second pass with A already gone: still green, nothing else deleted.
	if _, err := reconcileDeploy(t, r, dep); err != nil {
		t.Fatalf("re-reconcile after collection must be a no-op, got: %v", err)
	}
	assertDatasetExists(t, c, targetDS)
}

// A third dataset identity for double-edit fixtures (the second spec edit while a
// swap is already pending).
const secondEditSourceDate = "260901"

// ownedDatasetWithSourceDate mints an owned, still-building dataset under the
// deterministic name a different sourceDate produces — a superseded or abandoned
// generation fixture.
func ownedDatasetWithSourceDate(dep *osrmv1alpha1.OSRMDeployment,
	sourceDate string) *osrmv1alpha1.OSRMDataset {
	edited := dep.DeepCopy()
	edited.Spec.Dataset.SourceDate = sourceDate
	return ownedDataset(edited)
}

// Gate closed: the uncached Deployment is mid-rollout (a surge pod still draining:
// Replicas > desired), so the orphan is retained and the pass polls with
// gcRequeueAfter; once the rollout converges the next pass deletes it.
func TestDeployGCWaitsForRolloutBeforeDeleting(t *testing.T) {
	ctx := context.Background()
	dep, oldDS, targetDS, live := postSwapFixture()
	live.Status = appsv1.DeploymentStatus{
		ObservedGeneration: 999,
		Replicas:           2,
		UpdatedReplicas:    1,
		AvailableReplicas:  1,
	}

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), oldDS, targetDS, live).
		Build()
	r := newDeployReconciler(c, s, rec)

	result, err := reconcileDeploy(t, r, dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != gcRequeueAfter {
		t.Errorf("RequeueAfter = %v, want %v while orphans wait on the rollout",
			result.RequeueAfter, gcRequeueAfter)
	}
	assertDatasetExists(t, c, oldDS)

	// The rollout converges: the retry pass releases the orphan.
	deploy := &appsv1.Deployment{}
	if err := c.Get(ctx, types.NamespacedName{Name: serving.GetServingName(dep), Namespace: dep.Namespace},
		deploy); err != nil {
		t.Fatalf("get serving Deployment: %v", err)
	}
	deploy.Status = rolledOutStatus()
	if err := c.Status().Update(ctx, deploy); err != nil {
		t.Fatalf("update serving Deployment status: %v", err)
	}

	result, err = reconcileDeploy(t, r, dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != (ctrl.Result{}) {
		t.Errorf("result = %+v, want no requeue once the orphan is collected", result)
	}
	assertDatasetGone(t, c, oldDS)
	assertDatasetExists(t, c, targetDS)
}

// Abandoned target: serving A stable and complete, the current target C is
// building, and a mid-build B from an intermediate edit sits outside the keep-set —
// B is deleted (its compile Job and VolumeSnapshot cascade, ADR-0009), A and C are kept.
func TestDeployGCDeletesAbandonedMidBuildTarget(t *testing.T) {
	dep := unitOSRMDeployment()
	servedDS := builtDataset(dep)
	live := liveServingDeployment(dep, servedDS, 1, rolledOutStatus())
	markServed(dep, servedDS)
	abandoned := ownedDatasetWithSourceDate(dep, "260720")
	retargetDatasetSpec(dep)
	target := ownedDataset(dep) // still building
	dep.Status.TargetDataset = target.Name

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, abandoned, target, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDatasetGone(t, c, abandoned)
	assertDatasetExists(t, c, servedDS)
	assertDatasetExists(t, c, target)
	assertDeployReadyTrue(t, c, dep)
}

// Double-edit: the rollout toward B is still in flight when the spec moves on to C —
// B stays in the keep-set (template + prior-target inputs) and the closed gate
// deletes nothing.
func TestDeployGCDoubleEditRetainsInFlightTarget(t *testing.T) {
	ctx := context.Background()
	dep := unitOSRMDeployment()
	servedDS := builtDataset(dep)
	markServed(dep, servedDS)
	retargetDatasetSpec(dep)
	inFlight := builtDataset(dep)
	// Template already repointed to the in-flight dataset, no replica updated yet.
	live := liveServingDeployment(dep, inFlight, 1, appsv1.DeploymentStatus{
		ObservedGeneration: 999,
		Replicas:           1,
		UpdatedReplicas:    0,
		AvailableReplicas:  1,
	})
	dep.Status.TargetDataset = inFlight.Name
	dep.Spec.Dataset.SourceDate = secondEditSourceDate // the second edit → a third identity

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, inFlight, live).
		Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != (ctrl.Result{}) {
		t.Errorf("result = %+v, want no requeue (no orphans; watches drive progress)", result)
	}

	assertDatasetExists(t, c, servedDS)
	assertDatasetExists(t, c, inFlight)
	target := &osrmv1alpha1.OSRMDataset{}
	if err := c.Get(ctx, types.NamespacedName{
		Name: dataset.GetTargetDatasetName(dep), Namespace: dep.Namespace}, target); err != nil {
		t.Errorf("the new target dataset should have been created: %v", err)
	}
}

// Template window: the pod template was just repointed to the built target
// (UpdatedReplicas=0) — the gate is closed and both generations survive the pass.
func TestDeployGCTemplateWindowRetainsBothGenerations(t *testing.T) {
	dep := unitOSRMDeployment()
	servedDS := builtDataset(dep)
	markServed(dep, servedDS)
	retargetDatasetSpec(dep)
	targetDS := builtDataset(dep)
	live := liveServingDeployment(dep, targetDS, 1, appsv1.DeploymentStatus{
		ObservedGeneration: 999,
		Replicas:           1,
		UpdatedReplicas:    0,
		AvailableReplicas:  1,
	})
	dep.Status.TargetDataset = targetDS.Name

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, targetDS, live).
		Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != (ctrl.Result{}) {
		t.Errorf("result = %+v, want no requeue (no orphans; the rollout watch wakes us)", result)
	}
	assertDatasetExists(t, c, servedDS)
	assertDatasetExists(t, c, targetDS)
}

// Prior-target retention: the previous pass persisted status.targetDataset=B and the
// spec now names C — B is still in this pass's keep-set (read before the status
// rewrite), while a genuinely stray dataset is collected in the same pass.
func TestDeployGCRetainsPriorTargetAcrossPass(t *testing.T) {
	dep := unitOSRMDeployment()
	servedDS := builtDataset(dep)
	live := liveServingDeployment(dep, servedDS, 1, rolledOutStatus())
	markServed(dep, servedDS)
	retargetDatasetSpec(dep)
	priorTarget := ownedDataset(dep) // mid-build target of the first edit
	dep.Status.TargetDataset = priorTarget.Name
	stray := ownedDatasetWithSourceDate(dep, "250101")
	dep.Spec.Dataset.SourceDate = secondEditSourceDate // the second edit → target C

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, priorTarget, stray, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDatasetGone(t, c, stray)
	assertDatasetExists(t, c, priorTarget)
	assertDatasetExists(t, c, servedDS)
}

// Retention-biased fallback: the release gate's uncached read finds no serving
// Deployment — NotFound releases (no pods to protect) — but keep-set members like
// the recorded served dataset are still retained; only the stray is collected.
func TestDeployGCUncachedNotFoundReleasesButKeepsSet(t *testing.T) {
	dep := unitOSRMDeployment()
	servedDS := builtDataset(dep)
	markServed(dep, servedDS)
	retargetDatasetSpec(dep)
	target := ownedDataset(dep) // still building
	stray := ownedDatasetWithSourceDate(dep, "250101")

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, target, stray).
		Build()
	// The uncached reader answers NotFound for Deployments even though the pass's
	// apply recreates one through the cached client — the deleted-between-apply-and-
	// gate window.
	uncached := interceptor.NewClient(c, interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey,
			obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*appsv1.Deployment); ok {
				return apierrors.NewNotFound(appsv1.Resource("deployments"), key.Name)
			}
			return cl.Get(ctx, key, obj, opts...)
		},
	})

	if _, err := reconcileDeploy(t, newDeployReconcilerWithUncached(c, uncached, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDatasetGone(t, c, stray)
	assertDatasetExists(t, c, servedDS)
	assertDatasetExists(t, c, target)
}

// Ownership guard: a dataset carrying the deployment's labels but controlled by a
// foreign owner is never collected, even when a genuine orphan is.
func TestDeployGCNeverDeletesForeignLabeledDataset(t *testing.T) {
	dep, oldDS, targetDS, live := postSwapFixture()
	foreign := &osrmv1alpha1.OSRMDataset{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "foreign-labeled",
			Namespace: dep.Namespace,
			Labels:    osrmv1alpha1.DeploymentLabels(dep.Name),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: osrmv1alpha1.GroupVersion.String(),
				Kind:       "OSRMDeployment",
				Name:       "someone-else",
				UID:        "someone-else-uid",
				Controller: ptr.To(true),
			}},
		},
	}

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), oldDS, targetDS, foreign, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDatasetGone(t, c, oldDS)
	assertDatasetExists(t, c, foreign)
}

// Delete failure: the failed delete surfaces as a warning event plus an error-return
// backoff, and the Ready condition set earlier in the pass is left untouched.
func TestDeployGCDeleteFailureEmitsWarningAndKeepsReady(t *testing.T) {
	dep, oldDS, targetDS, live := postSwapFixture()

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), oldDS, targetDS, live).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object,
				opts ...client.DeleteOption) error {
				if _, ok := obj.(*osrmv1alpha1.OSRMDataset); ok {
					return apierrors.NewInternalError(errors.New("boom"))
				}
				return cl.Delete(ctx, obj, opts...)
			},
		}).
		Build()

	_, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err == nil {
		t.Fatal("expected the failed delete to surface as a reconcile error")
	}
	if e := drainEvent(rec); !strings.Contains(e, string(EventDatasetDeleteFailed)) {
		t.Errorf("event %q should mention %q", e, EventDatasetDeleteFailed)
	}
	assertDeployReadyTrue(t, c, dep)
	assertDatasetExists(t, c, oldDS)
}

// Serving-side conflict: ownership of the serving resources is unclear, so garbage
// collection does not run — no dataset is deleted, however stray.
func TestDeployGCSkippedOnServingConflict(t *testing.T) {
	dep := unitOSRMDeployment()
	servedDS := builtDataset(dep)
	markServed(dep, servedDS)
	stray := ownedDatasetWithSourceDate(dep, "250101")
	foreign := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: serving.GetServingName(dep), Namespace: dep.Namespace},
	}

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, stray, foreign).
		Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != terminalRequeueAfter {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, terminalRequeueAfter)
	}
	assertDeployReadyFalse(t, c, dep, DeployReasonDeploymentConflict)
	assertDatasetExists(t, c, stray)
	assertDatasetExists(t, c, servedDS)
}

// Mid-swap target-name conflict: a foreign same-named dataset blocks the swap but
// never serving — the conflict lands on DatasetUpToDate while Ready stays True.
func TestDeployMidSwapTargetConflictKeepsServing(t *testing.T) {
	dep, servedDS, live := swapFixture()
	foreignTarget := ownedDataset(dep)
	foreignTarget.OwnerReferences = nil

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, foreignTarget, live).
		Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != terminalRequeueAfter {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, terminalRequeueAfter)
	}

	assertDeployReadyTrue(t, c, dep)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, DeployReasonDatasetConflict)
	if e := drainEvent(rec); !strings.Contains(e, string(EventDatasetConflict)) {
		t.Errorf("event %q should mention %q", e, EventDatasetConflict)
	}
}

// stalledStatus is a serving Deployment the Deployment controller has given up on:
// the timed-out Progressing condition, the current template observed, and one pod
// object for it. AvailableReplicas stays 1 so the old ReplicaSet is still serving —
// which is why Ready must stay True through a stalled swap.
func stalledStatus(updatedReplicas int32) appsv1.DeploymentStatus {
	return appsv1.DeploymentStatus{
		ObservedGeneration: 999,
		Replicas:           2,
		UpdatedReplicas:    updatedReplicas,
		AvailableReplicas:  1,
		Conditions: []appsv1.DeploymentCondition{{
			Type:    appsv1.DeploymentProgressing,
			Status:  corev1.ConditionFalse,
			Reason:  "ProgressDeadlineExceeded",
			Message: `ReplicaSet "osrmdeployment-sample-7d4f9c" has timed out progressing.`,
		}},
	}
}

// markSwapFailed seeds the persisted state a previous pass's revert leaves behind:
// the SwapFailed reason plus the target it was recorded against. Together they are
// the retry suppression — there is no status field.
// markSwapFailed seeds the persisted state a previous pass's revert leaves behind: the
// SwapFailed reason, the target it was recorded against, and the spec generation it was
// recorded at. Together they are the retry suppression -- there is no status field.
// verdictGeneration is the spec generation a seeded SwapFailed verdict was recorded
// at. A test re-arms the swap by moving dep.Generation past it.
const verdictGeneration int64 = 7

func markSwapFailed(dep *osrmv1alpha1.OSRMDeployment, targetName string) {
	dep.Generation = verdictGeneration
	dep.Status.TargetDataset = targetName
	meta.SetStatusCondition(&dep.Status.Conditions, metav1.Condition{
		Type:               string(ConditionDatasetUpToDate),
		Status:             metav1.ConditionFalse,
		Reason:             string(DeployReasonSwapFailed),
		ObservedGeneration: verdictGeneration,
		Message:            "Swap to the target dataset was given up on; serving the previous dataset",
	})
}

// The target is built and its rollout has timed out — the pod template goes
// back to the served dataset, Ready stays True, and the failure lands on
// DatasetUpToDate with a warning event and a terminal poll.
func TestDeploySwapStallRevertsToServedDataset(t *testing.T) {
	dep, servedDS, _ := swapFixture()
	targetDS := builtDataset(dep)
	// The rollout is toward the target, and it has timed out.
	live := liveServingDeployment(dep, targetDS, 2, stalledStatus(1))

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, targetDS, live).
		Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != terminalRequeueAfter {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, terminalRequeueAfter)
	}

	if ref := servingSnapshotRef(t, c, dep); ref != snapshot.GetSnapshotName(servedDS.Name) {
		t.Errorf("apply payload snapshot = %q, want the served dataset's %q (the revert)",
			ref, snapshot.GetSnapshotName(servedDS.Name))
	}
	assertDeployReadyTrue(t, c, dep)
	cond := assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, DeployReasonSwapFailed)
	for _, want := range []string{targetDS.Name, servedDS.Name, "ProgressDeadlineExceeded",
		"any edit retries this dataset with no rebuild"} {
		if !strings.Contains(cond.Message, want) {
			t.Errorf("SwapFailed message %q does not mention %q", cond.Message, want)
		}
	}
	if e := drainEvent(rec); !strings.Contains(e, string(EventSwapReverted)) {
		t.Errorf("expected a %s warning event, got %q", EventSwapReverted, e)
	}
}

// Once reverted, the swap is not retried — and the one-time revert is not
// re-announced as an event on every later pass.
func TestDeploySwapFailedSuppressesRetry(t *testing.T) {
	dep, servedDS, _ := swapFixture()
	targetDS := builtDataset(dep)
	markSwapFailed(dep, targetDS.Name)
	// The revert already landed: the template is back on the served dataset and the
	// Deployment is no longer stalled.
	live := liveServingDeployment(dep, servedDS, 1, rolledOutStatus())

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, targetDS, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if ref := servingSnapshotRef(t, c, dep); ref != snapshot.GetSnapshotName(servedDS.Name) {
		t.Errorf("apply payload snapshot = %q, want the served dataset's %q (no retry)",
			ref, snapshot.GetSnapshotName(servedDS.Name))
	}
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, DeployReasonSwapFailed)
	if e := drainEvent(rec); e != "" {
		t.Errorf("expected no event while merely suppressed, got %q", e)
	}
}

// An unbuilt target writes its own reason through the single writer, which is what
// releases the suppression — there is no separate reset step to forget.
func TestDeploySwapFailedReleasedByUnbuiltTarget(t *testing.T) {
	dep, servedDS, _ := swapFixture()
	targetName := dataset.GetTargetDatasetName(dep)
	markSwapFailed(dep, targetName)
	live := liveServingDeployment(dep, servedDS, 1, rolledOutStatus())

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	// No target dataset object: the pass recreates it unbuilt, exactly as a
	// delete-and-recreate recovery does.
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, DeployReasonBuildingDataset)
	if ref := servingSnapshotRef(t, c, dep); ref != snapshot.GetSnapshotName(servedDS.Name) {
		t.Errorf("apply payload snapshot = %q, want the served dataset's %q", ref,
			snapshot.GetSnapshotName(servedDS.Name))
	}
}

// A timeout left over from the previous attempt must not condemn a re-armed
// target — the template still references the served dataset, so no rollout toward
// the target has even started.
func TestDeployStallIgnoredWhenTemplateStillOnServedDataset(t *testing.T) {
	dep, servedDS, _ := swapFixture()
	targetDS := builtDataset(dep)
	live := liveServingDeployment(dep, servedDS, 2, stalledStatus(1))

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, targetDS, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if ref := servingSnapshotRef(t, c, dep); ref != snapshot.GetSnapshotName(targetDS.Name) {
		t.Errorf("apply payload snapshot = %q, want the target's %q (the swap should proceed)",
			ref, snapshot.GetSnapshotName(targetDS.Name))
	}
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, DeployReasonRollingOut)
}

// The zero-updated-replicas window is exactly where a latched timeout from an
// unrelated event survives a template repoint, so the verdict must not fire there.
func TestDeployStallIgnoredWithoutAnUpdatedReplica(t *testing.T) {
	dep, servedDS, _ := swapFixture()
	targetDS := builtDataset(dep)
	live := liveServingDeployment(dep, targetDS, 2, stalledStatus(0))

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, targetDS, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if ref := servingSnapshotRef(t, c, dep); ref != snapshot.GetSnapshotName(targetDS.Name) {
		t.Errorf("apply payload snapshot = %q, want the target's %q (no verdict yet)",
			ref, snapshot.GetSnapshotName(targetDS.Name))
	}
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, DeployReasonRollingOut)
}

// The pass right after a revert reads the CR through the API reader, because the
// revert's Deployment apply precedes the deferred status patch: a cached read would
// still show RollingOut, miss the suppression, and repoint straight back at the
// dataset that just failed.
func TestDeploySwapSuppressionReadsThroughAPIReader(t *testing.T) {
	dep, servedDS, _ := swapFixture()
	targetDS := builtDataset(dep)
	live := liveServingDeployment(dep, servedDS, 1, rolledOutStatus())

	s := deployUnitScheme(t)
	// The cached view lags: no SwapFailed yet.
	cached := deployFakeClientBuilder(s).
		WithObjects(dep.DeepCopy(), wffcStorageClass(), defaultSnapshotClass(), servedDS, targetDS, live).
		Build()
	// The API server already has the revert's status patch.
	fresh := dep.DeepCopy()
	markSwapFailed(fresh, targetDS.Name)
	uncached := deployFakeClientBuilder(s).WithObjects(fresh).Build()

	rec := events.NewFakeRecorder(10)
	r := newDeployReconcilerWithUncached(cached, uncached, s, rec)
	if _, err := reconcileDeploy(t, r, dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if ref := servingSnapshotRef(t, cached, dep); ref != snapshot.GetSnapshotName(servedDS.Name) {
		t.Errorf("apply payload snapshot = %q, want the served dataset's %q — the stale cached "+
			"reason must not resurrect the failed swap", ref, snapshot.GetSnapshotName(servedDS.Name))
	}
}

// Nothing is served yet, so there is nothing to revert to. The first rollout
// keeps the Deploying reason, but relays why it is not progressing.
func TestDeployInitialRolloutStallRelaysProgressReason(t *testing.T) {
	dep := unitOSRMDeployment()
	targetDS := builtDataset(dep)
	live := liveServingDeployment(dep, targetDS, 2, stalledStatus(1))
	live.Status.AvailableReplicas = 1

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), targetDS, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	got := getDeploy(t, c, dep)
	cond := meta.FindStatusCondition(got.Status.Conditions, string(ConditionReady))
	if cond == nil {
		t.Fatal("expected a Ready condition")
	}
	if cond.Reason != string(DeployReasonDeploying) {
		t.Errorf("Ready reason = %q, want %q (no new reason for the first rollout)",
			cond.Reason, DeployReasonDeploying)
	}
	if !strings.Contains(cond.Message, "ProgressDeadlineExceeded") {
		t.Errorf("Deploying message %q should relay the Deployment's Progressing reason", cond.Message)
	}
}

// A serving Deployment deleted while a built target is pending must not panic: the
// template check dereferences the live Deployment, and resolution falls back to the
// recorded served dataset, so the pass reaches that check with nothing to read.
func TestDeploySwapWithoutLiveDeploymentRecreatesIt(t *testing.T) {
	dep, servedDS, _ := swapFixture()
	targetDS := builtDataset(dep)

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	// No live serving Deployment seeded — it was deleted out from under the operator.
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, targetDS).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// No rollout is under way, so the swap proceeds normally.
	if ref := servingSnapshotRef(t, c, dep); ref != snapshot.GetSnapshotName(targetDS.Name) {
		t.Errorf("apply payload snapshot = %q, want the target's %q", ref,
			snapshot.GetSnapshotName(targetDS.Name))
	}
}

// While suppressed, the reported cause must stay the timeout that actually ended the
// swap. The reverted rollout succeeds, so the Deployment's live Progressing condition
// goes on to describe that success — recomputing from it would name the recovery as
// the reason the swap was abandoned.
func TestDeploySuppressedSwapKeepsTheOriginalCause(t *testing.T) {
	dep, servedDS, _ := swapFixture()
	targetDS := builtDataset(dep)
	markSwapFailed(dep, targetDS.Name)
	const persisted = "Swap to dataset \"target\" was given up on (ProgressDeadlineExceeded: timed out)"
	meta.SetStatusCondition(&dep.Status.Conditions, metav1.Condition{
		Type:               string(ConditionDatasetUpToDate),
		Status:             metav1.ConditionFalse,
		Reason:             string(DeployReasonSwapFailed),
		ObservedGeneration: verdictGeneration,
		Message:            persisted,
	})
	// The revert rolled out successfully, so Progressing now reports that success.
	live := liveServingDeployment(dep, servedDS, 1, rolledOutStatus())
	live.Status.Conditions = []appsv1.DeploymentCondition{{
		Type:    appsv1.DeploymentProgressing,
		Status:  corev1.ConditionTrue,
		Reason:  "NewReplicaSetAvailable",
		Message: `ReplicaSet "osrmdeployment-sample-abc" has successfully progressed.`,
	}}

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, targetDS, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	cond := assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, DeployReasonSwapFailed)
	if cond.Message != persisted {
		t.Errorf("SwapFailed message = %q, want the persisted verdict %q", cond.Message, persisted)
	}
	if strings.Contains(cond.Message, "successfully progressed") {
		t.Error("the suppressed message names the successful revert as the failure cause")
	}
}

// A stall the user can fix without touching dataset identity -- an unschedulable pod
// from a scheduling constraint that matches no node, say -- is repaired by a
// serving-side spec edit. That edit must re-arm the swap against the dataset already
// built, rather than leaving the deployment on the old one until someone pays a
// recompile.
func TestDeploySpecEditReArmsARevertedSwap(t *testing.T) {
	dep, servedDS, _ := swapFixture()
	targetDS := builtDataset(dep)
	// The verdict was recorded against an earlier spec; the user has since edited it.
	markSwapFailed(dep, targetDS.Name)
	dep.Generation = verdictGeneration + 1
	// Mid-rollout: the repoint has landed but no replica runs the new template yet, so
	// the pass reports RollingOut rather than flipping served.
	live := liveServingDeployment(dep, servedDS, 1, appsv1.DeploymentStatus{
		ObservedGeneration: 999, Replicas: 1, UpdatedReplicas: 0, AvailableReplicas: 1,
	})

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, targetDS, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if ref := servingSnapshotRef(t, c, dep); ref != snapshot.GetSnapshotName(targetDS.Name) {
		t.Errorf("apply payload snapshot = %q, want the target's %q -- a spec edit should "+
			"re-arm the swap", ref, snapshot.GetSnapshotName(targetDS.Name))
	}
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, DeployReasonRollingOut)
}

// A verdict about one target never suppresses a swap to a different one. The target's
// name is a pure function of the spec, so naming a different dataset means the spec
// moved -- and the recorded generation no longer matches.
func TestDeploySwapFailedDoesNotSuppressADifferentTarget(t *testing.T) {
	dep, servedDS, _ := swapFixture()
	targetDS := builtDataset(dep)
	markSwapFailed(dep, "osrmdeployment-sample-someotherdataset")
	dep.Generation = verdictGeneration + 1 // the spec moved on to this target
	live := liveServingDeployment(dep, servedDS, 1, appsv1.DeploymentStatus{
		ObservedGeneration: 999, Replicas: 1, UpdatedReplicas: 0, AvailableReplicas: 1,
	})

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, targetDS, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if ref := servingSnapshotRef(t, c, dep); ref != snapshot.GetSnapshotName(targetDS.Name) {
		t.Errorf("apply payload snapshot = %q, want the target's %q -- the verdict named a "+
			"different dataset", ref, snapshot.GetSnapshotName(targetDS.Name))
	}
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, DeployReasonRollingOut)
}
