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
	"regexp"
	"strings"
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/serving"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	appsv1 "k8s.io/api/apps/v1"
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
		Provisioner:       "test.csi.example.com",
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
		Driver:         "test.csi.example.com",
		DeletionPolicy: snapshotv1.VolumeSnapshotContentDelete,
	}
}

func newDeployReconciler(c client.Client, s *runtime.Scheme, rec events.EventRecorder) *OSRMDeploymentReconciler {
	return &OSRMDeploymentReconciler{
		Client:         c,
		Scheme:         s,
		ServingHandler: serving.New(c, s),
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
			Name:            GetTargetDatasetName(dep),
			Namespace:       dep.Namespace,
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
		Name: GetTargetDatasetName(dep), Namespace: dep.Namespace}, ds); !apierrors.IsNotFound(err) {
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
}

func TestDeployReconcileNoDefaultSnapshotClass(t *testing.T) {
	dep := unitOSRMDeployment()
	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	// StorageClass OK, but no VolumeSnapshotClass carries the default annotation.
	c := deployFakeClientBuilder(s).WithObjects(dep, wffcStorageClass()).Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != terminalRequeueAfter {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, terminalRequeueAfter)
	}
	assertDeployReadyFalse(t, c, dep, DeployReasonSnapshotClassNotFound)
}

func TestDeployReconcileNamedSnapshotClassNotFound(t *testing.T) {
	dep := unitOSRMDeployment()
	dep.Spec.Storage.SnapshotClassName = ptr.To("missing-class")

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	// A default class exists, but the explicitly named one does not — the named class wins.
	c := deployFakeClientBuilder(s).WithObjects(dep, wffcStorageClass(), defaultSnapshotClass()).Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != terminalRequeueAfter {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, terminalRequeueAfter)
	}
	assertDeployReadyFalse(t, c, dep, DeployReasonSnapshotClassNotFound)
}

func TestDeployReconcileSnapshotAPIMissing(t *testing.T) {
	dep := unitOSRMDeployment()
	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	noMatch := &meta.NoKindMatchError{GroupKind: schema.GroupKind{
		Group: "snapshot.storage.k8s.io", Kind: "VolumeSnapshotClass",
	}}
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass()).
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

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != terminalRequeueAfter {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, terminalRequeueAfter)
	}
	assertDeployReadyFalse(t, c, dep, DeployReasonSnapshotAPIMissing)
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

	name := GetTargetDatasetName(dep)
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
	if got := getDeploy(t, c, dep); got.Status.ServedDataset != "" {
		t.Errorf("status.servedDataset = %q, want empty until serving is Ready", got.Status.ServedDataset)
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
	if got.Status.ServedDataset != GetTargetDatasetName(dep) {
		t.Errorf("status.servedDataset = %q, want %q", got.Status.ServedDataset, GetTargetDatasetName(dep))
	}
	if got.Status.ServedSourceDate != dep.Spec.Dataset.SourceDate {
		t.Errorf("status.servedSourceDate = %q, want %q", got.Status.ServedSourceDate, dep.Spec.Dataset.SourceDate)
	}
	if got.Status.ServedBackendVersion != testBackendVersion {
		t.Errorf("status.servedBackendVersion = %q, want %q", got.Status.ServedBackendVersion, testBackendVersion)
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
	ds := ownedDataset(dep)
	meta.SetStatusCondition(&ds.Status.Conditions, metav1.Condition{
		Type: string(ConditionReady), Status: metav1.ConditionFalse,
		Reason: string(ReasonSourceNotFound), Message: "No source extract found",
	})
	meta.SetStatusCondition(&ds.Status.Conditions, metav1.Condition{
		Type: string(ConditionFinished), Status: metav1.ConditionTrue,
		Reason: string(ReasonSourceNotFound), Message: "No source extract found",
	})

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

func TestGetTargetDatasetName(t *testing.T) {
	dep := unitOSRMDeployment()

	name := GetTargetDatasetName(dep)
	if again := GetTargetDatasetName(dep); again != name {
		t.Errorf("name not deterministic: %q vs %q", name, again)
	}
	if !strings.HasPrefix(name, dep.Name+"-") {
		t.Errorf("name %q should be prefixed with the deployment name", name)
	}

	other := unitOSRMDeployment()
	other.Spec.Dataset.BackendVersion = "v6.1.0"
	if GetTargetDatasetName(other) == name {
		t.Error("a different backendVersion must hash to a different dataset name")
	}

	long := unitOSRMDeployment()
	long.Name = strings.Repeat("very-long-deployment-name-", 3)
	long.Spec.Dataset.Region = "north-america/us/california"
	got := GetTargetDatasetName(long)
	if len(got) > 53 {
		t.Errorf("name %q is %d chars, want <= 53", got, len(got))
	}
	if ok, _ := regexp.MatchString(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`, got); !ok {
		t.Errorf("name %q is not a valid DNS label", got)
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
