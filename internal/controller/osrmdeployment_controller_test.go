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
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	appsv1ac "k8s.io/client-go/applyconfigurations/apps/v1"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	policyv1ac "k8s.io/client-go/applyconfigurations/policy/v1"
	"k8s.io/client-go/tools/events"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	runtimeconfig "sigs.k8s.io/controller-runtime/pkg/config"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/dataset"
	"github.com/juliorenner/osrm-operator/internal/metrics"
	"github.com/juliorenner/osrm-operator/internal/serving"
	"github.com/juliorenner/osrm-operator/internal/snapshot"
	"github.com/juliorenner/osrm-operator/internal/upgrade"
)

// newEnvtestDeployReconciler builds the OSRMDeployment reconciler every envtest spec
// that runs a real pass uses. One construction, so the specs cannot drift apart on
// which handlers or clock a pass runs with.
func newEnvtestDeployReconciler() *OSRMDeploymentReconciler {
	return &OSRMDeploymentReconciler{
		Client: k8sClient,
		// envtest has no informer cache in play.
		APIReader:      k8sClient,
		DatasetHandler: dataset.New(k8sClient, k8sClient.Scheme()),
		ServingHandler: serving.New(k8sClient, k8sClient, clocktesting.NewFakeClock(trackingNow)),
		UpgradeHandler: upgrade.New(&stubResolver{err: errUpstreamDown},
			clocktesting.NewFakeClock(trackingNow)),
		Recorder: events.NewFakeRecorder(10),
		Metrics:  metrics.New(prometheus.NewRegistry()),
		Clock:    clocktesting.NewFakeClock(trackingNow),
	}
}

var _ = Describe("OSRMDeployment Controller", func() {
	Context("When reconciling a resource", func() {
		const resourceName = "test-resource"

		ctx := context.Background()

		typeNamespacedName := types.NamespacedName{
			Name:      resourceName,
			Namespace: resourceNamespace,
		}
		osrmdeployment := &osrmv1alpha1.OSRMDeployment{}

		BeforeEach(func() {
			By("creating the custom resource for the Kind OSRMDeployment")
			err := k8sClient.Get(ctx, typeNamespacedName, osrmdeployment)
			if err != nil && apierrors.IsNotFound(err) {
				resource := &osrmv1alpha1.OSRMDeployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      resourceName,
						Namespace: resourceNamespace,
					},
					Spec: osrmv1alpha1.OSRMDeploymentSpec{
						Dataset: osrmv1alpha1.DatasetSpec{
							Region:         testRegionMonaco,
							Profile:        testProfileCar,
							BackendVersion: "v6.0.0",
							SourceDate:     "260724",
						},
						Storage: osrmv1alpha1.StorageSpec{
							StorageClassName: testStorageClassName,
							Size:             resource.MustParse("2Gi"),
						},
					},
				}
				Expect(k8sClient.Create(ctx, resource)).To(Succeed())
			}
		})

		AfterEach(func() {
			// TODO(user): Cleanup logic after each test, like removing the resource instance.
			resource := &osrmv1alpha1.OSRMDeployment{}
			err := k8sClient.Get(ctx, typeNamespacedName, resource)
			Expect(err).NotTo(HaveOccurred())

			By("Cleanup the specific resource instance OSRMDeployment")
			Expect(k8sClient.Delete(ctx, resource)).To(Succeed())
		})
		It("should successfully reconcile the resource", func() {
			By("Reconciling the created resource")
			controllerReconciler := newEnvtestDeployReconciler()

			result, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: typeNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())

			// envtest has no StorageClass, so the storage-prerequisite gate (KTD5)
			// reports StorageClassNotFound and polls with blockedPollInterval.
			Expect(result.RequeueAfter).To(Equal(blockedPollInterval))
			Expect(k8sClient.Get(ctx, typeNamespacedName, osrmdeployment)).To(Succeed())
			cond := meta.FindStatusCondition(osrmdeployment.Status.Conditions, string(osrmv1alpha1.DeployConditionReady))
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal(string(osrmv1alpha1.DeployReasonStorageClassNotFound)))
		})
	})
})

const testBackendVersion = "v6.0.0"

func deployUnitScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		osrmv1alpha1.AddToScheme, corev1.AddToScheme, appsv1.AddToScheme,
		autoscalingv2.AddToScheme, policyv1.AddToScheme, storagev1.AddToScheme,
		snapshotv1.AddToScheme,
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
	// The fake client serves as both the cached client and the API reader.
	return newDeployReconcilerWithUncached(c, c, s, rec)
}

// newDeployReconcilerWithUncached wires a distinct APIReader, letting tests diverge
// the reconcile's fresh view of the CR from the cache's.
func newDeployReconcilerWithUncached(c client.Client, uncached client.Reader,
	s *runtime.Scheme, rec events.EventRecorder) *OSRMDeploymentReconciler {
	// One clock for the serving handler and the controller, so a test that steps it
	// moves a failed swap's retry plan and the history stamps together.
	clk := clocktesting.NewFakeClock(trackingNow)
	return &OSRMDeploymentReconciler{
		Client:         c,
		APIReader:      uncached,
		DatasetHandler: dataset.New(c, s),
		ServingHandler: serving.New(c, uncached, clk),
		// Pinned fixtures never reach upstream; a tracking test swaps this for a
		// stub with a date.
		UpgradeHandler: upgrade.New(&stubResolver{err: errUpstreamDown}, clocktesting.NewFakeClock(trackingNow)),
		Recorder:       rec,
		Metrics:        metrics.New(prometheus.NewRegistry()),
		Clock:          clk,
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
	cond := meta.FindStatusCondition(got.Status.Conditions, string(osrmv1alpha1.DeployConditionReady))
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
	wantReason osrmv1alpha1.OSRMDeploymentConditionReason) {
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
			Algorithm:      dep.Spec.Dataset.Algorithm,
			Storage:        dep.Spec.Storage,
		},
	}
}

// builtDataset is an ownedDataset that finished building successfully
// (Ready=True + Finished=True).
func builtDataset(dep *osrmv1alpha1.OSRMDeployment) *osrmv1alpha1.OSRMDataset {
	ds := ownedDataset(dep)
	for _, condType := range []osrmv1alpha1.OSRMDatasetConditionName{osrmv1alpha1.ConditionReady, osrmv1alpha1.ConditionFinished} {
		meta.SetStatusCondition(&ds.Status.Conditions, metav1.Condition{
			Type: string(condType), Status: metav1.ConditionTrue,
			Reason: string(osrmv1alpha1.ReasonSucceeded), Message: "Dataset built",
		})
	}
	return ds
}

// failedDataset is an ownedDataset that failed terminally: it Finished without
// becoming Ready because the pinned date has no extract upstream (SourceNotFound).
func failedDataset(dep *osrmv1alpha1.OSRMDeployment) *osrmv1alpha1.OSRMDataset {
	ds := ownedDataset(dep)
	meta.SetStatusCondition(&ds.Status.Conditions, metav1.Condition{
		Type: string(osrmv1alpha1.ConditionReady), Status: metav1.ConditionFalse,
		Reason: string(osrmv1alpha1.ReasonSourceNotFound), Message: "No source extract found",
	})
	meta.SetStatusCondition(&ds.Status.Conditions, metav1.Condition{
		Type: string(osrmv1alpha1.ConditionFinished), Status: metav1.ConditionTrue,
		Reason: string(osrmv1alpha1.ReasonSourceNotFound), Message: "No source extract found",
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
	if result.RequeueAfter != blockedPollInterval {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, blockedPollInterval)
	}
	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonStorageClassNotFound)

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
	if result.RequeueAfter != blockedPollInterval {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, blockedPollInterval)
	}
	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonStorageClassMisconfigured)
	cond := deployReadyCondition(t, c, dep)
	if !strings.Contains(cond.Message, "volumeBindingMode") {
		t.Errorf("message %q should name the misconfigured field volumeBindingMode", cond.Message)
	}
	// The blocked swap is also surfaced as dataset currency: the target cannot be
	// built until the class is corrected.
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonStorageClassMisconfigured)
}

func TestDeployReconcileRelaysDatasetGateReason(t *testing.T) {
	dep := unitOSRMDeployment()
	// The owned dataset is blocked on a build prerequisite it now validates itself
	// (the deployment no longer checks snapshot classes). The deployment must relay
	// the dataset's reason through its DatasetNotReady message (R6) so
	// `kubectl get osrmdeployments` stays diagnosable.
	ds := ownedDataset(dep)
	meta.SetStatusCondition(&ds.Status.Conditions, metav1.Condition{
		Type: string(osrmv1alpha1.ConditionReady), Status: metav1.ConditionFalse,
		Reason:  string(osrmv1alpha1.ReasonSnapshotClassNotFound),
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
	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDatasetNotReady)
	cond := deployReadyCondition(t, c, dep)
	if !strings.Contains(cond.Message, string(osrmv1alpha1.ReasonSnapshotClassNotFound)) {
		t.Errorf("message %q should relay the dataset's reason %q", cond.Message, osrmv1alpha1.ReasonSnapshotClassNotFound)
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
	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDatasetNotReady)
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
	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDatasetNotReady)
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
	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDeploying)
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
	if cond.Reason != string(osrmv1alpha1.DeployReasonReady) {
		t.Errorf("Ready reason = %q, want %q", cond.Reason, osrmv1alpha1.DeployReasonReady)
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
	if result.RequeueAfter != blockedPollInterval {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, blockedPollInterval)
	}
	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDatasetConflict)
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
	if result.RequeueAfter != blockedPollInterval {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, blockedPollInterval)
	}
	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDatasetFailed)
	cond := deployReadyCondition(t, c, dep)
	if !strings.Contains(cond.Message, string(osrmv1alpha1.ReasonSourceNotFound)) {
		t.Errorf("message %q should carry the dataset's own reason %q", cond.Message, osrmv1alpha1.ReasonSourceNotFound)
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
	if result.RequeueAfter != blockedPollInterval {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, blockedPollInterval)
	}
	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDeploymentConflict)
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
	dep.Status.Served.Algorithm = ds.Spec.AlgorithmOrDefault()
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

// repointPendingStatus is rolledOutStatus just before a repoint: no replica runs the
// new template yet.
func repointPendingStatus() appsv1.DeploymentStatus {
	status := rolledOutStatus()
	status.UpdatedReplicas = 0
	return status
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

// abandonedSwapFixture is a swap given up on: B is served, the spec moved to C, C was
// built, then the spec went back to B. The target is the served dataset again while
// C still exists.
func abandonedSwapFixture() (dep *osrmv1alpha1.OSRMDeployment, servedDS, abandonedDS *osrmv1alpha1.OSRMDataset) {
	dep = unitOSRMDeployment()
	servedDS = builtDataset(dep)
	markServed(dep, servedDS)
	servedSpec := *dep.Spec.Dataset.DeepCopy()
	retargetDatasetSpec(dep)
	abandonedDS = builtDataset(dep)
	dep.Spec.Dataset = servedSpec
	return dep, servedDS, abandonedDS
}

func assertDeployReadyTrue(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment) *metav1.Condition {
	t.Helper()
	cond := deployReadyCondition(t, c, dep)
	if cond.Status != metav1.ConditionTrue {
		t.Errorf("Ready = %q (%s: %s), want True", cond.Status, cond.Reason, cond.Message)
	}
	if cond.Reason != string(osrmv1alpha1.DeployReasonReady) {
		t.Errorf("Ready reason = %q, want %q", cond.Reason, osrmv1alpha1.DeployReasonReady)
	}
	return cond
}

func assertDatasetUpToDate(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment,
	wantStatus metav1.ConditionStatus, wantReason osrmv1alpha1.OSRMDeploymentConditionReason) *metav1.Condition {
	t.Helper()
	got := getDeploy(t, c, dep)
	cond := meta.FindStatusCondition(got.Status.Conditions, string(osrmv1alpha1.DeployConditionDatasetUpToDate))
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
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonBuildingDataset)

	got := getDeploy(t, c, dep)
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
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonRollingOut)
	if got := getDeploy(t, c, dep); got.Status.Served.Dataset != servedDS.Name {
		t.Errorf("status.servedDataset = %q, want still %q while the rollout runs",
			got.Status.Served.Dataset, servedDS.Name)
	}
}

// Completion: the rollout onto the target converged — the served triple flips
// atomically and DatasetUpToDate turns True.
func TestDeploySwapCompletionFlipsServed(t *testing.T) {
	dep, servedDS, _ := swapFixture()
	targetDS := builtDataset(dep)
	live := liveServingDeployment(dep, targetDS, 1, rolledOutStatus())

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, targetDS, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDeployReadyTrue(t, c, dep)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
	got := getDeploy(t, c, dep)
	if got.Status.Served.Dataset != targetDS.Name ||
		got.Status.Served.SourceDate != editedSourceDate ||
		got.Status.Served.BackendVersion != editedBackendVersion {
		t.Errorf("served* = %q/%q/%q, want the completed target %q/%q/%q",
			got.Status.Served.Dataset, got.Status.Served.SourceDate, got.Status.Served.BackendVersion,
			targetDS.Name, editedSourceDate, editedBackendVersion)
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
	if result.RequeueAfter != blockedPollInterval {
		t.Errorf("RequeueAfter = %v, want %v (no watch fires when a human fixes the source)",
			result.RequeueAfter, blockedPollInterval)
	}

	assertDeployReadyTrue(t, c, dep)
	cond := assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonTargetDatasetFailed)
	if !strings.Contains(cond.Message, string(osrmv1alpha1.ReasonSourceNotFound)) ||
		!strings.Contains(cond.Message, targetDS.Name) {
		t.Errorf("message %q should relay the target's name and its own reason %q",
			cond.Message, osrmv1alpha1.ReasonSourceNotFound)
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
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonBuildingDataset)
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

	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonUnavailable)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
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
	assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
}

// quotaReplicaFailure is the ReplicaFailure condition the Deployment controller copies
// from a ReplicaSet whose pod creation a ResourceQuota refused.
func quotaReplicaFailure() appsv1.DeploymentCondition {
	return appsv1.DeploymentCondition{
		Type:    appsv1.DeploymentReplicaFailure,
		Status:  corev1.ConditionTrue,
		Reason:  "FailedCreate",
		Message: `pods "osrm-abc-" is forbidden: exceeded quota: serving`,
	}
}

// A swap whose new pods the cluster refuses to create is not stalled (no updated
// replica exists), so it stays RollingOut; the Deployment's ReplicaFailure is relayed
// so the reason shows on the OSRMDeployment. Ready keeps the old pods' verdict.
func TestDeploySwapRollingOutRelaysReplicaFailure(t *testing.T) {
	dep, servedDS, live := swapFixture()
	targetDS := builtDataset(dep)
	live.Status = appsv1.DeploymentStatus{
		ObservedGeneration: 999,
		Replicas:           1,
		UpdatedReplicas:    0,
		AvailableReplicas:  1,
		Conditions:         []appsv1.DeploymentCondition{quotaReplicaFailure()},
	}

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, targetDS, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	cond := assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonRollingOut)
	want := fmt.Sprintf(`Rolling out target dataset %q; the serving Deployment reports a replica failure `+
		`(FailedCreate: pods "osrm-abc-" is forbidden: exceeded quota: serving)`, targetDS.Name)
	if cond.Message != want {
		t.Errorf("DatasetUpToDate message = %q, want %q", cond.Message, want)
	}
	if ready := assertDeployReadyTrue(t, c, dep); ready.Message != fmt.Sprintf("Serving dataset %q", servedDS.Name) {
		t.Errorf("Ready message = %q, want the served dataset alone", ready.Message)
	}
	assertNoEvent(t, rec)
}

// Without a ReplicaFailure the RollingOut message is the plain one.
func TestDeploySwapRollingOutWithoutReplicaFailure(t *testing.T) {
	dep, servedDS, live := swapFixture()
	targetDS := builtDataset(dep)
	live.Status = appsv1.DeploymentStatus{
		ObservedGeneration: 999,
		Replicas:           1,
		UpdatedReplicas:    0,
		AvailableReplicas:  1,
	}

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, targetDS, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	cond := assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonRollingOut)
	if want := fmt.Sprintf("Rolling out target dataset %q", targetDS.Name); cond.Message != want {
		t.Errorf("DatasetUpToDate message = %q, want %q", cond.Message, want)
	}
}

// A steady-state scale-up the cluster refuses is the same block outside a swap: the
// Ready shortfall message relays the Deployment's ReplicaFailure.
func TestDeployMidLifePartialCapacityRelaysReplicaFailure(t *testing.T) {
	dep := unitOSRMDeployment()
	dep.Spec.Serving.Replicas = ptr.To(int32(3))
	ds := builtDataset(dep)
	markServed(dep, ds)
	live := liveServingDeployment(dep, ds, 3, appsv1.DeploymentStatus{
		ObservedGeneration: 999,
		Replicas:           1,
		UpdatedReplicas:    1,
		AvailableReplicas:  1,
		Conditions:         []appsv1.DeploymentCondition{quotaReplicaFailure()},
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
	want := fmt.Sprintf(`Serving dataset %q with 1/3 desired replicas available; the serving Deployment `+
		`reports a replica failure (FailedCreate: pods "osrm-abc-" is forbidden: exceeded quota: serving)`, ds.Name)
	if cond.Message != want {
		t.Errorf("Ready message = %q, want %q", cond.Message, want)
	}
	assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
}

// A first deploy whose pods the cluster refuses relays the ReplicaFailure on Ready
// too, so it reads the same as a refused scale-up.
func TestDeployFirstDeployRelaysReplicaFailure(t *testing.T) {
	dep := unitOSRMDeployment()
	ds := builtDataset(dep)
	live := liveServingDeployment(dep, ds, 1, appsv1.DeploymentStatus{
		ObservedGeneration: 999,
		Conditions:         []appsv1.DeploymentCondition{quotaReplicaFailure()},
	})

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDeploying)
	want := `Waiting for the serving Deployment to become available; the serving Deployment reports a ` +
		`replica failure (FailedCreate: pods "osrm-abc-" is forbidden: exceeded quota: serving)`
	if cond := deployReadyCondition(t, c, dep); cond.Message != want {
		t.Errorf("Ready message = %q, want %q", cond.Message, want)
	}
}

// With no serving replica left, Unavailable relays the same ReplicaFailure.
func TestDeployMidLifeUnavailableRelaysReplicaFailure(t *testing.T) {
	dep := unitOSRMDeployment()
	ds := builtDataset(dep)
	markServed(dep, ds)
	live := liveServingDeployment(dep, ds, 1, appsv1.DeploymentStatus{
		ObservedGeneration: 999,
		Conditions:         []appsv1.DeploymentCondition{quotaReplicaFailure()},
	})

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonUnavailable)
	want := `No serving replicas are available; the serving Deployment reports a replica failure ` +
		`(FailedCreate: pods "osrm-abc-" is forbidden: exceeded quota: serving)`
	if cond := deployReadyCondition(t, c, dep); cond.Message != want {
		t.Errorf("Ready message = %q, want %q", cond.Message, want)
	}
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
	if result.RequeueAfter != blockedPollInterval {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, blockedPollInterval)
	}
	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDeploymentConflict)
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
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonBuildingDataset)
	// The recreated Deployment has no available replicas yet: traffic is down, which
	// is exactly the serving-side Unavailable state.
	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonUnavailable)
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

	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDatasetNotReady)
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
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonBuildingDataset)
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

	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDeploying)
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
	if result.RequeueAfter != blockedPollInterval {
		t.Errorf("RequeueAfter = %v, want %v (no watch fires when the class reappears)",
			result.RequeueAfter, blockedPollInterval)
	}

	assertDeployReadyTrue(t, c, dep)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonStorageClassNotFound)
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
	if result.RequeueAfter != blockedPollInterval {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, blockedPollInterval)
	}
	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDeploymentConflict)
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
	if result.RequeueAfter != blockedPollInterval {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, blockedPollInterval)
	}

	assertDeployReadyTrue(t, c, dep)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonDatasetConflict)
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
			Reason:  progressDeadlineExceeded,
			Message: `ReplicaSet "osrmdeployment-sample-7d4f9c" has timed out progressing.`,
		}},
	}
}

// markSwapFailed seeds the persisted state a previous pass's revert leaves behind: the
// SwapFailed reason and status.datasetSwap.failedDataset naming the current target.
func markSwapFailed(dep *osrmv1alpha1.OSRMDeployment) {
	meta.SetStatusCondition(&dep.Status.Conditions, metav1.Condition{
		Type:               string(osrmv1alpha1.DeployConditionDatasetUpToDate),
		Status:             metav1.ConditionFalse,
		Reason:             string(osrmv1alpha1.DeployReasonSwapFailed),
		ObservedGeneration: dep.Generation,
		Message:            "Swap to the target dataset was given up on; serving the previous dataset",
	})
	dep.Status.DatasetSwap.FailedDataset = dataset.GetTargetDatasetName(dep)
}

// markSwapFailedFromAnOlderOperator seeds the SwapFailed an operator from before
// status.datasetSwap.failedDataset existed leaves behind: the reason, and no dataset named.
func markSwapFailedFromAnOlderOperator(dep *osrmv1alpha1.OSRMDeployment) {
	markSwapFailed(dep)
	dep.Status.DatasetSwap.FailedDataset = ""
}

// assertFailedSwapDataset checks which dataset status.datasetSwap.failedDataset names.
func assertFailedSwapDataset(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment, want string) {
	t.Helper()
	if got := getDeploy(t, c, dep).Status.DatasetSwap.FailedDataset; got != want {
		t.Errorf("status.datasetSwap.failedDataset = %q, want %q", got, want)
	}
}

// The target is built and its rollout has timed out — the pod template goes
// back to the served dataset, Ready stays True, and the failure lands on
// DatasetUpToDate with a warning event and a wake when the retry is due.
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
	// A pending retry needs no poll: the pass wakes when the retry is due.
	if want := osrmv1alpha1.DefaultSwapRetryInterval; result.RequeueAfter != want {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, want)
	}

	if ref := servingSnapshotRef(t, c, dep); ref != snapshot.GetSnapshotName(servedDS.Name) {
		t.Errorf("apply payload snapshot = %q, want the served dataset's %q (the revert)",
			ref, snapshot.GetSnapshotName(servedDS.Name))
	}
	assertDeployReadyTrue(t, c, dep)
	cond := assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonSwapRetryPending)
	for _, want := range []string{targetDS.Name, servedDS.Name, progressDeadlineExceeded,
		"Retry 1 of 3 at 2026-09-12T18:00:00Z"} {
		if !strings.Contains(cond.Message, want) {
			t.Errorf("SwapRetryPending message %q does not mention %q", cond.Message, want)
		}
	}
	assertRetryPlan(t, c, dep, osrmv1alpha1.DatasetSwapStatus{FailedDataset: targetDS.Name, Attempts: 1,
		LastFailureTime: metaTime(trackingNow), NextRetryTime: metaTime(trackingNow.Add(6 * time.Hour))})
	if e := drainEvent(rec); !strings.Contains(e, string(EventSwapReverted)) || !strings.Contains(e, "Retry 1 of 3") {
		t.Errorf("expected a %s warning event naming the retry, got %q", EventSwapReverted, e)
	}
}

// Once reverted, the swap is not retried — and the one-time revert is not
// re-announced as an event on every later pass.
func TestDeployFailedSwapIsNotRetried(t *testing.T) {
	dep, servedDS, _ := swapFixture()
	targetDS := builtDataset(dep)
	markSwapFailed(dep)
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
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonSwapFailed)
	if e := drainEvent(rec); e != "" {
		t.Errorf("expected no event for a failed swap already reported, got %q", e)
	}
}

// Deleting the failed dataset is the way to retry it: the pass recreates it unbuilt,
// its rebuild ends the failed swap, and once built it is swapped to like any new target.
func TestDeploySwapFailedReleasedByUnbuiltTarget(t *testing.T) {
	dep, servedDS, _ := swapFixture()
	markSwapFailed(dep)
	live := liveServingDeployment(dep, servedDS, 1, rolledOutStatus())
	// No target dataset object: the user deleted the failed one.
	c, s, rec := fakeClusterWith(t, dep, servedDS, live)
	r := newDeployReconciler(c, s, rec)

	mustReconcile(t, r, dep, "pass after the delete")
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonBuildingDataset)
	assertFailedSwapDataset(t, c, dep, "")
	assertTemplateRestoresFrom(t, c, dep, servedDS)

	rebuilt := ownedDataset(dep)
	markBuilt(t, c, dep, rebuilt)
	setServingStatus(t, c, dep, repointPendingStatus())
	mustReconcile(t, r, dep, "pass with the dataset rebuilt")
	assertTemplateRestoresFrom(t, c, dep, rebuilt)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonRollingOut)
}

// A timeout left over from the previous attempt must not condemn a retried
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
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonRollingOut)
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
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonRollingOut)
}

// The pass right after a revert reads the CR through the API reader, because the
// revert's Deployment apply precedes the deferred status patch: a cached read would
// still show RollingOut, miss the failed swap, and repoint straight back at the
// dataset that just failed.
func TestDeployFailedSwapReadsThroughAPIReader(t *testing.T) {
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
	markSwapFailed(fresh)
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
	cond := meta.FindStatusCondition(got.Status.Conditions, string(osrmv1alpha1.DeployConditionReady))
	if cond == nil {
		t.Fatal("expected a Ready condition")
	}
	if cond.Reason != string(osrmv1alpha1.DeployReasonDeploying) {
		t.Errorf("Ready reason = %q, want %q (no new reason for the first rollout)",
			cond.Reason, osrmv1alpha1.DeployReasonDeploying)
	}
	if !strings.Contains(cond.Message, progressDeadlineExceeded) {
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

// For a failed swap, the reported cause must stay the timeout that actually ended the
// swap. The reverted rollout succeeds, so the Deployment's live Progressing condition
// goes on to describe that success — recomputing from it would name the recovery as
// the reason the swap was abandoned.
func TestDeployFailedSwapKeepsTheOriginalCause(t *testing.T) {
	dep, servedDS, _ := swapFixture()
	targetDS := builtDataset(dep)
	markSwapFailed(dep)
	const persisted = "Swap to dataset \"target\" was given up on (ProgressDeadlineExceeded: timed out)"
	meta.SetStatusCondition(&dep.Status.Conditions, metav1.Condition{
		Type:               string(osrmv1alpha1.DeployConditionDatasetUpToDate),
		Status:             metav1.ConditionFalse,
		Reason:             string(osrmv1alpha1.DeployReasonSwapFailed),
		ObservedGeneration: dep.Generation,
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

	cond := assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonSwapFailed)
	if cond.Message != persisted {
		t.Errorf("SwapFailed message = %q, want the persisted message %q", cond.Message, persisted)
	}
	if strings.Contains(cond.Message, "successfully progressed") {
		t.Error("the failed swap's message names the successful revert as the failure cause")
	}
}

// A serving edit is not a retry: the failed swap is about the dataset, and the edit
// leaves the target where it was. The edit still reaches the pods serving the
// served dataset.
func TestDeployServingEditKeepsARevertedSwap(t *testing.T) {
	dep, servedDS, live := swapFixture()
	failedDS := builtDataset(dep)
	markSwapFailed(dep)
	c, s, rec := fakeClusterWith(t, dep, servedDS, failedDS, live)
	const editedPriorityClass = "serving-edit"

	editSpec(t, c, dep, func(got *osrmv1alpha1.OSRMDeployment) {
		got.Spec.Serving.PriorityClassName = editedPriorityClass
	})
	mustReconcile(t, newDeployReconciler(c, s, rec), dep, "pass after the serving edit")

	assertTemplateRestoresFrom(t, c, dep, servedDS)
	if got := servingDeploymentOf(t, c, dep).Spec.Template.Spec.PriorityClassName; got != editedPriorityClass {
		t.Errorf("serving pods priorityClassName = %q, want the edited one", got)
	}
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonSwapFailed)
	assertFailedSwapDataset(t, c, dep, failedDS.Name)
}

// A failed swap to one dataset never blocks a swap to another. Moving the target
// to a dataset that is already built swaps to it at once, and the failed swap is
// forgotten.
func TestDeployFailedSwapDoesNotBlockADifferentTarget(t *testing.T) {
	dep, servedDS, live := swapFixture()
	failedDS := builtDataset(dep)
	markSwapFailed(dep)
	otherDS := builtDatasetForDate(dep, newestDate)
	live.Status = repointPendingStatus()
	c, s, rec := fakeClusterWith(t, dep, servedDS, failedDS, otherDS, live)

	editSpec(t, c, dep, func(got *osrmv1alpha1.OSRMDeployment) { got.Spec.Dataset.SourceDate = newestDate })
	mustReconcile(t, newDeployReconciler(c, s, rec), dep, "pass after the edit")

	assertTemplateRestoresFrom(t, c, dep, otherDS)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonRollingOut)
	assertFailedSwapDataset(t, c, dep, "")
}

// Rule 2 holds everything back while a swap is pending: the served dataset must
// survive until DatasetUpToDate says the rollout landed, because until then pods are
// still restoring from it.
func TestDeployGCRetainsServedWhileSwapPending(t *testing.T) {
	dep, servedDS, live := swapFixture()
	targetDS := ownedDataset(dep) // built? no -- still compiling

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, targetDS, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonBuildingDataset)
	assertDatasetExists(t, c, servedDS)
	assertDatasetExists(t, c, targetDS)
}

// Rule 1 does not wait for DatasetUpToDate. A build the spec has moved on from is
// burning compute for a dataset nobody will serve, and it has never had pods, so it
// is cancelled on the pass where the target moved rather than at the end of the swap.
func TestDeployGCCancelsAbandonedBuildWhileSwapPending(t *testing.T) {
	dep, servedDS, live := swapFixture()
	abandoned := ownedDatasetWithSourceDate(dep, secondEditSourceDate) // still compiling
	targetDS := ownedDataset(dep)                                      // the current target, also compiling

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, abandoned, targetDS, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Cancelled even though the deployment is mid-swap and not up to date.
	assertDatasetGone(t, c, abandoned)
	assertDatasetExists(t, c, servedDS)
	assertDatasetExists(t, c, targetDS)
}

// A terminally failed dataset that is not the target is a tombstone: with scheduled
// upgrades one would pile up per failed tick, so rule 1 sweeps it on any pass. The
// failed target itself is kept for inspection until the target moves on.
func TestDeployGCDeletesTerminallyFailedNonTargetWhilePending(t *testing.T) {
	dep, servedDS, live := swapFixture()
	failed := ownedDatasetWithSourceDate(dep, secondEditSourceDate)
	for _, c := range []struct {
		typ    osrmv1alpha1.OSRMDatasetConditionName
		status metav1.ConditionStatus
	}{{osrmv1alpha1.ConditionReady, metav1.ConditionFalse}, {osrmv1alpha1.ConditionFinished, metav1.ConditionTrue}} {
		meta.SetStatusCondition(&failed.Status.Conditions, metav1.Condition{
			Type: string(c.typ), Status: c.status,
			Reason: string(osrmv1alpha1.ReasonSourceNotFound), Message: "upstream 404",
		})
	}
	targetDS := ownedDataset(dep)

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	cl := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, failed, targetDS, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(cl, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDatasetGone(t, cl, failed)
	assertDatasetExists(t, cl, targetDS)
}

// Rows of the reconcile contract that the unit tests above do not pin. Every
// test here is black-box through Reconcile.

// terminallyFailedDataset is an ownedDataset that Finished without becoming
// Ready, with the given failure reason and message on both conditions.
func terminallyFailedDataset(dep *osrmv1alpha1.OSRMDeployment,
	reason osrmv1alpha1.OSRMDatasetConditionReason, message string) *osrmv1alpha1.OSRMDataset {
	ds := ownedDataset(dep)
	meta.SetStatusCondition(&ds.Status.Conditions, metav1.Condition{
		Type: string(osrmv1alpha1.ConditionReady), Status: metav1.ConditionFalse,
		Reason: string(reason), Message: message,
	})
	meta.SetStatusCondition(&ds.Status.Conditions, metav1.Condition{
		Type: string(osrmv1alpha1.ConditionFinished), Status: metav1.ConditionTrue,
		Reason: string(reason), Message: message,
	})
	return ds
}

// servingDeploymentOf fetches the live serving Deployment.
func servingDeploymentOf(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment) *appsv1.Deployment {
	t.Helper()
	deploy := &appsv1.Deployment{}
	if err := c.Get(context.Background(),
		types.NamespacedName{Name: dep.Name, Namespace: dep.Namespace}, deploy); err != nil {
		t.Fatalf("get serving Deployment: %v", err)
	}
	return deploy
}

// The relayed OOM failure must name both field paths on both conditions: the
// dataset's own spec.job.resources.limits.memory (relayed verbatim) and the
// deployment-side spec.dataset.job.resources.limits.memory that deployment users edit.
func TestDeployDatasetOOMFailureRelaysBothFieldPaths(t *testing.T) {
	dep := unitOSRMDeployment()
	target := terminallyFailedDataset(dep, osrmv1alpha1.ReasonCompileOOMKilled,
		"Compile job failed: the compile container was OOMKilled by its memory limit; "+
			"raise spec.job.resources.limits.memory")

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), target).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDatasetFailed)
	for _, cond := range []*metav1.Condition{
		deployReadyCondition(t, c, dep),
		assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonTargetDatasetFailed),
	} {
		if !strings.Contains(cond.Message, "spec.job.resources.limits.memory") ||
			!strings.Contains(cond.Message, "spec.dataset.job.resources.limits.memory") {
			t.Errorf("%s message %q should carry both the dataset-side and deployment-side field paths",
				cond.Type, cond.Message)
		}
	}
}

// Non-OOM terminal failures keep the plain relay: the deployment-side resources
// path would be misleading advice for e.g. a missing source extract.
func TestDeployDatasetNonOOMFailureOmitsResourcesPath(t *testing.T) {
	dep := unitOSRMDeployment()
	target := terminallyFailedDataset(dep, osrmv1alpha1.ReasonSourceNotFound, "No source extract found")

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), target).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDatasetFailed)
	if msg := deployReadyCondition(t, c, dep).Message; strings.Contains(msg, "spec.dataset.job.resources.limits.memory") {
		t.Errorf("message %q should not append the resources field path for a non-OOM failure", msg)
	}
}

// A same-named Service the OSRMDeployment does not own is never adopted: the pass
// records the conflict on Ready, warns, and polls.
func TestDeployReconcileServiceConflict(t *testing.T) {
	dep := unitOSRMDeployment()
	foreign := &corev1.Service{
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
	if result.RequeueAfter != blockedPollInterval {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, blockedPollInterval)
	}
	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonServiceConflict)
	if e := drainEvent(rec); !strings.Contains(e, string(EventServiceConflict)) {
		t.Errorf("event %q should mention %q", e, EventServiceConflict)
	}
}

// A failed swap only blocks the target while something is served.
// With nothing served there is nothing to fall back to, so the built target is
// applied as a first deploy.
func TestDeployNothingServedIgnoresPersistedSwapFailed(t *testing.T) {
	dep := unitOSRMDeployment()
	markSwapFailed(dep)
	target := builtDataset(dep)

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), target).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got := servingSnapshotRef(t, c, dep); got != snapshot.GetSnapshotName(target.Name) {
		t.Errorf("serving snapshot = %q, want the target's %q", got, snapshot.GetSnapshotName(target.Name))
	}
	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDeploying)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonRollingOut)
}

// With nothing served and the target still building, the pass applies nothing: a
// live serving Deployment whose dataset no longer exists is left exactly as it is.
func TestDeployBlockedInitialDeployLeavesLiveDeploymentUntouched(t *testing.T) {
	dep := unitOSRMDeployment()
	ghost := &osrmv1alpha1.OSRMDataset{ObjectMeta: metav1.ObjectMeta{Name: "ghost-dataset"}}
	dep.Status.Served.Dataset = ghost.Name
	// Three replicas: an apply would reset them to the spec's default of one.
	live := liveServingDeployment(dep, ghost, 3, rolledOutStatus())

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ownedDataset(dep), live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDatasetNotReady)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonBuildingDataset)
	if got := servingSnapshotRef(t, c, dep); got != snapshot.GetSnapshotName(ghost.Name) {
		t.Errorf("serving snapshot = %q, want the untouched %q", got, snapshot.GetSnapshotName(ghost.Name))
	}
	if got := *servingDeploymentOf(t, c, dep).Spec.Replicas; got != 3 {
		t.Errorf("replicas = %d, want the untouched 3", got)
	}
}

// Recorded status names the target, but the target was deleted by hand and is being
// rebuilt. Nothing resolves as served, so Ready reports the rebuild — while
// DatasetUpToDate, which compares recorded names, still reports True. This pins
// today's contradiction on purpose; fixing it is a deliberate behavior change.
func TestDeployStatusNamingDeletedTargetStaysUpToDate(t *testing.T) {
	dep := unitOSRMDeployment()
	target := ownedDataset(dep) // named, never seeded: deleted by hand
	markServed(dep, target)
	live := liveServingDeployment(dep, target, 3, rolledOutStatus())

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDatasetNotReady)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
	if got := *servingDeploymentOf(t, c, dep).Spec.Replicas; got != 3 {
		t.Errorf("replicas = %d, want the untouched 3 (nothing must be applied)", got)
	}
	assertDatasetExists(t, c, target)
}

// The StorageClass is gone after the target was already built: the target-side
// blocker must still keep the pods on the served dataset. Serving cannot see the
// storage prerequisite in the dataset, so the controller withholds the target.
func TestDeployStorageClassGoneDoesNotSwapToBuiltTarget(t *testing.T) {
	dep, servedDS, live := swapFixture()
	target := builtDataset(dep)

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, defaultSnapshotClass(), servedDS, target, live). // no StorageClass
		Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != blockedPollInterval {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, blockedPollInterval)
	}
	if got := servingSnapshotRef(t, c, dep); got != snapshot.GetSnapshotName(servedDS.Name) {
		t.Errorf("serving snapshot = %q, want the served dataset's %q", got, snapshot.GetSnapshotName(servedDS.Name))
	}
	assertDeployReadyTrue(t, c, dep)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonStorageClassNotFound)
}

// servedFixture is the steady-state seed: the deployment serves its target dataset
// (built; live Deployment rolled out at 1 replica; served* recorded) and nothing
// is pending. Tests edit the spec on top of it to exercise one edit class.
func servedFixture() (dep *osrmv1alpha1.OSRMDeployment, servedDS *osrmv1alpha1.OSRMDataset,
	live *appsv1.Deployment) {
	dep = unitOSRMDeployment()
	servedDS = builtDataset(dep)
	live = liveServingDeployment(dep, servedDS, 1, rolledOutStatus())
	markServed(dep, servedDS)
	return dep, servedDS, live
}

func servingCommand(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment) []string {
	t.Helper()
	deploy := &appsv1.Deployment{}
	if err := c.Get(context.Background(),
		types.NamespacedName{Name: dep.Name, Namespace: dep.Namespace}, deploy); err != nil {
		t.Fatalf("get serving Deployment: %v", err)
	}
	return deploy.Spec.Template.Spec.Containers[0].Command
}

func datasetCount(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment) int {
	t.Helper()
	list := &osrmv1alpha1.OSRMDatasetList{}
	if err := c.List(context.Background(), list, client.InNamespace(dep.Namespace)); err != nil {
		t.Fatalf("list datasets: %v", err)
	}
	return len(list.Items)
}

// A loadMode edit is serving config: it moves the pod command in place and mints
// no dataset, so the deployment stays up to date on the one it already serves.
func TestDeployLoadModeEditRollsInPlace(t *testing.T) {
	dep, servedDS, live := servedFixture()
	dep.Spec.Serving.LoadMode = osrmv1alpha1.LoadModeMmap

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cmd := servingCommand(t, c, dep); !slices.Contains(cmd, "--mmap=true") {
		t.Errorf("command = %v, want --mmap=true after the loadMode edit", cmd)
	}
	if n := datasetCount(t, c, dep); n != 1 {
		t.Errorf("datasets = %d, want 1 (a loadMode edit never mints a dataset)", n)
	}
	if ref := servingSnapshotRef(t, c, dep); ref != snapshot.GetSnapshotName(servedDS.Name) {
		t.Errorf("apply payload snapshot = %q, want still the served dataset's %q",
			ref, snapshot.GetSnapshotName(servedDS.Name))
	}
	assertDeployReadyTrue(t, c, dep)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
}

// An algorithm edit is dataset intent: it mints a new dataset through the ordinary
// create-and-swap path, and until that dataset is built the pods keep serving the
// old dataset with the old dataset's algorithm flag.
func TestDeployAlgorithmEditMintsDatasetAndKeepsServing(t *testing.T) {
	ctx := context.Background()
	dep, servedDS, live := servedFixture()
	dep.Spec.Dataset.Algorithm = osrmv1alpha1.AlgorithmMLD

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	target := &osrmv1alpha1.OSRMDataset{}
	if err := c.Get(ctx, types.NamespacedName{Name: dataset.GetTargetDatasetName(dep),
		Namespace: dep.Namespace}, target); err != nil {
		t.Fatalf("expected the mld dataset to have been created: %v", err)
	}
	if target.Name == servedDS.Name {
		t.Fatal("the algorithm edit must mint a differently named dataset")
	}
	if target.Spec.Algorithm != osrmv1alpha1.AlgorithmMLD {
		t.Errorf("target algorithm = %q, want %q", target.Spec.Algorithm, osrmv1alpha1.AlgorithmMLD)
	}
	if cmd := servingCommand(t, c, dep); !slices.Equal(cmd[:3], []string{"osrm-routed", "--algorithm", "ch"}) {
		t.Errorf("command = %v, want --algorithm ch (the served dataset's) while the mld build runs", cmd)
	}
	assertDeployReadyTrue(t, c, dep)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonBuildingDataset)
	if got := getDeploy(t, c, dep); got.Status.Served.Algorithm != osrmv1alpha1.AlgorithmCH {
		t.Errorf("status.served.algorithm = %q, want still ch", got.Status.Served.Algorithm)
	}
}

// Once the mld dataset is built and rolled out, the pods run its algorithm flag
// and status.served.algorithm reports it.
func TestDeployAlgorithmSwapCompletionRecordsServedAlgorithm(t *testing.T) {
	dep, servedDS, _ := servedFixture()
	dep.Spec.Dataset.Algorithm = osrmv1alpha1.AlgorithmMLD
	targetDS := builtDataset(dep)
	live := liveServingDeployment(dep, targetDS, 1, rolledOutStatus())

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, targetDS, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cmd := servingCommand(t, c, dep); !slices.Equal(cmd[:3], []string{"osrm-routed", "--algorithm", "mld"}) {
		t.Errorf("command = %v, want --algorithm mld (the target dataset's)", cmd)
	}
	assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
	got := getDeploy(t, c, dep)
	if got.Status.Served.Dataset != targetDS.Name || got.Status.Served.Algorithm != osrmv1alpha1.AlgorithmMLD {
		t.Errorf("served = %q/%q, want the completed target %q/%q",
			got.Status.Served.Dataset, got.Status.Served.Algorithm, targetDS.Name, osrmv1alpha1.AlgorithmMLD)
	}
}

// ---------------------------------------------------------------------------
// The status half of the scale subresource: the live pod count and the selector
// an autoscaler reads back off the OSRMDeployment.
// ---------------------------------------------------------------------------

// assertScaleStatus asserts both status fields the scale subresource reads:
// status.replicas against the live pod count, status.selector against the labels the
// serving pods actually carry.
func assertScaleStatus(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment,
	wantReplicas int32) {
	t.Helper()
	got := getDeploy(t, c, dep)
	if got.Status.Replicas != wantReplicas {
		t.Errorf("status.replicas = %d, want %d", got.Status.Replicas, wantReplicas)
	}
	wantSelector := osrmv1alpha1.DeploymentSelector(dep.Name)
	if got.Status.Selector != wantSelector {
		t.Errorf("status.selector = %q, want %q", got.Status.Selector, wantSelector)
	}
}

// servingDesiredReplicas returns the replica count the operator asserted on the live
// serving Deployment.
func servingDesiredReplicas(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment) int32 {
	t.Helper()
	deploy := &appsv1.Deployment{}
	if err := c.Get(context.Background(),
		types.NamespacedName{Name: serving.GetServingName(dep), Namespace: dep.Namespace}, deploy); err != nil {
		t.Fatalf("get serving Deployment: %v", err)
	}
	return serving.DesiredReplicas(deploy)
}

// P23: the scale subresource is part of the API, not a feature of autoscaling, so an
// ordinary pass with no autoscaling block writes both status fields. The live count
// (3) differs from the desired one (4) on purpose: status.replicas reports pods that
// exist, never the count the spec asks for.
func TestDeployScaleStatusWrittenWithoutAutoscaling(t *testing.T) {
	dep := unitOSRMDeployment()
	// No autoscaling block: the fixture leaves spec.serving.autoscaling unset.
	dep.Spec.Serving.Replicas = ptr.To(int32(4))
	ds := builtDataset(dep)
	markServed(dep, ds)
	live := liveServingDeployment(dep, ds, 4, appsv1.DeploymentStatus{
		ObservedGeneration: 999,
		Replicas:           3,
		UpdatedReplicas:    3,
		AvailableReplicas:  3,
	})

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDeployReadyTrue(t, c, dep)
	assertScaleStatus(t, c, dep, 3)
}

// P23b records a decision rather than guarding a branch: a conflict returns at step 3,
// so no step-4 writer runs at all and the values an earlier pass recorded stand.
// Publishing a foreign object's counts would report someone else's pods. Nothing in
// the current structure can violate this — the row would pass with the scale status
// written anywhere in step 4 — so it is documentation, not coverage. The row that
// covers the step-4 guard is TestDeployScaleStatusKeptWhenNothingIsApplied.
func TestDeployScaleStatusKeptOnDeploymentConflict(t *testing.T) {
	dep, servedDS, _ := swapFixture()
	dep.Status.Replicas = 3
	dep.Status.Selector = osrmv1alpha1.DeploymentSelector(dep.Name)
	foreign := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: serving.GetServingName(dep), Namespace: dep.Namespace},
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
	if result.RequeueAfter != blockedPollInterval {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, blockedPollInterval)
	}
	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDeploymentConflict)
	assertScaleStatus(t, c, dep, 3)
}

// The step-4 guard: a pass that reaches step 4 having applied nothing — the target is
// still building and nothing is served — leaves the recorded scale status alone. There
// is no live Deployment to read a count from, and zeroing the fields would tell an
// autoscaler this deployment has no pods while its pods are serving.
func TestDeployScaleStatusKeptWhenNothingIsApplied(t *testing.T) {
	dep := unitOSRMDeployment()
	// Recorded by an earlier pass, when the serving Deployment was applied.
	dep.Status.Replicas = 3
	dep.Status.Selector = osrmv1alpha1.DeploymentSelector(dep.Name)
	// The target exists and is still compiling, so the serving pass applies nothing.
	target := ownedDataset(dep)

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), target).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDatasetNotReady)
	assertNoServingDeployment(t, c, dep)
	assertScaleStatus(t, c, dep, 3)
}

// P21: a CR last reconciled before the two fields existed gains them on its next pass
// and nothing else about it moves. The first pass reaches the steady state this
// operator keeps; blanking the two fields then reproduces the older shape exactly.
func TestDeployPreExistingCRGainsOnlyScaleStatus(t *testing.T) {
	ctx := context.Background()
	dep := unitOSRMDeployment()
	ds := builtDataset(dep)
	markServed(dep, ds)
	live := liveServingDeployment(dep, ds, 1, rolledOutStatus())

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds, live).
		Build()
	r := newDeployReconciler(c, s, rec)

	if _, err := reconcileDeploy(t, r, dep); err != nil {
		t.Fatalf("steady-state pass: %v", err)
	}
	pre := getDeploy(t, c, dep)
	pre.Status.Replicas = 0
	pre.Status.Selector = ""
	if err := c.Status().Update(ctx, pre); err != nil {
		t.Fatalf("blanking the scale status: %v", err)
	}

	if _, err := reconcileDeploy(t, r, dep); err != nil {
		t.Fatalf("upgrade pass: %v", err)
	}

	assertScaleStatus(t, c, dep, 1)
	got := getDeploy(t, c, dep)
	got.Status.Replicas = 0
	got.Status.Selector = ""
	if !reflect.DeepEqual(got.Status, pre.Status) {
		t.Errorf("status outside the two scale fields changed:\n got %+v\nwant %+v", got.Status, pre.Status)
	}
}

// P6: the Deployment's replica count is asserted from spec.serving.replicas on every
// pass, whoever last wrote that field. The operator never reads its own
// status.replicas back into the spec, so a stale status count never reaches a pod.
func TestDeployReplicasFollowSpecOnEveryPass(t *testing.T) {
	dep := unitOSRMDeployment()
	dep.Spec.Serving.Replicas = ptr.To(int32(4))
	ds := builtDataset(dep)
	markServed(dep, ds)
	// A count an earlier pass recorded, left behind by a scale-down since.
	dep.Status.Replicas = 9
	live := liveServingDeployment(dep, ds, 4, appsv1.DeploymentStatus{
		ObservedGeneration: 999,
		Replicas:           2,
		UpdatedReplicas:    2,
		AvailableReplicas:  2,
	})

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds, live).
		Build()
	r := newDeployReconciler(c, s, rec)

	for pass := 1; pass <= 2; pass++ {
		if _, err := reconcileDeploy(t, r, dep); err != nil {
			t.Fatalf("pass %d: %v", pass, err)
		}
		if got := servingDesiredReplicas(t, c, dep); got != 4 {
			t.Errorf("pass %d: serving Deployment spec.replicas = %d, want the spec's 4", pass, got)
		}
	}
	assertScaleStatus(t, c, dep, 2)
}

// A new replica count is not a retry, whoever writes it: the failed swap is not
// applied again, and the count reaches the pods serving the served dataset.
//
// A write through the scale subresource moves metadata.generation like any spec write
// (proven against a real API server by the scale-subresource envtest spec). The fake
// client has no scale subresource for a custom resource, so both rows store the
// object such a write leaves: the new count and a moved generation.
func TestDeployReplicaChangeKeepsPersistedSwapFailed(t *testing.T) {
	for _, tc := range []struct {
		name     string
		setup    func(*osrmv1alpha1.OSRMDeployment)
		replicas int32
	}{
		{"a user edits spec.serving.replicas", func(*osrmv1alpha1.OSRMDeployment) {}, 3},
		{"the autoscaler writes the count", func(dep *osrmv1alpha1.OSRMDeployment) {
			enableAutoscaling(dep, 2, 9)
		}, 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dep, servedDS, live := swapFixture()
			tc.setup(dep)
			failedDS := builtDataset(dep)
			markSwapFailed(dep)
			c, s, rec := fakeClusterWith(t, dep, servedDS, failedDS, live)

			scaleTo(t, c, dep, tc.replicas)
			mustReconcile(t, newDeployReconciler(c, s, rec), dep, "pass after the new count")

			assertTemplateRestoresFrom(t, c, dep, servedDS)
			assertServingReplicas(t, c, dep, tc.replicas)
			assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonSwapFailed)
			assertFailedSwapDataset(t, c, dep, failedDS.Name)
		})
	}
}

// ---------------------------------------------------------------------------
// The autoscaler the operator owns: what a conflict on it reports, and what a
// pass with autoscaling on leaves alone.
// ---------------------------------------------------------------------------

// enableAutoscaling sets the autoscaling block and the CPU request admission
// requires beside it, mirroring the serving package's fixture helper.
func enableAutoscaling(dep *osrmv1alpha1.OSRMDeployment, minReplicas, maxReplicas int32) {
	dep.Spec.Serving.Autoscaling = &osrmv1alpha1.AutoscalingSpec{
		MinReplicas: minReplicas,
		MaxReplicas: maxReplicas,
	}
	dep.Spec.Serving.Resources = &osrmv1alpha1.ComputeResources{
		Requests: &osrmv1alpha1.ComputeQuantities{CPU: ptr.To(resource.MustParse("2"))},
	}
}

// foreignAutoscaler holds the generated autoscaler name without the OSRMDeployment's
// owner reference.
func foreignAutoscaler(dep *osrmv1alpha1.OSRMDeployment) *autoscalingv2.HorizontalPodAutoscaler {
	return &autoscalingv2.HorizontalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{
			Name: serving.GetAutoscalerName(dep), Namespace: dep.Namespace},
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
			ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{
				APIVersion: "apps/v1", Kind: "Deployment", Name: "something-else"},
			MaxReplicas: 99,
		},
	}
}

// getAutoscaler fetches the autoscaler of the generated name.
func getAutoscaler(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment) *autoscalingv2.HorizontalPodAutoscaler {
	t.Helper()
	hpa := &autoscalingv2.HorizontalPodAutoscaler{}
	key := types.NamespacedName{Name: serving.GetAutoscalerName(dep), Namespace: dep.Namespace}
	if err := c.Get(context.Background(), key, hpa); err != nil {
		t.Fatalf("get HorizontalPodAutoscaler: %v", err)
	}
	return hpa
}

// A foreign autoscaler holding the generated name is a conflict — Ready=False
// with a warning event and the terminal poll. The rest of the pass still runs,
// because the conflict is an outcome field rather than a sentinel: the scale status
// is written and the dataset state is still reported.
func TestDeployAutoscalerConflict(t *testing.T) {
	dep, ds, live := servedFixture()
	enableAutoscaling(dep, 2, 10)

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds, live, foreignAutoscaler(dep)).
		Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != blockedPollInterval {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, blockedPollInterval)
	}
	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonAutoscalerConflict)
	// The message has to name the object the user must remove or rename.
	if msg := deployReadyCondition(t, c, dep).Message; !strings.Contains(msg, serving.GetAutoscalerName(dep)) {
		t.Errorf("Ready message = %q, should name the autoscaler %q", msg, serving.GetAutoscalerName(dep))
	}
	if e := drainEvent(rec); !strings.Contains(e, string(EventAutoscalerConflict)) {
		t.Errorf("event %q should mention %q", e, EventAutoscalerConflict)
	}
	// The pass completed: step 4 still ran, so a swap is never blocked by a
	// contended autoscaler.
	assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
	assertScaleStatus(t, c, dep, 1)
	if got := getAutoscaler(t, c, dep); got.Spec.MaxReplicas != 99 {
		t.Errorf("foreign autoscaler was written to: %+v", got.Spec)
	}
}

// With autoscaling unset the operator wants no autoscaler, so a foreign object
// of the same name reports nothing and stays untouched.
func TestDeployForeignAutoscalerWithoutAutoscalingIsIgnored(t *testing.T) {
	dep, ds, live := servedFixture()

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds, live, foreignAutoscaler(dep)).
		Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != 0 {
		t.Errorf("RequeueAfter = %v, want 0", result.RequeueAfter)
	}
	assertDeployReadyTrue(t, c, dep)
	if e := drainEvent(rec); e != "" {
		t.Errorf("unexpected event %q", e)
	}
	if got := getAutoscaler(t, c, dep); got.Spec.MaxReplicas != 99 {
		t.Errorf("foreign autoscaler was written to: %+v", got.Spec)
	}
}

// An ordinary deployment declares no autoscaling, so a full pass creates no
// autoscaler of its own.
func TestDeployWithoutAutoscalingCreatesNoAutoscaler(t *testing.T) {
	dep, ds, live := servedFixture()

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	list := &autoscalingv2.HorizontalPodAutoscalerList{}
	if err := c.List(context.Background(), list, client.InNamespace(dep.Namespace)); err != nil {
		t.Fatalf("list autoscalers: %v", err)
	}
	if len(list.Items) != 0 {
		t.Errorf("autoscalers = %d, want none without spec.serving.autoscaling", len(list.Items))
	}
}

// The operator never writes its own spec. Autoscaling on, replicas left unset — the
// pass must not seed a count into spec.serving.replicas, because the autoscaler owns
// that field through the scale subresource and a second writer would fight it. (The
// serving pass's own row for "nothing served yet, so no autoscaler" is one layer down,
// in the serving package.)
func TestDeployAutoscalingSeedsNothingIntoSpecReplicas(t *testing.T) {
	dep, ds, live := servedFixture()
	enableAutoscaling(dep, 3, 9)

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got := getDeploy(t, c, dep).Spec.Serving.Replicas; got != nil {
		t.Errorf("spec.serving.replicas = %d, want unset — the operator writes no spec field", *got)
	}
}

// Enabling autoscaling on a live deployment leaves the pod count alone. The
// Deployment keeps the six pods the spec asks for, not the autoscaler's floor of two.
func TestDeployEnablingAutoscalingKeepsTheReplicaCount(t *testing.T) {
	dep, ds, live := servedFixture()
	dep.Spec.Serving.Replicas = ptr.To(int32(6))
	enableAutoscaling(dep, 2, 10)

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got := servingDesiredReplicas(t, c, dep); got != 6 {
		t.Errorf("serving Deployment replicas = %d, want 6", got)
	}
	if got := ptr.Deref(getAutoscaler(t, c, dep).Spec.MinReplicas, 0); got != 2 {
		t.Errorf("autoscaler minReplicas = %d, want 2", got)
	}
}

// Both signals can be live on one pass: something is served, the next target failed to
// build, and a foreign autoscaler holds the generated name. Only one warning event is
// emitted per pass, and it must be the conflict — the same failure the Ready condition
// reports, so the two never name different causes. The target failure is still carried
// by DatasetUpToDate.
func TestDeployAutoscalerConflictLeadsTheTargetWarning(t *testing.T) {
	dep, servedDS, live := servedFixture()
	enableAutoscaling(dep, 2, 10)
	// The spec now targets a new dataset identity, whose build failed terminally.
	retargetDatasetSpec(dep)
	failed := failedDataset(dep)

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, failed, live,
			foreignAutoscaler(dep)).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonAutoscalerConflict)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonTargetDatasetFailed)
	e := drainEvent(rec)
	if !strings.Contains(e, string(EventAutoscalerConflict)) {
		t.Errorf("event %q should be the %q warning", e, EventAutoscalerConflict)
	}
	if strings.Contains(e, string(EventDatasetFailed)) {
		t.Errorf("event %q names the target failure while Ready names the conflict", e)
	}
}

// The precedence that matters, and the one the other rows do not reach: a foreign
// autoscaler while the rollout is genuinely down. Every other fixture here has a
// healthy rollout, so they would still pass with the conflict checked after the
// serving verdict — this one would not.
//
// The conflict wins deliberately. Unavailable is a state the cluster recovers from on
// its own and a watch delivers the recovery; a contended autoscaler recovers only
// when a human removes or renames the object, and nothing else reports it. The cost is
// real and is the reason this row exists rather than being left implicit: while the
// conflict stands, Ready stops saying that no replicas are available, so the
// traffic-down signal is hidden behind it and has to be read off the serving
// Deployment instead.
func TestDeployAutoscalerConflictLeadsAnUnavailableRollout(t *testing.T) {
	dep := unitOSRMDeployment()
	enableAutoscaling(dep, 2, 10)
	ds := builtDataset(dep)
	markServed(dep, ds)
	// Serving, but no replica is available: on its own this is Ready=False
	// Unavailable.
	live := liveServingDeployment(dep, ds, 1, appsv1.DeploymentStatus{
		ObservedGeneration: 999,
		Replicas:           1,
		UpdatedReplicas:    1,
		AvailableReplicas:  0,
	})

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds, live,
			foreignAutoscaler(dep)).
		Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonAutoscalerConflict)
	if result.RequeueAfter != blockedPollInterval {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, blockedPollInterval)
	}
	if e := drainEvent(rec); !strings.Contains(e, string(EventAutoscalerConflict)) {
		t.Errorf("event %q should mention %q", e, EventAutoscalerConflict)
	}
	// The conflict never writes: a foreign autoscaler holding the generated name is
	// reported and left exactly as the user left it.
	if got := getAutoscaler(t, c, dep); got.Spec.MaxReplicas != 99 {
		t.Errorf("foreign autoscaler was written to: %+v", got.Spec)
	}
}

// ---------------------------------------------------------------------------
// The PodDisruptionBudget the operator owns: what a conflict on it reports, and
// which conflict leads when both stand at once.
// ---------------------------------------------------------------------------

const (
	// fixtureMinAvailable is the budget every fixture sets, in pods.
	fixtureMinAvailable int32 = 1

	// foreignBudgetBound is what a foreign budget asserts: a floor holding every
	// pod, which is both something the operator never writes and plain to read in a
	// failure message.
	foreignBudgetBound = "100%"
)

// enableDisruptionBudget sets a minAvailable budget and the replica count admission
// requires above it, mirroring the serving package's fixture helper.
func enableDisruptionBudget(dep *osrmv1alpha1.OSRMDeployment) {
	dep.Spec.Serving.DisruptionBudget = &osrmv1alpha1.DisruptionBudgetSpec{
		MinAvailable: ptr.To(intstr.FromInt32(fixtureMinAvailable)),
	}
	dep.Spec.Serving.Replicas = ptr.To(fixtureMinAvailable + 1)
}

// foreignDisruptionBudget holds the generated budget name without the
// OSRMDeployment's owner reference.
func foreignDisruptionBudget(dep *osrmv1alpha1.OSRMDeployment) *policyv1.PodDisruptionBudget {
	return &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{
			Name: serving.GetDisruptionBudgetName(dep), Namespace: dep.Namespace},
		Spec: policyv1.PodDisruptionBudgetSpec{
			MinAvailable: ptr.To(intstr.FromString(foreignBudgetBound)),
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"app": "something-else"}},
		},
	}
}

// budgetBound renders a PodDisruptionBudget bound for comparison, "<unset>" when the
// field is absent.
func budgetBound(bound *intstr.IntOrString) string {
	if bound == nil {
		return "<unset>"
	}
	return bound.String()
}

// getDisruptionBudget fetches the budget of the generated name.
func getDisruptionBudget(t *testing.T, c client.Client,
	dep *osrmv1alpha1.OSRMDeployment) *policyv1.PodDisruptionBudget {
	t.Helper()
	pdb := &policyv1.PodDisruptionBudget{}
	key := types.NamespacedName{Name: serving.GetDisruptionBudgetName(dep), Namespace: dep.Namespace}
	if err := c.Get(context.Background(), key, pdb); err != nil {
		t.Fatalf("get PodDisruptionBudget: %v", err)
	}
	return pdb
}

// A foreign budget holding the generated name is a conflict — Ready=False with a
// warning event and the terminal poll. The rest of the pass still runs, because the
// conflict is an outcome field rather than a sentinel: the scale status is written and
// the dataset state is still reported.
func TestDeployDisruptionBudgetConflict(t *testing.T) {
	dep, ds, live := servedFixture()
	enableDisruptionBudget(dep)

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds, live, foreignDisruptionBudget(dep)).
		Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != blockedPollInterval {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, blockedPollInterval)
	}
	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDisruptionBudgetConflict)
	// The message has to name the object the user must remove or rename.
	if msg := deployReadyCondition(t, c, dep).Message; !strings.Contains(msg, serving.GetDisruptionBudgetName(dep)) {
		t.Errorf("Ready message = %q, should name the disruption budget %q",
			msg, serving.GetDisruptionBudgetName(dep))
	}
	if e := drainEvent(rec); !strings.Contains(e, string(EventDisruptionBudgetConflict)) {
		t.Errorf("event %q should mention %q", e, EventDisruptionBudgetConflict)
	}
	// The pass completed: step 4 still ran, so a swap is never blocked by a
	// contended budget.
	assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
	assertScaleStatus(t, c, dep, 1)
	if got := getDisruptionBudget(t, c, dep); budgetBound(got.Spec.MinAvailable) != foreignBudgetBound {
		t.Errorf("foreign disruption budget was written to: %+v", got.Spec)
	}
}

// With the block unset the operator wants no budget, so a foreign object of the
// same name reports nothing and stays untouched.
func TestDeployForeignDisruptionBudgetWithoutTheBlockIsIgnored(t *testing.T) {
	dep, ds, live := servedFixture()

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds, live, foreignDisruptionBudget(dep)).
		Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != 0 {
		t.Errorf("RequeueAfter = %v, want 0", result.RequeueAfter)
	}
	assertDeployReadyTrue(t, c, dep)
	if e := drainEvent(rec); e != "" {
		t.Errorf("unexpected event %q", e)
	}
	if got := getDisruptionBudget(t, c, dep); budgetBound(got.Spec.MinAvailable) != foreignBudgetBound {
		t.Errorf("foreign disruption budget was written to: %+v", got.Spec)
	}
}

// An ordinary deployment declares no budget, so a full pass creates none of its
// own.
func TestDeployWithoutDisruptionBudgetCreatesNone(t *testing.T) {
	dep, ds, live := servedFixture()

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	list := &policyv1.PodDisruptionBudgetList{}
	if err := c.List(context.Background(), list, client.InNamespace(dep.Namespace)); err != nil {
		t.Fatalf("list disruption budgets: %v", err)
	}
	if len(list.Items) != 0 {
		t.Errorf("disruption budgets = %d, want none without spec.serving.disruptionBudget", len(list.Items))
	}
}

// At the controller layer: the budget is created on a pass that serves, and no
// conflict is reported for an object the operator owns.
func TestDeployDisruptionBudgetIsCreatedAndOwned(t *testing.T) {
	dep, ds, live := servedFixture()
	enableDisruptionBudget(dep)

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDeployReadyTrue(t, c, dep)
	pdb := getDisruptionBudget(t, c, dep)
	if !metav1.IsControlledBy(pdb, dep) {
		t.Error("the created disruption budget must be controller-owned by the OSRMDeployment")
	}
	if got := ptr.Deref(pdb.Spec.MinAvailable, intstr.FromInt32(0)); got.IntValue() != 1 {
		t.Errorf("minAvailable = %v, want 1", got)
	}
}

// Both conflicts can stand on one pass. Ready carries one reason and the pass emits
// one warning event, so the two must name the same object — and the autoscaler leads,
// because a foreign autoscaler is also driving the replica count the operator is
// responsible for, while a foreign budget only misstates the eviction floor.
func TestDeployAutoscalerConflictLeadsTheDisruptionBudgetConflict(t *testing.T) {
	dep, ds, live := servedFixture()
	enableAutoscaling(dep, 2, 10)
	enableDisruptionBudget(dep)

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds, live,
			foreignAutoscaler(dep), foreignDisruptionBudget(dep)).
		Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonAutoscalerConflict)
	if result.RequeueAfter != blockedPollInterval {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, blockedPollInterval)
	}
	e := drainEvent(rec)
	if !strings.Contains(e, string(EventAutoscalerConflict)) {
		t.Errorf("event %q should be the %q warning", e, EventAutoscalerConflict)
	}
	if strings.Contains(e, string(EventDisruptionBudgetConflict)) {
		t.Errorf("event %q names the budget conflict while Ready names the autoscaler", e)
	}
	// One event, so a pass cannot announce two causes for one Ready reason.
	if extra := drainEvent(rec); extra != "" {
		t.Errorf("a second warning event %q was emitted beside the autoscaler conflict", extra)
	}
	// Neither contended object was written.
	if got := getAutoscaler(t, c, dep); got.Spec.MaxReplicas != 99 {
		t.Errorf("foreign autoscaler was written to: %+v", got.Spec)
	}
	if got := getDisruptionBudget(t, c, dep); budgetBound(got.Spec.MinAvailable) != foreignBudgetBound {
		t.Errorf("foreign disruption budget was written to: %+v", got.Spec)
	}
}

// ---------------------------------------------------------------------------
// Precedence, and the message that names the right object. The autoscaler has the
// same two rows; these are their budget twins, and they are the only budget rows
// whose fixture is not already healthy.
// ---------------------------------------------------------------------------

// The precedence the other rows do not reach: a foreign budget while the rollout is
// genuinely down. Every other budget fixture has a healthy rollout, so they would
// still pass with the conflict checked after the serving verdict — this one would not.
func TestDeployDisruptionBudgetConflictLeadsAnUnavailableRollout(t *testing.T) {
	dep := unitOSRMDeployment()
	enableDisruptionBudget(dep)
	ds := builtDataset(dep)
	markServed(dep, ds)
	// Serving, but no replica is available: on its own this is Ready=False
	// Unavailable.
	live := liveServingDeployment(dep, ds, 1, appsv1.DeploymentStatus{
		ObservedGeneration: 999,
		Replicas:           1,
		UpdatedReplicas:    1,
		AvailableReplicas:  0,
	})

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds, live,
			foreignDisruptionBudget(dep)).
		Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDisruptionBudgetConflict)
	if result.RequeueAfter != blockedPollInterval {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, blockedPollInterval)
	}
	if got := getDisruptionBudget(t, c, dep); budgetBound(got.Spec.MinAvailable) != foreignBudgetBound {
		t.Errorf("foreign budget was written to: %+v", got.Spec)
	}
}

// The same precedence against a failed target: Ready names the conflict, and the one
// warning the pass emits is the conflict's, not the target's.
func TestDeployDisruptionBudgetConflictLeadsTheTargetWarning(t *testing.T) {
	dep, servedDS, live := servedFixture()
	enableDisruptionBudget(dep)
	// The spec now targets a new dataset identity, whose build failed terminally.
	retargetDatasetSpec(dep)
	failed := failedDataset(dep)

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, failed, live,
			foreignDisruptionBudget(dep)).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDisruptionBudgetConflict)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonTargetDatasetFailed)
	e := drainEvent(rec)
	if !strings.Contains(e, string(EventDisruptionBudgetConflict)) {
		t.Errorf("event %q should be the %q warning", e, EventDisruptionBudgetConflict)
	}
	if strings.Contains(e, string(EventDatasetFailed)) {
		t.Errorf("event %q names the target failure while Ready names the conflict", e)
	}
}

// The conflict must name the budget, not just the object's name. The generated name
// equals the deployment's, and the autoscaler's message carries it too, so asserting
// the name alone cannot tell the two conflicts apart.
func TestDeployDisruptionBudgetConflictMessageNamesTheBudget(t *testing.T) {
	dep, servedDS, live := servedFixture()
	enableDisruptionBudget(dep)

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live,
			foreignDisruptionBudget(dep)).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if msg := deployReadyCondition(t, c, dep).Message; !strings.Contains(msg, "Disruption budget") {
		t.Errorf("Ready message = %q, want it to name the disruption budget", msg)
	}
	if e := drainEvent(rec); !strings.Contains(e, "Disruption budget") {
		t.Errorf("event %q should carry the same message naming the budget", e)
	}
}

// Rows of the scheduled-upgrade contract (proposal 0005, T1–T19), black-box
// through Reconcile. The served date is unitOSRMDeployment's "260713".

const (
	dailySchedule     = "0 3 * * *"
	newerUpstreamDate = "260910"
	newestDate        = "260911"
	olderTrackedDate  = "260701"
)

// trackingNow is a Saturday noon in UTC; the next daily slot is the following 03:00.
var (
	trackingNow      = time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC)
	trackingNextSlot = time.Date(2026, 9, 13, 3, 0, 0, 0, time.UTC)
	errUpstreamDown  = errors.New("dial tcp: connection refused")
)

type stubResolver struct {
	date  string
	err   error
	calls int
}

func (s *stubResolver) LatestSourceDate(_ context.Context, _ string) (string, error) {
	s.calls++
	return s.date, s.err
}

// trackingReconciler is newDeployReconciler with an upstream stub and a clock
// frozen at trackingNow.
func trackingReconciler(c client.Client, s *runtime.Scheme, rec events.EventRecorder,
	resolver *stubResolver) *OSRMDeploymentReconciler {
	r := newDeployReconciler(c, s, rec)
	r.UpgradeHandler = upgrade.New(resolver, clocktesting.NewFakeClock(trackingNow))
	return r
}

func metaTime(t time.Time) *metav1.Time {
	return &metav1.Time{Time: t}
}

// builtDatasetForDate is a built owned dataset for a date other than the spec's,
// named as the deployment would name it when tracking that date.
func builtDatasetForDate(dep *osrmv1alpha1.OSRMDeployment, date string) *osrmv1alpha1.OSRMDataset {
	ds := ownedDatasetWithSourceDate(dep, date)
	for _, condType := range []osrmv1alpha1.OSRMDatasetConditionName{osrmv1alpha1.ConditionReady, osrmv1alpha1.ConditionFinished} {
		meta.SetStatusCondition(&ds.Status.Conditions, metav1.Condition{
			Type: string(condType), Status: metav1.ConditionTrue,
			Reason: string(osrmv1alpha1.ReasonSucceeded), Message: "Dataset built",
		})
	}
	return ds
}

// trackingFixture is a deployment serving its first dataset, unpinned, on a daily
// schedule, with the tracked date equal to the served one and a check due now.
func trackingFixture() (dep *osrmv1alpha1.OSRMDeployment, servedDS *osrmv1alpha1.OSRMDataset,
	live *appsv1.Deployment) {
	dep = unitOSRMDeployment()
	servedDS = builtDataset(dep)
	live = liveServingDeployment(dep, servedDS, 1, rolledOutStatus())
	markServed(dep, servedDS)
	dep.Generation, dep.Status.ObservedGeneration = 1, 1
	dep.Spec.Dataset.SourceDate = ""
	dep.Spec.Upgrade = &osrmv1alpha1.UpgradeSpec{Schedule: dailySchedule}
	dep.Status.Upgrade = osrmv1alpha1.UpgradeStatus{
		SourceDate:              servedDS.Spec.SourceDate,
		LastCheckTime:           metaTime(trackingNow.Add(-24 * time.Hour)),
		LastSuccessfulCheckTime: metaTime(trackingNow.Add(-24 * time.Hour)),
		NextCheckTime:           metaTime(trackingNow.Add(-time.Minute)),
	}
	meta.SetStatusCondition(&dep.Status.Conditions, metav1.Condition{
		Type: string(osrmv1alpha1.DeployConditionDatasetUpToDate), Status: metav1.ConditionTrue,
		Reason: string(osrmv1alpha1.DeployReasonUpToDate), ObservedGeneration: 1,
	})
	return dep, servedDS, live
}

func ownedDatasetDates(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment) map[string]*osrmv1alpha1.OSRMDataset {
	t.Helper()
	list := &osrmv1alpha1.OSRMDatasetList{}
	if err := c.List(context.Background(), list, client.InNamespace(dep.Namespace)); err != nil {
		t.Fatalf("list datasets: %v", err)
	}
	byDate := make(map[string]*osrmv1alpha1.OSRMDataset, len(list.Items))
	for i := range list.Items {
		if metav1.IsControlledBy(&list.Items[i], dep) {
			byDate[list.Items[i].Spec.SourceDate] = &list.Items[i]
		}
	}
	return byDate
}

func assertUpstreamTracking(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment,
	status metav1.ConditionStatus, reason osrmv1alpha1.OSRMDeploymentConditionReason) *metav1.Condition {
	t.Helper()
	cond := meta.FindStatusCondition(getDeploy(t, c, dep).Status.Conditions, string(osrmv1alpha1.DeployConditionUpstreamTracking))
	if cond == nil {
		t.Fatalf("UpstreamTracking condition missing, want %s/%s", status, reason)
	}
	if cond.Status != status || cond.Reason != string(reason) {
		t.Errorf("UpstreamTracking = %s/%s, want %s/%s", cond.Status, cond.Reason, status, reason)
	}
	return cond
}

func assertNoUpstreamTracking(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment) {
	t.Helper()
	if cond := meta.FindStatusCondition(getDeploy(t, c, dep).Status.Conditions,
		string(osrmv1alpha1.DeployConditionUpstreamTracking)); cond != nil {
		t.Errorf("UpstreamTracking = %s/%s, want the condition absent", cond.Status, cond.Reason)
	}
}

func assertWakesAt(t *testing.T, res ctrl.Result, at time.Time) {
	t.Helper()
	if got := trackingNow.Add(res.RequeueAfter); !got.Equal(at.Add(100 * time.Millisecond)) {
		t.Errorf("RequeueAfter wakes at %s, want %s plus the slack", got, at)
	}
}

// T1: a new unpinned deployment resolves its first date and builds it.
func TestDeployBootstrapResolvesTheFirstDate(t *testing.T) {
	dep := unitOSRMDeployment()
	dep.Spec.Dataset.SourceDate = ""
	resolver := &stubResolver{date: newerUpstreamDate}

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).WithObjects(dep, wffcStorageClass(), defaultSnapshotClass()).Build()

	if _, err := reconcileDeploy(t, trackingReconciler(c, s, rec, resolver), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if _, ok := ownedDatasetDates(t, c, dep)[newerUpstreamDate]; !ok || resolver.calls != 1 {
		t.Errorf("dataset for %s created = %v after %d calls; want created after one call", newerUpstreamDate, ok, resolver.calls)
	}
	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDatasetNotReady)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonBuildingDataset)
	assertNoUpstreamTracking(t, c, dep)
	if got := getDeploy(t, c, dep).Status.Upgrade.SourceDate; got != newerUpstreamDate {
		t.Errorf("status.upgrade.sourceDate = %q, want %q", got, newerUpstreamDate)
	}
}

// T2: a failed bootstrap is a Ready blocker with nothing built and no
// DatasetUpToDate; a transport error polls, a missing file waits for a spec edit.
func TestDeployBootstrapFailureBlocksReady(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		wantWake time.Duration
	}{
		{"transport error retries", errUpstreamDown, upgrade.RetryInterval},
		{"no dated file waits for a spec edit", upgrade.ErrNoExtractFound, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dep := unitOSRMDeployment()
			dep.Spec.Dataset.SourceDate = ""
			resolver := &stubResolver{err: tc.err}

			s := deployUnitScheme(t)
			rec := events.NewFakeRecorder(10)
			c := deployFakeClientBuilder(s).WithObjects(dep, wffcStorageClass(), defaultSnapshotClass()).Build()

			res, err := reconcileDeploy(t, trackingReconciler(c, s, rec, resolver), dep)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if len(ownedDatasetDates(t, c, dep)) != 0 {
				t.Error("a failed bootstrap created a dataset")
			}
			assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonUpstreamCheckFailed)
			if cond := meta.FindStatusCondition(getDeploy(t, c, dep).Status.Conditions,
				string(osrmv1alpha1.DeployConditionDatasetUpToDate)); cond != nil {
				t.Errorf("DatasetUpToDate = %s/%s, want not written", cond.Status, cond.Reason)
			}
			assertNoServingDeployment(t, c, dep)
			if e := drainEvent(rec); !strings.Contains(e, string(EventUpstreamCheckFailed)) {
				t.Errorf("event = %q, want %s", e, EventUpstreamCheckFailed)
			}
			if res.RequeueAfter != tc.wantWake {
				t.Errorf("RequeueAfter = %s, want %s", res.RequeueAfter, tc.wantWake)
			}
		})
	}
}

// T3: a tick that finds a newer date builds it while the old one keeps serving.
func TestDeployTickBuildsANewerDate(t *testing.T) {
	dep, servedDS, live := trackingFixture()
	resolver := &stubResolver{date: newerUpstreamDate}

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).Build()

	res, err := reconcileDeploy(t, trackingReconciler(c, s, rec, resolver), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	datasets := ownedDatasetDates(t, c, dep)
	if _, ok := datasets[newerUpstreamDate]; !ok || resolver.calls != 1 {
		t.Errorf("dataset for %s created = %v after %d calls; want created after one call", newerUpstreamDate, ok, resolver.calls)
	}
	assertDatasetExists(t, c, servedDS)
	assertDeployReadyTrue(t, c, dep)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonBuildingDataset)
	assertUpstreamTracking(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonTracking)
	tracked := getDeploy(t, c, dep).Status.Upgrade
	if tracked.SourceDate != newerUpstreamDate || !tracked.LastCheckTime.Time.Equal(trackingNow) ||
		!tracked.LastSuccessfulCheckTime.Time.Equal(trackingNow) || !tracked.NextCheckTime.Time.Equal(trackingNextSlot) {
		t.Errorf("status.upgrade = %+v, want %s known, both checks now, next at %s", tracked, newerUpstreamDate, trackingNextSlot)
	}
	assertWakesAt(t, res, trackingNextSlot)
	if e := drainEvent(rec); e != "" {
		t.Errorf("unexpected event %q", e)
	}
}

// T4: a tick that finds the served date changes nothing but the timestamps.
func TestDeployTickWithTheSameDateChangesNothing(t *testing.T) {
	dep, servedDS, live := trackingFixture()
	resolver := &stubResolver{date: servedDS.Spec.SourceDate}

	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).Build()

	if _, err := reconcileDeploy(t, trackingReconciler(c, s, events.NewFakeRecorder(10), resolver), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got := len(ownedDatasetDates(t, c, dep)); got != 1 {
		t.Errorf("%d owned datasets, want only the served one", got)
	}
	assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
	tracked := getDeploy(t, c, dep).Status.Upgrade
	if tracked.SourceDate != servedDS.Spec.SourceDate || !tracked.LastSuccessfulCheckTime.Time.Equal(trackingNow) ||
		!tracked.NextCheckTime.Time.Equal(trackingNextSlot) {
		t.Errorf("status.upgrade = %+v, want the served date kept and the timestamps advanced", tracked)
	}
}

// T5: a due check waits while a rollout is in flight; the anchor is untouched.
func TestDeployDueCheckWaitsForARollout(t *testing.T) {
	dep, servedDS, live := trackingFixture()
	meta.SetStatusCondition(&dep.Status.Conditions, metav1.Condition{
		Type: string(osrmv1alpha1.DeployConditionDatasetUpToDate), Status: metav1.ConditionFalse,
		Reason: string(osrmv1alpha1.DeployReasonRollingOut), ObservedGeneration: 1,
	})
	due := dep.Status.Upgrade.NextCheckTime.Time
	resolver := &stubResolver{date: newerUpstreamDate}

	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).Build()

	if _, err := reconcileDeploy(t, trackingReconciler(c, s, events.NewFakeRecorder(10), resolver), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if resolver.calls != 0 {
		t.Errorf("upstream called %d times during a rollout, want none", resolver.calls)
	}
	if got := getDeploy(t, c, dep).Status.Upgrade.NextCheckTime; !got.Time.Equal(due) {
		t.Errorf("nextCheckTime = %s, want the due slot %s kept", got, due)
	}
	assertUpstreamTracking(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonTracking)
}

// T6: a failed tick leaves serving untouched, reports once, and retries; a pass
// before the retry interval neither checks nor reports again.
func TestDeployTickFailureKeepsServing(t *testing.T) {
	dep, servedDS, live := trackingFixture()
	resolver := &stubResolver{err: errUpstreamDown}

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).Build()
	r := trackingReconciler(c, s, rec, resolver)

	res, err := reconcileDeploy(t, r, dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDeployReadyTrue(t, c, dep)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
	cond := assertUpstreamTracking(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonUpstreamCheckFailed)
	if !strings.Contains(cond.Message, errUpstreamDown.Error()) {
		t.Errorf("message %q should carry the upstream error", cond.Message)
	}
	if e := drainEvent(rec); !strings.Contains(e, string(EventUpstreamCheckFailed)) {
		t.Errorf("event = %q, want %s", e, EventUpstreamCheckFailed)
	}
	if res.RequeueAfter != upgrade.RetryInterval {
		t.Errorf("RequeueAfter = %s, want %s", res.RequeueAfter, upgrade.RetryInterval)
	}

	if _, err := reconcileDeploy(t, r, dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resolver.calls != 1 {
		t.Errorf("upstream called %d times, want the retry to wait for the interval", resolver.calls)
	}
	if e := drainEvent(rec); e != "" {
		t.Errorf("the pass before the retry emitted %q, want nothing", e)
	}
	assertUpstreamTracking(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonUpstreamCheckFailed)
}

// T7: without a schedule the served date never moves and nothing is reported.
func TestDeployFrozenNeverChecks(t *testing.T) {
	dep, servedDS, live := trackingFixture()
	dep.Spec.Upgrade = nil
	dep.Status.Upgrade.NextCheckTime = nil
	resolver := &stubResolver{date: newerUpstreamDate}

	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).Build()

	res, err := reconcileDeploy(t, trackingReconciler(c, s, events.NewFakeRecorder(10), resolver), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if resolver.calls != 0 || res != (ctrl.Result{}) {
		t.Errorf("frozen pass called upstream %d times and returned %+v; want no call, no requeue", resolver.calls, res)
	}
	assertNoUpstreamTracking(t, c, dep)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
}

// T8: a serving edit while tracking rolls in place and never checks upstream.
func TestDeployServingEditWhileTrackingDoesNotCheck(t *testing.T) {
	dep, servedDS, live := trackingFixture()
	dep.Status.Upgrade.NextCheckTime = metaTime(trackingNextSlot)
	dep.Generation = 2
	dep.Spec.Serving.Replicas = new(int32)
	*dep.Spec.Serving.Replicas = 2
	resolver := &stubResolver{date: newerUpstreamDate}

	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).Build()

	if _, err := reconcileDeploy(t, trackingReconciler(c, s, events.NewFakeRecorder(10), resolver), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if resolver.calls != 0 {
		t.Errorf("a serving edit called upstream %d times, want none", resolver.calls)
	}
	if got := *servingDeploymentOf(t, c, dep).Spec.Replicas; got != 2 {
		t.Errorf("serving replicas = %d, want the edit applied in place", got)
	}
	if got := len(ownedDatasetDates(t, c, dep)); got != 1 {
		t.Errorf("%d owned datasets, want only the served one", got)
	}
}

// T19: without a schedule, an edit that is not the schedule leaves an owed check
// owed: the pass runs it and builds the newer date, and nothing is reported.
func TestDeployFrozenSpecEditKeepsAnOwedCheck(t *testing.T) {
	dep, servedDS, live := trackingFixture()
	dep.Spec.Upgrade = nil // frozen; the due anchor is a check still owed
	dep.Generation = 2     // spec.serving.replicas was edited, the schedule was not
	dep.Spec.Serving.Replicas = new(int32)
	*dep.Spec.Serving.Replicas = 2
	resolver := &stubResolver{date: newerUpstreamDate}

	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).Build()

	if _, err := reconcileDeploy(t, trackingReconciler(c, s, events.NewFakeRecorder(10), resolver), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if _, ok := ownedDatasetDates(t, c, dep)[newerUpstreamDate]; !ok || resolver.calls != 1 {
		t.Errorf("dataset for %s created = %v after %d calls; want created after one call",
			newerUpstreamDate, ok, resolver.calls)
	}
	tracked := getDeploy(t, c, dep).Status.Upgrade
	if tracked.SourceDate != newerUpstreamDate || tracked.NextCheckTime != nil {
		t.Errorf("status.upgrade = %+v, want %s known and the anchor consumed", tracked, newerUpstreamDate)
	}
	assertNoUpstreamTracking(t, c, dep)
}

// T18: a tick that moves the target also sweeps a terminally failed non-target dataset.
func TestDeployTickCollectsAFailedNonTargetDataset(t *testing.T) {
	dep, servedDS, live := trackingFixture()
	failed := ownedDatasetWithSourceDate(dep, "260901")
	for _, c := range []struct {
		typ    osrmv1alpha1.OSRMDatasetConditionName
		status metav1.ConditionStatus
	}{{osrmv1alpha1.ConditionReady, metav1.ConditionFalse}, {osrmv1alpha1.ConditionFinished, metav1.ConditionTrue}} {
		meta.SetStatusCondition(&failed.Status.Conditions, metav1.Condition{
			Type: string(c.typ), Status: c.status,
			Reason: string(osrmv1alpha1.ReasonSourceNotFound), Message: "upstream 404",
		})
	}
	resolver := &stubResolver{date: newestDate}

	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, failed, live).Build()

	if _, err := reconcileDeploy(t, trackingReconciler(c, s, events.NewFakeRecorder(10), resolver), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDatasetGone(t, c, failed)
	assertDatasetExists(t, c, servedDS)
	if _, ok := ownedDatasetDates(t, c, dep)[newestDate]; !ok {
		t.Errorf("dataset for %s was not created", newestDate)
	}
	assertDeployReadyTrue(t, c, dep)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonBuildingDataset)
	assertUpstreamTracking(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonTracking)
}

// A pass inside the bootstrap retry window neither probes again nor repeats the
// event; the persisted Ready message is kept.
func TestDeployBootstrapRetryWaitsForTheInterval(t *testing.T) {
	dep := unitOSRMDeployment()
	dep.Spec.Dataset.SourceDate = ""
	resolver := &stubResolver{err: errUpstreamDown}

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).WithObjects(dep, wffcStorageClass(), defaultSnapshotClass()).Build()
	r := trackingReconciler(c, s, rec, resolver)

	if _, err := reconcileDeploy(t, r, dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	drainEvent(rec)
	first := deployReadyCondition(t, c, dep).Message

	res, err := reconcileDeploy(t, r, dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resolver.calls != 1 {
		t.Errorf("upstream called %d times, want the retry to wait for the interval", resolver.calls)
	}
	if e := drainEvent(rec); e != "" {
		t.Errorf("the waiting pass emitted %q, want nothing", e)
	}
	if got := deployReadyCondition(t, c, dep); got.Reason != string(osrmv1alpha1.DeployReasonUpstreamCheckFailed) || got.Message != first {
		t.Errorf("Ready = %s: %q, want UpstreamCheckFailed with the first message %q kept", got.Reason, got.Message, first)
	}
	if res.RequeueAfter != upgrade.RetryInterval {
		t.Errorf("RequeueAfter = %s, want %s", res.RequeueAfter, upgrade.RetryInterval)
	}
}

// Rows of the scheduled-upgrade contract that change what the deployment tracks:
// an engine bump, pinning and unpinning, a persisted swap verdict, the requeue,
// and resources from before scheduled upgrades. The tick rows themselves are in the
// section above.

// T9: an engine bump on an unpinned deployment resolves first and builds the
// newest date on the new engine; a pinned one rebuilds its pin with no check.
func TestDeployEngineBumpResolvesFirstWhenUnpinned(t *testing.T) {
	t.Run("unpinned", func(t *testing.T) {
		dep, servedDS, live := trackingFixture()
		dep.Status.Upgrade.NextCheckTime = metaTime(trackingNextSlot)
		dep.Generation = 2
		dep.Spec.Dataset.BackendVersion = editedBackendVersion
		resolver := &stubResolver{date: newerUpstreamDate}

		s := deployUnitScheme(t)
		c := deployFakeClientBuilder(s).
			WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).Build()

		if _, err := reconcileDeploy(t, trackingReconciler(c, s, events.NewFakeRecorder(10), resolver), dep); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		ds, ok := ownedDatasetDates(t, c, dep)[newerUpstreamDate]
		if !ok || ds.Spec.BackendVersion != editedBackendVersion || resolver.calls != 1 {
			t.Errorf("dataset for %s on %s created = %v after %d calls; want created after one call",
				newerUpstreamDate, editedBackendVersion, ok, resolver.calls)
		}
		assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonBuildingDataset)
	})
	t.Run("pinned with a schedule", func(t *testing.T) {
		dep := unitOSRMDeployment()
		servedDS := builtDataset(dep)
		live := liveServingDeployment(dep, servedDS, 1, rolledOutStatus())
		markServed(dep, servedDS)
		dep.Spec.Upgrade = &osrmv1alpha1.UpgradeSpec{Schedule: dailySchedule}
		dep.Generation = 2
		dep.Spec.Dataset.BackendVersion = editedBackendVersion
		resolver := &stubResolver{date: newerUpstreamDate}

		s := deployUnitScheme(t)
		c := deployFakeClientBuilder(s).
			WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).Build()

		if _, err := reconcileDeploy(t, trackingReconciler(c, s, events.NewFakeRecorder(10), resolver), dep); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if resolver.calls != 0 {
			t.Errorf("pinned engine bump called upstream %d times, want none", resolver.calls)
		}
		rebuilt := ownedDataset(dep)
		if rebuilt.Name == servedDS.Name {
			t.Fatal("the engine bump did not change the target dataset name")
		}
		assertDatasetExists(t, c, rebuilt)
		assertUpstreamTracking(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonPinned)
	})
}

// T10: pinning clears the tracking state and builds the pin; unpinning seeds the
// served date with no network call and arms the next slot.
func TestDeployPinAndUnpin(t *testing.T) {
	t.Run("pin", func(t *testing.T) {
		dep, servedDS, live := trackingFixture()
		dep.Generation = 2
		dep.Spec.Dataset.SourceDate = editedSourceDate
		resolver := &stubResolver{date: newerUpstreamDate}

		s := deployUnitScheme(t)
		c := deployFakeClientBuilder(s).
			WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).Build()

		if _, err := reconcileDeploy(t, trackingReconciler(c, s, events.NewFakeRecorder(10), resolver), dep); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if got := getDeploy(t, c, dep).Status.Upgrade; got != (osrmv1alpha1.UpgradeStatus{}) || resolver.calls != 0 {
			t.Errorf("status.upgrade = %+v after %d calls, want cleared with no call", got, resolver.calls)
		}
		assertUpstreamTracking(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonPinned)
		if _, ok := ownedDatasetDates(t, c, dep)[editedSourceDate]; !ok {
			t.Errorf("dataset for the pin %s was not created", editedSourceDate)
		}
	})
	t.Run("unpin", func(t *testing.T) {
		dep := unitOSRMDeployment()
		servedDS := builtDataset(dep)
		live := liveServingDeployment(dep, servedDS, 1, rolledOutStatus())
		markServed(dep, servedDS)
		dep.Generation = 2
		dep.Spec.Dataset.SourceDate = ""
		dep.Spec.Upgrade = &osrmv1alpha1.UpgradeSpec{Schedule: dailySchedule}
		resolver := &stubResolver{date: newerUpstreamDate}

		s := deployUnitScheme(t)
		c := deployFakeClientBuilder(s).
			WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).Build()

		res, err := reconcileDeploy(t, trackingReconciler(c, s, events.NewFakeRecorder(10), resolver), dep)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		tracked := getDeploy(t, c, dep).Status.Upgrade
		if tracked.SourceDate != servedDS.Spec.SourceDate || resolver.calls != 0 {
			t.Errorf("status.upgrade.sourceDate = %q after %d calls, want the served date with no call", tracked.SourceDate, resolver.calls)
		}
		if tracked.NextCheckTime == nil || !tracked.NextCheckTime.Time.Equal(trackingNextSlot) {
			t.Errorf("nextCheckTime = %v, want %s", tracked.NextCheckTime, trackingNextSlot)
		}
		assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
		assertUpstreamTracking(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonTracking)
		assertWakesAt(t, res, trackingNextSlot)
	})
}

// failedSwapTrackingFixture is trackingFixture after a swap to a built target B
// (the tracked date) was given up on: SwapFailed persisted, naming B.
func failedSwapTrackingFixture() (dep *osrmv1alpha1.OSRMDeployment, servedDS, targetDS *osrmv1alpha1.OSRMDataset,
	live *appsv1.Deployment) {
	dep, servedDS, live = trackingFixture()
	dep.Status.Upgrade.SourceDate = newerUpstreamDate
	targetDS = builtDatasetForDate(dep, newerUpstreamDate)
	markSwapFailed(dep)
	dep.Status.ObservedGeneration = dep.Generation
	return dep, servedDS, targetDS, live
}

// T11: a tick that resolves the failed date keeps the failed swap; a newer date
// ends it through the ordinary BuildingDataset write.
func TestDeployTickAndAPersistedSwapVerdict(t *testing.T) {
	t.Run("same date keeps the failed swap", func(t *testing.T) {
		dep, servedDS, targetDS, live := failedSwapTrackingFixture()
		resolver := &stubResolver{date: newerUpstreamDate}

		s := deployUnitScheme(t)
		c := deployFakeClientBuilder(s).
			WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, targetDS, live).Build()

		if _, err := reconcileDeploy(t, trackingReconciler(c, s, events.NewFakeRecorder(10), resolver), dep); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if resolver.calls != 1 {
			t.Fatalf("upstream called %d times, want the due check to run", resolver.calls)
		}
		assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonSwapFailed)
		if got := servingSnapshotRef(t, c, dep); got != snapshot.GetSnapshotName(servedDS.Name) {
			t.Errorf("serving template restores %q, want the served dataset kept", got)
		}
	})
	t.Run("newer date builds and releases", func(t *testing.T) {
		dep, servedDS, targetDS, live := failedSwapTrackingFixture()
		resolver := &stubResolver{date: newestDate}

		s := deployUnitScheme(t)
		c := deployFakeClientBuilder(s).
			WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, targetDS, live).Build()

		if _, err := reconcileDeploy(t, trackingReconciler(c, s, events.NewFakeRecorder(10), resolver), dep); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if _, ok := ownedDatasetDates(t, c, dep)[newestDate]; !ok {
			t.Errorf("dataset for %s was not created", newestDate)
		}
		assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonBuildingDataset)
	})
}

// T17: a tick that lands on an already built dataset is not judged by the old
// failed swap, which names another dataset: it rolls out.
func TestDeployTickToABuiltDatasetReleasesTheVerdict(t *testing.T) {
	dep, servedDS, failedTargetDS, live := failedSwapTrackingFixture()
	// The repoint is about to happen: no replica runs the new template yet.
	live.Status.UpdatedReplicas = 0
	newest := builtDatasetForDate(dep, newestDate)
	resolver := &stubResolver{date: newestDate}

	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, failedTargetDS, newest, live).Build()

	if _, err := reconcileDeploy(t, trackingReconciler(c, s, events.NewFakeRecorder(10), resolver), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonRollingOut)
	if got := servingSnapshotRef(t, c, dep); got != snapshot.GetSnapshotName(newest.Name) {
		t.Errorf("serving template restores %q, want the newest dataset %q", got, newest.Name)
	}
}

// T12: a pinned deployment with a schedule reports Pinned and never checks.
func TestDeployPinnedWithAScheduleIsInert(t *testing.T) {
	dep := unitOSRMDeployment()
	servedDS := builtDataset(dep)
	live := liveServingDeployment(dep, servedDS, 1, rolledOutStatus())
	markServed(dep, servedDS)
	dep.Spec.Upgrade = &osrmv1alpha1.UpgradeSpec{Schedule: dailySchedule}
	resolver := &stubResolver{date: newerUpstreamDate}

	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).Build()

	res, err := reconcileDeploy(t, trackingReconciler(c, s, events.NewFakeRecorder(10), resolver), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if resolver.calls != 0 || res != (ctrl.Result{}) {
		t.Errorf("pinned pass called upstream %d times and returned %+v; want no call, no requeue", resolver.calls, res)
	}
	assertUpstreamTracking(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonPinned)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
}

// T13: a schedule with no slot reports InvalidSchedule once and arms nothing.
func TestDeployInvalidScheduleArmsNothing(t *testing.T) {
	dep, servedDS, live := trackingFixture()
	dep.Spec.Upgrade.Schedule = "0 0 31 2 *"
	dep.Status.Upgrade.NextCheckTime = nil
	resolver := &stubResolver{date: newerUpstreamDate}

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).Build()
	r := trackingReconciler(c, s, rec, resolver)

	res, err := reconcileDeploy(t, r, dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertUpstreamTracking(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonInvalidSchedule)
	if e := drainEvent(rec); !strings.Contains(e, string(EventInvalidUpgradeSchedule)) {
		t.Errorf("event = %q, want %s", e, EventInvalidUpgradeSchedule)
	}
	if got := getDeploy(t, c, dep).Status.Upgrade.NextCheckTime; got != nil || resolver.calls != 0 || res != (ctrl.Result{}) {
		t.Errorf("armed %v, %d calls, result %+v; want nothing armed, no call, no requeue", got, resolver.calls, res)
	}

	if _, err := reconcileDeploy(t, r, dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if e := drainEvent(rec); e != "" {
		t.Errorf("a second pass with the same invalid schedule emitted %q, want nothing", e)
	}
}

// T14: the requeue is the earliest of the blocker poll and the schedule wake.
func TestDeployRequeueTakesTheEarliestWake(t *testing.T) {
	for _, tc := range []struct {
		name     string
		next     time.Time
		wantWake time.Duration
	}{
		{"schedule sooner than the poll", trackingNow.Add(2 * time.Minute), 2*time.Minute + 100*time.Millisecond},
		{"poll sooner than the schedule", trackingNow.Add(24 * time.Hour), blockedPollInterval},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dep, servedDS, targetDS, live := failedSwapTrackingFixture()
			dep.Status.Upgrade.NextCheckTime = metaTime(tc.next)
			resolver := &stubResolver{date: newerUpstreamDate}

			s := deployUnitScheme(t)
			c := deployFakeClientBuilder(s).
				WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, targetDS, live).Build()

			res, err := reconcileDeploy(t, trackingReconciler(c, s, events.NewFakeRecorder(10), resolver), dep)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if res.RequeueAfter != tc.wantWake {
				t.Errorf("RequeueAfter = %s, want %s", res.RequeueAfter, tc.wantWake)
			}
		})
	}
}

// T15: a pinned resource from before scheduled upgrades is untouched: a second
// pass writes the same status, sends nothing upstream, and records no tracking.
func TestDeployPinnedResourceIsUntouchedByTracking(t *testing.T) {
	dep := unitOSRMDeployment()
	servedDS := builtDataset(dep)
	live := liveServingDeployment(dep, servedDS, 1, rolledOutStatus())
	markServed(dep, servedDS)
	resolver := &stubResolver{err: errUpstreamDown}

	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).Build()
	r := trackingReconciler(c, s, events.NewFakeRecorder(10), resolver)

	if _, err := reconcileDeploy(t, r, dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	before := getDeploy(t, c, dep).Status
	if _, err := reconcileDeploy(t, r, dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	after := getDeploy(t, c, dep).Status

	if !reflect.DeepEqual(before, after) {
		t.Errorf("status changed between passes:\nbefore %+v\nafter  %+v", before, after)
	}
	if after.Upgrade != (osrmv1alpha1.UpgradeStatus{}) || resolver.calls != 0 {
		t.Errorf("status.upgrade = %+v after %d calls, want absent with no call", after.Upgrade, resolver.calls)
	}
	assertNoUpstreamTracking(t, c, dep)
}

// T16: a tracked date below the served date is rewritten to the served date and
// builds nothing.
func TestDeployTrackedDateBelowServedIsRewritten(t *testing.T) {
	dep, servedDS, live := trackingFixture()
	dep.Status.Upgrade.SourceDate = olderTrackedDate
	dep.Status.Upgrade.NextCheckTime = metaTime(trackingNextSlot)
	resolver := &stubResolver{date: newerUpstreamDate}

	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).Build()

	if _, err := reconcileDeploy(t, trackingReconciler(c, s, events.NewFakeRecorder(10), resolver), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got := getDeploy(t, c, dep).Status.Upgrade.SourceDate; got != servedDS.Spec.SourceDate || resolver.calls != 0 {
		t.Errorf("status.upgrade.sourceDate = %q after %d calls, want the served date with no call", got, resolver.calls)
	}
	if got := len(ownedDatasetDates(t, c, dep)); got != 1 {
		t.Errorf("%d owned datasets, want only the served one", got)
	}
	assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
}

// The scaffolding the specs that need a real watch share. Recovering an owned resource
// someone deleted cannot be tested by calling Reconcile — it is the watch that has to
// notice — so those specs run the controller the way cmd/main.go wires it, against the
// API server.

// startDeploymentManager starts the OSRMDeployment controller with its watches and
// stops it when the spec ends. Controller-name validation is skipped because it is
// process-wide: every spec that starts a manager registers the same controller name,
// so the second one to run would be refused, in whichever order the suite runs them.
func startDeploymentManager() {
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:     k8sClient.Scheme(),
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: runtimeconfig.Controller{SkipNameValidation: ptr.To(true)},
	})
	Expect(err).NotTo(HaveOccurred())

	reconciler := &OSRMDeploymentReconciler{
		Client:         mgr.GetClient(),
		APIReader:      mgr.GetAPIReader(),
		DatasetHandler: dataset.New(mgr.GetClient(), mgr.GetScheme()),
		ServingHandler: serving.New(mgr.GetClient(), mgr.GetAPIReader(), clocktesting.NewFakeClock(trackingNow)),
		UpgradeHandler: upgrade.New(&stubResolver{err: errUpstreamDown},
			clocktesting.NewFakeClock(trackingNow)),
		Recorder: events.NewFakeRecorder(100),
		Metrics:  metrics.New(prometheus.NewRegistry()),
		Clock:    clocktesting.NewFakeClock(trackingNow),
	}
	Expect(reconciler.SetupWithManager(mgr)).To(Succeed())

	mgrCtx, stopManager := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		defer GinkgoRecover()
		Expect(mgr.Start(mgrCtx)).To(Succeed())
	}()
	DeferCleanup(func() {
		stopManager()
		Eventually(stopped, time.Minute).Should(BeClosed())
	})
	Expect(mgr.GetCache().WaitForCacheSync(mgrCtx)).To(BeTrue())
}

// seedServableDeployment creates what a serving pass needs: the storage
// prerequisites, the deployment itself, and its target dataset already built. owned
// names the resources the spec expects the operator to create, so they are cleaned up
// beside the seeded ones.
func seedServableDeployment(dep *osrmv1alpha1.OSRMDeployment, owned ...client.Object) {
	bindWhenScheduled := storagev1.VolumeBindingWaitForFirstConsumer
	storageClass := &storagev1.StorageClass{
		ObjectMeta:        metav1.ObjectMeta{Name: dep.Spec.Storage.StorageClassName},
		Provisioner:       testCSIDriver,
		VolumeBindingMode: &bindWhenScheduled,
	}
	Expect(k8sClient.Create(ctx, storageClass)).To(Succeed())
	snapshotClass := defaultSnapshotClass()
	Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, snapshotClass))).To(Succeed())

	Expect(k8sClient.Create(ctx, dep)).To(Succeed())

	// Built after the deployment exists, so its owner reference carries the UID the
	// ownership checks compare against.
	ds := builtDataset(dep)
	built := ds.Status.DeepCopy()
	Expect(k8sClient.Create(ctx, ds)).To(Succeed())
	ds.Status = *built
	Expect(k8sClient.Status().Update(ctx, ds)).To(Succeed())

	DeferCleanup(func() {
		cleanup := []client.Object{
			dep, ds, storageClass, snapshotClass,
			&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
				Name: serving.GetServingName(dep), Namespace: dep.Namespace}},
			&corev1.Service{ObjectMeta: metav1.ObjectMeta{
				Name: serving.GetServiceName(dep), Namespace: dep.Namespace}},
		}
		for _, obj := range append(cleanup, owned...) {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
		}
	})
}

// quiesceDeployment waits until the operator stops writing to the deployment, so that
// anything happening after it was almost certainly woken by what the spec does next.
// Without it a pass still settling could recreate an object the spec just deleted, and
// the spec would pass with no watch at all.
//
// A still resourceVersion is strong evidence rather than proof: an owned-object event
// enqueues a pass for the owner key without touching the deployment, so a queued pass
// is invisible here. The watch specs were therefore measured, not assumed — each was
// run 20 times with its Owns(...) removed and failed 20/20, so in practice nothing
// else wakes a pass once this returns. To re-measure: drop the Owns(...) line for the
// kind under test and run
// `go test ./internal/controller/ -run TestControllers -count=1 -args -ginkgo.focus=recreate`.
func quiesceDeployment(dep *osrmv1alpha1.OSRMDeployment) {
	// Wait until the object exists and has been through a pass at all.
	Eventually(func() string {
		fetched := &osrmv1alpha1.OSRMDeployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dep), fetched)).To(Succeed())
		return fetched.ResourceVersion
	}, 30*time.Second, 200*time.Millisecond).ShouldNot(BeEmpty())

	// Then wait for the controller itself to go idle. A settled resourceVersion is not
	// enough: an event on an owned object enqueues a pass that writes nothing to the CR,
	// so the CR can look still while work is queued — and a pass landing after the
	// delete below would recreate the object and let a watch spec pass with no watch at
	// all.
	//
	// Three readings, because no one of them is sufficient. The reconcile counter only
	// moves when a pass RETURNS, so a pass already running is invisible to it for its
	// whole duration; active workers catch exactly that. Queue depth catches work that
	// has been enqueued but not yet picked up. And the counter has to hold still for a
	// window wide enough that a pass starting right after the readings would have been
	// seen. All three come from controller-runtime's own registry, and the manager under
	// test shares this process, so these are its live numbers rather than a proxy.
	Eventually(func(g Gomega) {
		g.Expect(deploymentActiveWorkers()).To(BeZero(), "a reconcile is still running")
		g.Expect(deploymentQueueDepth()).To(BeZero(), "work is still queued")
		before := deploymentReconcileCount()
		g.Consistently(func() float64 {
			return deploymentReconcileCount() + deploymentActiveWorkers() + deploymentQueueDepth()
		}, 3*time.Second, 200*time.Millisecond).Should(Equal(before))
	}, 60*time.Second, time.Second).Should(Succeed())
}

// deploymentReconcileCount is how many passes the OSRMDeployment controller has
// finished, summed over result labels.
func deploymentReconcileCount() float64 {
	return deploymentMetric("controller_runtime_reconcile_total")
}

// deploymentActiveWorkers is how many passes are running right now. The reconcile
// counter cannot see these: it only moves when a pass returns.
func deploymentActiveWorkers() float64 {
	return deploymentMetric("controller_runtime_active_workers")
}

// deploymentQueueDepth is how many items are waiting to be picked up, summed over the
// queue's priority bands.
func deploymentQueueDepth() float64 {
	return deploymentMetric("workqueue_depth")
}

// deploymentMetric sums every sample of name that carries controller=osrmdeployment,
// whether it is a counter or a gauge.
func deploymentMetric(name string) float64 {
	families, err := ctrlmetrics.Registry.Gather()
	Expect(err).NotTo(HaveOccurred())
	total := 0.0
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() != "controller" || label.GetValue() != "osrmdeployment" {
					continue
				}
				total += metric.GetCounter().GetValue() + metric.GetGauge().GetValue()
			}
		}
	}
	return total
}

// The status half of the scale subresource is the operator's to maintain, so these
// specs run real reconcile passes against the API server and read the result back
// through the subresource. The schema rules for the same fields are validated in
// osrmdeployment_api_test.go.
var _ = Describe("OSRMDeployment Controller", func() {
	Context("Scale subresource status", func() {
		ctx := context.Background()

		// seedServingPrerequisites creates what a serving pass needs from the cluster
		// and removes it again when the spec ends, the serving Deployment and Service
		// the pass itself creates included. The StorageClass name comes from the
		// deployment: a per-spec name keeps this from satisfying the specs that expect
		// no StorageClass to exist, since the kind is cluster-scoped.
		seedServingPrerequisites := func(dep *osrmv1alpha1.OSRMDeployment) {
			bindWhenScheduled := storagev1.VolumeBindingWaitForFirstConsumer
			storageClass := &storagev1.StorageClass{
				ObjectMeta:        metav1.ObjectMeta{Name: dep.Spec.Storage.StorageClassName},
				Provisioner:       testCSIDriver,
				VolumeBindingMode: &bindWhenScheduled,
			}
			Expect(k8sClient.Create(ctx, storageClass)).To(Succeed())
			snapshotClass := defaultSnapshotClass()
			Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, snapshotClass))).To(Succeed())

			DeferCleanup(func() {
				for _, obj := range []client.Object{
					storageClass, snapshotClass,
					&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
						Name: serving.GetServingName(dep), Namespace: dep.Namespace}},
					&corev1.Service{ObjectMeta: metav1.ObjectMeta{
						Name: serving.GetServiceName(dep), Namespace: dep.Namespace}},
				} {
					Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
				}
			})
		}

		// seedBuiltDataset creates the deployment's target dataset, already built, so
		// a pass has something to serve.
		seedBuiltDataset := func(dep *osrmv1alpha1.OSRMDeployment) {
			// builtDataset keeps its conditions in status, which Create drops and the
			// create response then clears locally, so they are kept aside and written
			// through the status subresource.
			ds := builtDataset(dep)
			built := ds.Status.DeepCopy()
			Expect(k8sClient.Create(ctx, ds)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, ds))).To(Succeed())
			})
			ds.Status = *built
			Expect(k8sClient.Status().Update(ctx, ds)).To(Succeed())
		}

		reconcileOnce := func(dep *osrmv1alpha1.OSRMDeployment) {
			_, err := newEnvtestDeployReconciler().Reconcile(ctx, reconcile.Request{
				NamespacedName: client.ObjectKeyFromObject(dep),
			})
			Expect(err).NotTo(HaveOccurred())
		}

		// P7: `kubectl scale osrmdeployment` writes the same field an autoscaler does,
		// and what it reads back has to be the live pod count.
		It("should report the live replica count through the subresource after a scale write", func() {
			deployment := newDeployment("scale-live-count")
			deployment.Spec.Storage.StorageClassName = "scale-live-count-sc"
			seedServingPrerequisites(deployment)
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			})
			generationAtCreate := deployment.Generation
			seedBuiltDataset(deployment)

			reconcileOnce(deployment)

			servingKey := client.ObjectKey{
				Name: serving.GetServingName(deployment), Namespace: deployment.Namespace,
			}
			servingDeploy := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, servingKey, servingDeploy)).To(Succeed())
			// No Deployment controller runs in envtest, so the live pod count is
			// seeded here. It is deliberately not the count the scale write asks for:
			// the desired count must not be able to stand in for the live one.
			servingDeploy.Status.Replicas = 4
			Expect(k8sClient.Status().Update(ctx, servingDeploy)).To(Succeed())

			scale := &autoscalingv1.Scale{}
			Expect(k8sClient.SubResource("scale").Get(ctx, deployment, scale)).To(Succeed())
			scale.Spec.Replicas = 5
			Expect(k8sClient.SubResource("scale").Update(ctx, deployment,
				client.WithSubResourceBody(scale))).To(Succeed())

			reconcileOnce(deployment)

			Expect(k8sClient.SubResource("scale").Get(ctx, deployment, scale)).To(Succeed())
			Expect(scale.Spec.Replicas).To(Equal(int32(5)))
			Expect(scale.Status.Replicas).To(Equal(int32(4)), "the pods that exist, not the five asked for")
			Expect(scale.Status.Selector).To(Equal("osrm.juliorenner/deployment=scale-live-count"))

			fetched := &osrmv1alpha1.OSRMDeployment{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), fetched)).To(Succeed())
			Expect(fetched.Generation).To(BeNumerically(">", generationAtCreate),
				"a scale write changes the spec, so it moves the generation")
			Expect(k8sClient.Get(ctx, servingKey, servingDeploy)).To(Succeed())
			Expect(serving.DesiredReplicas(servingDeploy)).To(Equal(int32(5)),
				"the operator asserts the scaled count on the serving Deployment")
		})
	})
})

// An operator from before the probe fields wrote the startup probe as 2 s x 1200 with
// no timeoutSeconds, which the API server stores as its default of 1. Pinning
// startup.failureThreshold to 1200 before the upgrade must then leave the serving
// Deployment's spec as it is, so no serving pod rolls. Only a real API server
// defaults the missing timeout, so this runs on envtest.
var _ = Describe("OSRMDeployment Controller", func() {
	Context("Operator upgrade over a serving Deployment from before the probe fields", func() {
		// The operator's frozen server-side-apply field manager (ADR-0011).
		const servingFieldManager = "osrm-operator-serving"

		// applyOldShapeTemplate applies the serving Deployment the way the operator
		// before the probe fields did: startup threshold 1200 and no timeoutSeconds.
		applyOldShapeTemplate := func(dep *osrmv1alpha1.OSRMDeployment) {
			ds := &osrmv1alpha1.OSRMDataset{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(builtDataset(dep)), ds)).To(Succeed())
			old := dep.DeepCopy()
			old.Spec.Serving.Probes = osrmv1alpha1.ServingProbesSpec{}
			payload, err := serving.BuildServingDeployment(old, ds)
			Expect(err).NotTo(HaveOccurred())
			startup := payload.Spec.Template.Spec.Containers[0].StartupProbe
			startup.WithFailureThreshold(1200).TimeoutSeconds = nil
			payload.Spec.WithProgressDeadlineSeconds(2700)
			Expect(k8sClient.Apply(ctx, payload, client.FieldOwner(servingFieldManager),
				client.ForceOwnership)).To(Succeed())
		}

		servingDeploymentOf := func(dep *osrmv1alpha1.OSRMDeployment) *appsv1.Deployment {
			live := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{
				Name: serving.GetServingName(dep), Namespace: dep.Namespace}, live)).To(Succeed())
			return live
		}

		for _, row := range []struct {
			name          string
			startup       *osrmv1alpha1.ServingProbeSpec
			wantThreshold int32
			wantRoll      bool
		}{
			{name: "the startup threshold pinned to 1200: the spec does not move",
				startup:       &osrmv1alpha1.ServingProbeSpec{FailureThreshold: ptr.To[int32](1200)},
				wantThreshold: 1200},
			{name: "the startup default: the template changes, so the pods roll",
				wantThreshold: 450, wantRoll: true},
		} {
			It("should reconcile a serving Deployment with "+row.name, func() {
				name := "upgrade-pinned"
				if row.startup == nil {
					name = "upgrade-default"
				}
				deployment := newDeployment(name)
				deployment.Spec.Storage.StorageClassName = name + "-sc"
				deployment.Spec.Serving.Probes.Startup = row.startup
				seedServableDeployment(deployment)
				applyOldShapeTemplate(deployment)
				before := servingDeploymentOf(deployment)
				Expect(before.Spec.Template.Spec.Containers[0].StartupProbe.TimeoutSeconds).To(Equal(int32(1)),
					"the API server defaults the missing timeout")

				_, err := newEnvtestDeployReconciler().Reconcile(ctx, reconcile.Request{
					NamespacedName: client.ObjectKeyFromObject(deployment),
				})
				Expect(err).NotTo(HaveOccurred())

				after := servingDeploymentOf(deployment)
				if row.wantRoll {
					Expect(after.Generation).To(BeNumerically(">", before.Generation))
				} else {
					Expect(after.Generation).To(Equal(before.Generation))
				}
				Expect(after.Spec.Template.Spec.Containers[0].StartupProbe.FailureThreshold).To(
					Equal(row.wantThreshold))
			})
		}
	})
})

// Recovering an owned autoscaler someone deleted is the one behaviour that cannot be
// tested by calling Reconcile: it is the watch that has to notice, so this spec runs a
// real manager against the API server. A pinned deployment's steady state requeues
// after nothing at all — the upgrade step returns no wake for a pinned date and the
// blocker poll is zero while the target is ready — so if the deletion does not wake a
// pass, no later pass comes along to repair it.
var _ = Describe("OSRMDeployment Controller", func() {
	Context("Owned autoscaler recovery", func() {
		autoscalerKey := func(dep *osrmv1alpha1.OSRMDeployment) client.ObjectKey {
			return client.ObjectKey{
				Name: serving.GetAutoscalerName(dep), Namespace: dep.Namespace,
			}
		}

		// An autoscaler the operator owns is recreated after someone — a
		// person, or a pruning GitOps sync — deletes it. Nothing but the watch can
		// deliver this, which is why the spec runs a manager instead of calling
		// Reconcile. With Owns(HorizontalPodAutoscaler) removed from
		// SetupWithManager it fails: the deletion wakes no pass, and a pinned
		// deployment that is already serving has no requeue to fall back on.
		It("should recreate an owned autoscaler that was deleted", func() {
			deployment := newDeployment("autoscaler-recreate")
			deployment.Spec.Storage.StorageClassName = "autoscaler-recreate-sc"
			// Autoscaling needs a CPU request to be admitted at all: the target is a
			// percentage of it.
			deployment.Spec.Serving = osrmv1alpha1.ServingSpec{
				Autoscaling: &osrmv1alpha1.AutoscalingSpec{MinReplicas: 2, MaxReplicas: 10},
				Resources: &osrmv1alpha1.ComputeResources{
					Requests: &osrmv1alpha1.ComputeQuantities{CPU: ptr.To(resource.MustParse("2"))},
				},
			}

			startDeploymentManager()
			seedServableDeployment(deployment,
				&autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: metav1.ObjectMeta{
					Name: serving.GetAutoscalerName(deployment), Namespace: deployment.Namespace}})

			created := &autoscalingv2.HorizontalPodAutoscaler{}
			Eventually(func() error {
				return k8sClient.Get(ctx, autoscalerKey(deployment), created)
			}, 30*time.Second, 200*time.Millisecond).Should(Succeed(),
				"the operator should create the autoscaler for a servable deployment")
			Expect(created.Spec.ScaleTargetRef.Kind).To(Equal("OSRMDeployment"))

			quiesceDeployment(deployment)
			Expect(k8sClient.Delete(ctx, created)).To(Succeed())
			recreated := &autoscalingv2.HorizontalPodAutoscaler{}
			Eventually(func() error {
				return k8sClient.Get(ctx, autoscalerKey(deployment), recreated)
			}, 30*time.Second, 200*time.Millisecond).Should(Succeed(),
				"deleting the owned autoscaler must wake a pass that puts it back")
			Expect(recreated.UID).NotTo(Equal(created.UID),
				"a new object, not the one the spec deleted: the differing UID is what rules "+
					"out a Get that simply never failed")
			Expect(metav1.IsControlledBy(recreated, deployment)).To(BeTrue())
			Expect(ptr.Deref(recreated.Spec.MinReplicas, 0)).To(Equal(int32(2)))
		})
	})
})

// Recovering an owned disruption budget someone deleted is the one behaviour that
// cannot be tested by calling Reconcile: it is the watch that has to notice, so this
// spec runs a real manager against the API server. A pinned deployment's steady state
// requeues after nothing at all — the upgrade step returns no wake for a pinned date
// and the blocker poll is zero while the target is ready — so if the deletion does not
// wake a pass, the deployment loses its disruption protection for good.
var _ = Describe("OSRMDeployment Controller", func() {
	Context("Owned disruption budget recovery", func() {
		budgetKey := func(dep *osrmv1alpha1.OSRMDeployment) client.ObjectKey {
			return client.ObjectKey{
				Name: serving.GetDisruptionBudgetName(dep), Namespace: dep.Namespace,
			}
		}

		// A budget the operator owns is recreated after someone — a person,
		// or a pruning GitOps sync — deletes it. Nothing but the watch can deliver
		// this, which is why the spec runs a manager instead of calling Reconcile.
		// With Owns(PodDisruptionBudget) removed from SetupWithManager it fails: the
		// deletion wakes no pass, and a pinned deployment that is already serving has
		// no requeue to fall back on, so the serving pods would stay unprotected
		// until something unrelated happened to trigger a reconcile.
		It("should recreate an owned disruption budget that was deleted", func() {
			deployment := newDeployment("budget-recreate")
			deployment.Spec.Storage.StorageClassName = "budget-recreate-sc"
			// minAvailable has to stay below the pod count floor to be admitted at
			// all: a budget that holds every pod blocks node drains for good.
			deployment.Spec.Serving = osrmv1alpha1.ServingSpec{
				Replicas: ptr.To(int32(3)),
				DisruptionBudget: &osrmv1alpha1.DisruptionBudgetSpec{
					MinAvailable: ptr.To(intstr.FromInt32(1)),
				},
			}

			startDeploymentManager()
			seedServableDeployment(deployment,
				&policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{
					Name: serving.GetDisruptionBudgetName(deployment), Namespace: deployment.Namespace}})

			created := &policyv1.PodDisruptionBudget{}
			Eventually(func() error {
				return k8sClient.Get(ctx, budgetKey(deployment), created)
			}, 30*time.Second, 200*time.Millisecond).Should(Succeed(),
				"the operator should create the disruption budget for a servable deployment")
			Expect(created.Spec.UnhealthyPodEvictionPolicy).To(HaveValue(Equal(policyv1.AlwaysAllow)))

			quiesceDeployment(deployment)
			Expect(k8sClient.Delete(ctx, created)).To(Succeed())
			recreated := &policyv1.PodDisruptionBudget{}
			Eventually(func() error {
				return k8sClient.Get(ctx, budgetKey(deployment), recreated)
			}, 30*time.Second, 200*time.Millisecond).Should(Succeed(),
				"deleting the owned disruption budget must wake a pass that puts it back")
			Expect(recreated.UID).NotTo(Equal(created.UID),
				"a new object, not the one the spec deleted: the differing UID is what rules "+
					"out a Get that simply never failed")
			Expect(metav1.IsControlledBy(recreated, deployment)).To(BeTrue())
			Expect(recreated.Spec.MinAvailable).To(HaveValue(Equal(intstr.FromInt32(1))))
		})
	})
})

// A served, rolled-out deployment reports Ready=True in one pass, and the pass that
// writes it leaves the condition gauge behind.
func TestDeployMetricsRecordedAfterStatusPatch(t *testing.T) {
	dep, servedDS, live := servedFixture()
	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).
		Build()
	r := newDeployReconciler(c, s, events.NewFakeRecorder(10))
	reg := prometheus.NewRegistry()
	r.Metrics = metrics.New(reg)

	if _, err := reconcileDeploy(t, r, dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	got, found := sampleValue(t, reg, "osrm_deployment_condition",
		map[string]string{"type": "Ready", "status": "True"})
	if !found || got != 1 {
		t.Errorf("osrm_deployment_condition{type=Ready,status=True} = %v (found %t), want 1", got, found)
	}
}

// The pass that rolls out the target dataset counts one completed swap, which only a
// comparison of the deployment before the pass with the one it wrote can see.
func TestDeployMetricsCountCompletedSwap(t *testing.T) {
	dep, servedDS, _ := servedFixture()
	dep.Spec.Dataset.Algorithm = osrmv1alpha1.AlgorithmMLD
	targetDS := builtDataset(dep)
	live := liveServingDeployment(dep, targetDS, 1, rolledOutStatus())
	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, targetDS, live).
		Build()
	r := newDeployReconciler(c, s, events.NewFakeRecorder(10))
	reg := prometheus.NewRegistry()
	r.Metrics = metrics.New(reg)

	if _, err := reconcileDeploy(t, r, dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got := getDeploy(t, c, dep).Status.Served.Dataset; got != targetDS.Name {
		t.Fatalf("status.served.dataset = %q, want the target %q: the pass did not complete the swap", got, targetDS.Name)
	}
	if got, _ := sampleValue(t, reg, "osrm_deployment_swaps_total", map[string]string{swapResultLabel: "completed"}); got != 1 {
		t.Errorf("osrm_deployment_swaps_total{result=completed} = %v, want 1", got)
	}
}

// A pass whose status patch fails records nothing, so its retry cannot count a change twice.
func TestDeployMetricsSkippedWhenStatusPatchFails(t *testing.T) {
	dep, servedDS, live := servedFixture()
	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch,
				...client.SubResourcePatchOption) error {
				return apierrors.NewInternalError(errors.New("boom"))
			},
		}).
		Build()
	r := newDeployReconciler(c, s, events.NewFakeRecorder(10))
	reg := prometheus.NewRegistry()
	r.Metrics = metrics.New(reg)

	if _, err := reconcileDeploy(t, r, dep); err == nil {
		t.Fatal("expected the failed status patch to surface as a reconcile error")
	}

	if got := seriesCount(t, reg); got != 0 {
		t.Errorf("%d series recorded, want none after a failed status patch", got)
	}
}

// A pass that fails after step 1 still patches the status it wrote, and that status is
// observed like any other.
func TestDeployMetricsRecordedWhenPassErrors(t *testing.T) {
	dep, servedDS, live := trackingFixture()
	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, servedDS, live).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object,
				opts ...client.GetOption) error {
				if _, ok := obj.(*storagev1.StorageClass); ok {
					return apierrors.NewInternalError(errors.New("boom"))
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}).
		Build()
	r := trackingReconciler(c, s, events.NewFakeRecorder(10), &stubResolver{date: servedDS.Spec.SourceDate})
	reg := prometheus.NewRegistry()
	r.Metrics = metrics.New(reg)

	if _, err := reconcileDeploy(t, r, dep); err == nil {
		t.Fatal("expected the failed storage class read to surface as a reconcile error")
	}

	if _, found := sampleValue(t, reg, "osrm_deployment_condition",
		map[string]string{"type": "UpstreamTracking"}); !found {
		t.Error("osrm_deployment_condition has no UpstreamTracking series, want the one step 1 wrote")
	}
	if got, _ := sampleValue(t, reg, "osrm_deployment_upstream_checks_total",
		map[string]string{swapResultLabel: "succeeded"}); got != 1 {
		t.Errorf("osrm_deployment_upstream_checks_total{result=succeeded} = %v, want 1 for the check step 1 ran", got)
	}
}

// Deleting a deployment removes every series it had. The build counters stay: they belong to
// a region and profile, not to the deployment.
func TestDeployMetricsForgottenOnDelete(t *testing.T) {
	dep, servedDS, live := servedFixture()
	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).
		Build()
	r := newDeployReconciler(c, s, events.NewFakeRecorder(10))
	reg := prometheus.NewRegistry()
	r.Metrics = metrics.New(reg)
	if _, err := reconcileDeploy(t, r, dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if seriesNamedAfter(t, reg, dep.Name) == 0 {
		t.Fatal("the first pass recorded no deployment series; nothing to forget")
	}

	if err := c.Delete(context.Background(), getDeploy(t, c, dep)); err != nil {
		t.Fatalf("delete OSRMDeployment: %v", err)
	}
	if _, err := reconcileDeploy(t, r, dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got := seriesNamedAfter(t, reg, dep.Name); got != 0 {
		t.Errorf("%d series still carry name=%q after the delete, want none", got, dep.Name)
	}
}

// sampleValue is the value of the first series of the gauge or counter name that carries
// every label in want, and whether there is one.
func sampleValue(t *testing.T, reg prometheus.Gatherer, name string, want map[string]string) (float64, bool) {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	family, found := familyNamed(families, name)
	if !found {
		return 0, false
	}
	for _, sample := range family.GetMetric() {
		if !hasLabels(labelsOf(sample.GetLabel()), want) {
			continue
		}
		// The type's name, because naming the enum would make the Prometheus data model
		// a direct dependency of the module for one comparison.
		switch family.GetType().String() {
		case "GAUGE":
			return sample.GetGauge().GetValue(), true
		case "COUNTER":
			return sample.GetCounter().GetValue(), true
		}
		t.Fatalf("%s is a %s, want a gauge or a counter", name, family.GetType())
	}
	return 0, false
}

func familyNamed[F interface{ GetName() string }](families []F, name string) (F, bool) {
	for _, family := range families {
		if family.GetName() == name {
			return family, true
		}
	}
	var none F
	return none, false
}

type labelPair interface {
	GetName() string
	GetValue() string
}

func labelsOf[P labelPair](pairs []P) map[string]string {
	labels := make(map[string]string, len(pairs))
	for _, pair := range pairs {
		labels[pair.GetName()] = pair.GetValue()
	}
	return labels
}

func hasLabels(labels, want map[string]string) bool {
	for name, value := range want {
		if labels[name] != value {
			return false
		}
	}
	return true
}

// seriesNamedAfter is how many series of any metric in reg carry the name label value
// name. Every metric is searched, so a metric added later cannot escape the check.
func seriesNamedAfter(t *testing.T, reg prometheus.Gatherer, name string) int {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	count := 0
	for _, family := range families {
		for _, sample := range family.GetMetric() {
			if labelsOf(sample.GetLabel())["name"] == name {
				count++
			}
		}
	}
	return count
}

// seriesCount is how many series reg holds across the named metrics, or every metric when
// none is named.
func seriesCount(t *testing.T, reg prometheus.Gatherer, metricNames ...string) int {
	t.Helper()
	count, err := testutil.GatherAndCount(reg, metricNames...)
	if err != nil {
		t.Fatalf("count metrics: %v", err)
	}
	return count
}

// The spec went back to B while C's rollout was halfway: one old pod and one C pod.
// The target is the served dataset again, but C's pod keeps running until the
// rollout back to B finishes, so C and its snapshot must stay until then.
func TestDeployGCKeepsAnAbandonedSwapTargetUntilTheRolloutSettles(t *testing.T) {
	dep, servedDS, abandonedDS := abandonedSwapFixture()
	// On a real cluster, applying B's template moves the generation one past the one
	// the Deployment controller has observed. The fake client does not bump it, so
	// the fixture seeds it already moved.
	const observedGeneration = 3
	live := liveServingDeployment(dep, abandonedDS, 1, appsv1.DeploymentStatus{
		ObservedGeneration: observedGeneration,
		Replicas:           2,
		UpdatedReplicas:    1,
		AvailableReplicas:  1,
	})
	live.Generation = observedGeneration + 1

	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, abandonedDS, live).Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, events.NewFakeRecorder(10)), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDatasetExists(t, c, servedDS)
	assertDatasetExists(t, c, abandonedDS)
}

// Once the rollout back to the served dataset has finished, the abandoned target is
// collected like any other superseded dataset.
func TestDeployGCDeletesAnAbandonedSwapTargetOnceTheRolloutSettles(t *testing.T) {
	dep, servedDS, abandonedDS := abandonedSwapFixture()
	live := liveServingDeployment(dep, servedDS, 1, rolledOutStatus())

	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, abandonedDS, live).Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, events.NewFakeRecorder(10)), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDatasetExists(t, c, servedDS)
	assertDatasetGone(t, c, abandonedDS)
}

// ---------------------------------------------------------------------------
// Dataset history: the previously served datasets a deployment keeps, so a
// rollback is a rolling swap with no rebuild. Rows H1–H12 of the scenario table in
// docs/proposals/0008-dataset-history-rollback.md.
// ---------------------------------------------------------------------------

// historyEntryOf is the status.history entry ds gets when a swap moves off it at
// trackingNow, the time newDeployReconciler's clock is frozen at.
func historyEntryOf(ds *osrmv1alpha1.OSRMDataset) osrmv1alpha1.PreviousDataset {
	return osrmv1alpha1.PreviousDataset{
		Dataset:        ds.Name,
		SourceDate:     ds.Spec.SourceDate,
		BackendVersion: ds.Spec.BackendVersion,
		Algorithm:      ds.Spec.AlgorithmOrDefault(),
		ServedUntil:    metav1.NewTime(trackingNow),
	}
}

func assertHistory(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment,
	want ...osrmv1alpha1.PreviousDataset) {
	t.Helper()
	got := getDeploy(t, c, dep).Status.History
	if len(got) != len(want) {
		t.Fatalf("status.history = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i].Dataset != want[i].Dataset || got[i].SourceDate != want[i].SourceDate ||
			got[i].BackendVersion != want[i].BackendVersion || got[i].Algorithm != want[i].Algorithm ||
			!got[i].ServedUntil.Equal(&want[i].ServedUntil) {
			t.Errorf("status.history[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

// completedSwapFixture is the pass that sees a swap finish: the spec targets B, B is
// built, the live Deployment already rolled out onto B, and status still records A.
func completedSwapFixture() (dep *osrmv1alpha1.OSRMDeployment, servedDS, targetDS *osrmv1alpha1.OSRMDataset,
	live *appsv1.Deployment) {
	dep, servedDS, _ = swapFixture()
	targetDS = builtDataset(dep)
	live = liveServingDeployment(dep, targetDS, 1, rolledOutStatus())
	return dep, servedDS, targetDS, live
}

// H1: a completed swap keeps the dataset it moved off and lists it in status.
func TestDeployHistoryKeepsThePreviousDatasetAfterASwap(t *testing.T) {
	dep, servedDS, targetDS, live := completedSwapFixture()
	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, targetDS, live).Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, events.NewFakeRecorder(10)), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
	assertDatasetExists(t, c, servedDS)
	assertDatasetExists(t, c, targetDS)
	assertHistory(t, c, dep, historyEntryOf(servedDS))
}

// H2: the next swap keeps the dataset it moved off and deletes the older one past
// the limit.
func TestDeployHistorySecondSwapDropsTheOldest(t *testing.T) {
	dep, oldestDS, servedDS, _ := postSwapFixture()
	dep.Status.History = []osrmv1alpha1.PreviousDataset{historyEntryOf(oldestDS)}
	dep.Spec.Dataset.SourceDate = secondEditSourceDate
	targetDS := builtDataset(dep)
	live := liveServingDeployment(dep, targetDS, 1, rolledOutStatus())

	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), oldestDS, servedDS, targetDS, live).Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, events.NewFakeRecorder(10)), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDatasetGone(t, c, oldestDS)
	assertDatasetExists(t, c, servedDS)
	assertDatasetExists(t, c, targetDS)
	assertHistory(t, c, dep, historyEntryOf(servedDS))
}

// H3: limit 0 is the behaviour before history existed: the dataset a swap moved off
// is deleted on the pass that sees the swap finish.
func TestDeployHistoryLimitZeroDeletesThePrevious(t *testing.T) {
	dep, servedDS, targetDS, live := completedSwapFixture()
	dep.Spec.History.Limit = ptr.To[int32](0)
	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, targetDS, live).Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, events.NewFakeRecorder(10)), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDatasetGone(t, c, servedDS)
	assertDatasetExists(t, c, targetDS)
	assertHistory(t, c, dep)
}

// H4: setting spec.dataset back to a kept dataset's values swaps back to it. No
// dataset is created, so no compile Job runs, and the dataset rolled away from is
// kept in its place.
func TestDeployHistoryRollbackSwapsBackWithoutABuild(t *testing.T) {
	dep, previousDS, servedDS, live := postSwapFixture()
	dep.Status.History = []osrmv1alpha1.PreviousDataset{historyEntryOf(previousDS)}
	dep.Spec.Dataset.SourceDate = previousDS.Spec.SourceDate
	dep.Spec.Dataset.BackendVersion = previousDS.Spec.BackendVersion

	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), previousDS, servedDS, live).Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, events.NewFakeRecorder(10)), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if n := datasetCount(t, c, dep); n != 2 {
		t.Errorf("dataset count = %d, want 2: a rollback creates no dataset", n)
	}
	if ref := servingSnapshotRef(t, c, dep); ref != snapshot.GetSnapshotName(previousDS.Name) {
		t.Errorf("serving snapshot = %q, want the kept dataset's %q", ref, snapshot.GetSnapshotName(previousDS.Name))
	}
	if got := getDeploy(t, c, dep).Status.Served.Dataset; got != previousDS.Name {
		t.Errorf("status.served.dataset = %q, want %q", got, previousDS.Name)
	}
	assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
	assertDatasetExists(t, c, servedDS)
	assertHistory(t, c, dep, historyEntryOf(servedDS))
}

// H5: a dataset that never served is never kept: neither a failed build nor a built
// target whose swap was given up on.
func TestDeployHistoryNeverKeepsADatasetThatDidNotServe(t *testing.T) {
	dep, servedDS, targetDS, live := completedSwapFixture()
	failedEdit := dep.DeepCopy()
	failedEdit.Spec.Dataset.SourceDate = secondEditSourceDate
	failedDS := failedDataset(failedEdit)
	givenUpDS := builtDatasetForDate(dep, "260815")

	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(),
			servedDS, targetDS, failedDS, givenUpDS, live).Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, events.NewFakeRecorder(10)), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDatasetGone(t, c, failedDS)
	assertDatasetGone(t, c, givenUpDS)
	assertDatasetExists(t, c, servedDS)
	assertHistory(t, c, dep, historyEntryOf(servedDS))
}

// H6: a scheduled upgrade keeps the dataset it moved off under the same rule.
func TestDeployHistoryScheduledUpgradeKeepsThePrevious(t *testing.T) {
	dep, servedDS, _ := trackingFixture()
	dep.Status.Upgrade.SourceDate = newerUpstreamDate
	dep.Status.Upgrade.NextCheckTime = metaTime(trackingNextSlot)
	targetDS := builtDatasetForDate(dep, newerUpstreamDate)
	live := liveServingDeployment(dep, targetDS, 1, rolledOutStatus())

	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, targetDS, live).Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, events.NewFakeRecorder(10)), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got := getDeploy(t, c, dep).Status.Served.SourceDate; got != newerUpstreamDate {
		t.Errorf("status.served.sourceDate = %q, want %q", got, newerUpstreamDate)
	}
	assertDatasetExists(t, c, servedDS)
	assertHistory(t, c, dep, historyEntryOf(servedDS))
}

// H7: an entry whose dataset was deleted by someone else leaves status, so status
// never offers a rollback that would rebuild.
func TestDeployHistoryDropsAnEntryWhoseDatasetIsGone(t *testing.T) {
	dep, servedDS, live := servedFixture()
	gone := builtDatasetForDate(dep, "260601")
	dep.Status.History = []osrmv1alpha1.PreviousDataset{historyEntryOf(gone)}

	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, events.NewFakeRecorder(10)), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertHistory(t, c, dep)
}

// H8: lowering the limit deletes the kept datasets past it, oldest first, and
// creates no dataset: the field is not part of the dataset identity.
func TestDeployHistoryLoweredLimitDeletesTheOldest(t *testing.T) {
	dep, servedDS, live := servedFixture()
	newer := builtDatasetForDate(dep, "260601")
	older := builtDatasetForDate(dep, "260501")
	dep.Status.History = []osrmv1alpha1.PreviousDataset{historyEntryOf(newer), historyEntryOf(older)}
	dep.Spec.History.Limit = ptr.To[int32](1)

	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, newer, older, live).Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, events.NewFakeRecorder(10)), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDatasetGone(t, c, older)
	assertDatasetExists(t, c, newer)
	assertDatasetExists(t, c, servedDS)
	if n := datasetCount(t, c, dep); n != 2 {
		t.Errorf("dataset count = %d, want 2: a limit edit creates no dataset", n)
	}
	assertHistory(t, c, dep, historyEntryOf(newer))
}

// H9: while a swap is pending, a kept dataset is kept and the history does not move:
// only a completed rollout changes what was served.
func TestDeployHistoryUnchangedWhileASwapIsPending(t *testing.T) {
	dep, previousDS, servedDS, live := postSwapFixture()
	dep.Status.History = []osrmv1alpha1.PreviousDataset{historyEntryOf(previousDS)}
	dep.Spec.Dataset.SourceDate = secondEditSourceDate

	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), previousDS, servedDS, live).Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, events.NewFakeRecorder(10)), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonBuildingDataset)
	assertDatasetExists(t, c, previousDS)
	assertDatasetExists(t, c, servedDS)
	assertHistory(t, c, dep, historyEntryOf(previousDS))
}

// H10: the build settings are part of what identifies a dataset, so a rollback across
// a spec.dataset.job edit restores them too, and then lands on the kept dataset with
// no build.
func TestDeployHistoryRollbackRestoresTheBuildSettings(t *testing.T) {
	dep := unitOSRMDeployment()
	previousJob := &osrmv1alpha1.BuildJobSpec{NodeSelector: map[string]string{"pool": "build"}}
	dep.Spec.Dataset.Job = previousJob
	previousDS := builtDataset(dep)
	dep.Spec.Dataset.Job = nil
	dep.Spec.Dataset.SourceDate = editedSourceDate
	servedDS := builtDataset(dep)
	live := liveServingDeployment(dep, servedDS, 1, rolledOutStatus())
	markServed(dep, servedDS)
	dep.Status.History = []osrmv1alpha1.PreviousDataset{historyEntryOf(previousDS)}

	dep.Spec.Dataset.SourceDate = previousDS.Spec.SourceDate
	dep.Spec.Dataset.Job = previousJob

	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), previousDS, servedDS, live).Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, events.NewFakeRecorder(10)), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if n := datasetCount(t, c, dep); n != 2 {
		t.Errorf("dataset count = %d, want 2: a rollback creates no dataset", n)
	}
	if got := getDeploy(t, c, dep).Status.Served.Dataset; got != previousDS.Name {
		t.Errorf("status.served.dataset = %q, want the kept %q", got, previousDS.Name)
	}
	assertHistory(t, c, dep, historyEntryOf(servedDS))
}

// H11: a failed delete still records what the pass learned about the history, so
// status stops naming a dataset that is gone while the delete is retried.
func TestDeployHistoryPrunedEvenWhenADeleteFails(t *testing.T) {
	dep, servedDS, live := servedFixture()
	gone := builtDatasetForDate(dep, "260601")
	abandoned := ownedDatasetWithSourceDate(dep, secondEditSourceDate)
	dep.Status.History = []osrmv1alpha1.PreviousDataset{historyEntryOf(gone)}

	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, abandoned, live).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object,
				opts ...client.DeleteOption) error {
				if _, ok := obj.(*osrmv1alpha1.OSRMDataset); ok {
					return apierrors.NewInternalError(errors.New("boom"))
				}
				return cl.Delete(ctx, obj, opts...)
			},
		}).Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, events.NewFakeRecorder(10)), dep); err == nil {
		t.Fatal("expected the failed delete to surface as a reconcile error")
	}
	assertHistory(t, c, dep)
}

// H12: the limit is applied after the gone entries are dropped. With limit 1, a swap
// off a dataset someone deleted by hand must not push the last kept dataset out of
// the history and into garbage collection.
func TestDeployHistoryLimitCountsOnlyDatasetsThatStillExist(t *testing.T) {
	dep, oldestDS, _, _ := postSwapFixture()
	dep.Status.History = []osrmv1alpha1.PreviousDataset{historyEntryOf(oldestDS)}
	dep.Spec.Dataset.SourceDate = secondEditSourceDate
	targetDS := builtDataset(dep)
	live := liveServingDeployment(dep, targetDS, 1, rolledOutStatus())

	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), oldestDS, targetDS, live).Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, events.NewFakeRecorder(10)), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDatasetExists(t, c, oldestDS)
	assertHistory(t, c, dep, historyEntryOf(oldestDS))
}

// H13: with A and older in history, B served and C the new target, nothing is trimmed
// or deleted until every serving pod runs C and is available. In the pass that sees
// that, B moves into the history and the oldest entry past the limit goes, with its
// dataset. With limit 0, B itself goes in that pass.
func TestDeployHistoryKeepsEveryDatasetUntilTheRolloutCompletes(t *testing.T) {
	const (
		building   = "building"
		rollingOut = "rolling out"
		complete   = "complete"
	)
	for _, limit := range []int32{0, 1, 2, 3} {
		for _, phase := range []string{building, rollingOut, complete} {
			t.Run(fmt.Sprintf("limit %d %s", limit, phase), func(t *testing.T) {
				dep, previousDS, servedDS, live := postSwapFixture()
				dep.Spec.History.Limit = ptr.To(limit)
				dep.Spec.Dataset.SourceDate = secondEditSourceDate
				// Most recently served first, limit entries, so the swap overflows it.
				kept := []*osrmv1alpha1.OSRMDataset{previousDS,
					builtDatasetForDate(dep, "260601"), builtDatasetForDate(dep, "260501")}[:limit]
				for _, ds := range kept {
					dep.Status.History = append(dep.Status.History, historyEntryOf(ds))
				}
				history := dep.Status.History

				var targetDS *osrmv1alpha1.OSRMDataset
				switch phase {
				case building:
					targetDS = ownedDataset(dep)
				case rollingOut:
					// Every pod runs C, one is not available yet.
					targetDS = builtDataset(dep)
					live = liveServingDeployment(dep, targetDS, 2, appsv1.DeploymentStatus{
						ObservedGeneration: 999,
						Replicas:           2,
						UpdatedReplicas:    2,
						AvailableReplicas:  1,
					})
					dep.Spec.Serving.Replicas = ptr.To[int32](2)
				case complete:
					targetDS = builtDataset(dep)
					live = liveServingDeployment(dep, targetDS, 1, rolledOutStatus())
				}

				objects := make([]client.Object, 0, 6+len(kept))
				objects = append(objects, dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, targetDS, live)
				for _, ds := range kept {
					objects = append(objects, ds)
				}
				s := deployUnitScheme(t)
				c := deployFakeClientBuilder(s).WithObjects(objects...).Build()

				if _, err := reconcileDeploy(t, newDeployReconciler(c, s, events.NewFakeRecorder(10)), dep); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}

				assertDatasetExists(t, c, targetDS)
				switch {
				case phase != complete:
					assertDatasetExists(t, c, servedDS)
					for _, ds := range kept {
						assertDatasetExists(t, c, ds)
					}
					assertHistory(t, c, dep, history...)
				case limit == 0:
					assertDatasetGone(t, c, servedDS)
					assertHistory(t, c, dep)
				default:
					for _, ds := range kept[:limit-1] {
						assertDatasetExists(t, c, ds)
					}
					assertDatasetGone(t, c, kept[limit-1])
					assertDatasetExists(t, c, servedDS)
					assertHistory(t, c, dep, append([]osrmv1alpha1.PreviousDataset{historyEntryOf(servedDS)},
						history[:limit-1]...)...)
				}
			})
		}
	}
}

// H14: a swap given up on mid-rollout leaves the history alone. The abandoned target
// and the kept dataset both stay while the rollout back runs; once it settles the
// abandoned target is deleted and never enters the history.
func TestDeployHistoryUntouchedByAnAbandonedSwap(t *testing.T) {
	dep, servedDS, abandonedDS := abandonedSwapFixture()
	keptDS := builtDatasetForDate(dep, "260601")
	dep.Status.History = []osrmv1alpha1.PreviousDataset{historyEntryOf(keptDS)}
	// The fake client does not bump the generation on apply, so the fixture seeds it
	// one past the one the Deployment controller has observed.
	const observedGeneration = 3
	live := liveServingDeployment(dep, abandonedDS, 1, appsv1.DeploymentStatus{
		ObservedGeneration: observedGeneration,
		Replicas:           2,
		UpdatedReplicas:    1,
		AvailableReplicas:  1,
	})
	live.Generation = observedGeneration + 1

	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, abandonedDS, keptDS, live).Build()
	r := newDeployReconciler(c, s, events.NewFakeRecorder(10))

	if _, err := reconcileDeploy(t, r, dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	assertDatasetExists(t, c, abandonedDS)
	assertDatasetExists(t, c, keptDS)
	assertHistory(t, c, dep, historyEntryOf(keptDS))

	settled := &appsv1.Deployment{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(live), settled); err != nil {
		t.Fatalf("get serving Deployment: %v", err)
	}
	settled.Status = rolledOutStatus()
	if err := c.Status().Update(context.Background(), settled); err != nil {
		t.Fatalf("settle serving Deployment: %v", err)
	}
	if _, err := reconcileDeploy(t, r, dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	assertDatasetGone(t, c, abandonedDS)
	assertDatasetExists(t, c, servedDS)
	assertDatasetExists(t, c, keptDS)
	assertHistory(t, c, dep, historyEntryOf(keptDS))
}

// ---------------------------------------------------------------------------
// spec.serving.replicas 0: the normal pass with no pod to serve. Builds go on, no
// dataset is recorded as served on zero pods, GC runs as usual (the served and the
// applied dataset are kept), and no upstream check runs.
// ---------------------------------------------------------------------------

// noPods is the serving Deployment's status once its pods are gone.
func noPods() appsv1.DeploymentStatus {
	return appsv1.DeploymentStatus{ObservedGeneration: 999}
}

// atZero sets the count the way a user scaling the deployment to zero does.
func atZero(dep *osrmv1alpha1.OSRMDeployment) {
	dep.Spec.Serving.Replicas = ptr.To(int32(0))
}

// fakeClusterWith builds a fake cluster holding dep, the storage and
// snapshot classes every pass reads, and objs.
func fakeClusterWith(t *testing.T, dep *osrmv1alpha1.OSRMDeployment,
	objs ...client.Object) (client.Client, *runtime.Scheme, *events.FakeRecorder) {
	t.Helper()
	s := deployUnitScheme(t)
	all := append([]client.Object{dep, wffcStorageClass(), defaultSnapshotClass()}, objs...)
	return deployFakeClientBuilder(s).WithObjects(all...).Build(), s, events.NewFakeRecorder(10)
}

func mustReconcile(t *testing.T, r *OSRMDeploymentReconciler, dep *osrmv1alpha1.OSRMDeployment,
	pass string) ctrl.Result {
	t.Helper()
	result, err := reconcileDeploy(t, r, dep)
	if err != nil {
		t.Fatalf("%s: %v", pass, err)
	}
	return result
}

func assertScaledToZeroReady(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment) *metav1.Condition {
	t.Helper()
	ready := deployReadyCondition(t, c, dep)
	if ready.Status != metav1.ConditionTrue || ready.Reason != string(osrmv1alpha1.DeployReasonScaledToZero) {
		t.Errorf("Ready = %s/%s (%s), want True/%s", ready.Status, ready.Reason, ready.Message,
			osrmv1alpha1.DeployReasonScaledToZero)
	}
	return ready
}

func assertServed(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment, want string) {
	t.Helper()
	if got := getDeploy(t, c, dep).Status.Served.Dataset; got != want {
		t.Errorf("status.served.dataset = %q, want %q", got, want)
	}
}

func assertNoEvent(t *testing.T, rec *events.FakeRecorder) {
	t.Helper()
	select {
	case e := <-rec.Events:
		t.Errorf("unexpected event %q", e)
	default:
	}
}

func assertTemplateRestoresFrom(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment,
	ds *osrmv1alpha1.OSRMDataset) {
	t.Helper()
	if ref := servingSnapshotRef(t, c, dep); ref != snapshot.GetSnapshotName(ds.Name) {
		t.Errorf("template restores from %q, want %q", ref, snapshot.GetSnapshotName(ds.Name))
	}
}

func assertServingReplicas(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment, want int32) {
	t.Helper()
	if got := servingDesiredReplicas(t, c, dep); got != want {
		t.Errorf("serving Deployment replicas = %d, want %d", got, want)
	}
}

// scaleTo writes spec.serving.replicas the way kubectl scale would. The fake client
// does not move metadata.generation on a spec write, so this does, as the API server
// would.
func scaleTo(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment, replicas int32) {
	t.Helper()
	editSpec(t, c, dep, func(got *osrmv1alpha1.OSRMDeployment) { got.Spec.Serving.Replicas = ptr.To(replicas) })
}

// editSpec applies edit to the stored deployment and moves the generation, as the
// API server does on a spec write.
func editSpec(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment,
	edit func(*osrmv1alpha1.OSRMDeployment)) {
	t.Helper()
	got := getDeploy(t, c, dep)
	edit(got)
	got.Generation++
	if err := c.Update(context.Background(), got); err != nil {
		t.Fatalf("edit the spec: %v", err)
	}
}

// setServingStatus writes the serving Deployment's status the way the Deployment
// controller would as its pods come and go.
func setServingStatus(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment,
	status appsv1.DeploymentStatus) {
	t.Helper()
	live := servingDeploymentOf(t, c, dep)
	live.Status = status
	if err := c.Status().Update(context.Background(), live); err != nil {
		t.Fatalf("set serving Deployment status: %v", err)
	}
}

// markBuilt flips a dataset to built, the way its own controller does.
func markBuilt(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment, ds *osrmv1alpha1.OSRMDataset) {
	t.Helper()
	ctx := context.Background()
	got := &osrmv1alpha1.OSRMDataset{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(ds), got); err != nil {
		t.Fatalf("get dataset: %v", err)
	}
	got.Status = builtDataset(dep).Status
	if err := c.Status().Update(ctx, got); err != nil {
		t.Fatalf("mark dataset built: %v", err)
	}
}

// Scaling a serving deployment to zero applies the serving Deployment at zero on the
// dataset it serves. Ready says ScaledToZero in that same pass, while the pod may
// still be stopping; every dataset and the history stay as they are, and
// DatasetUpToDate stays True, its message saying the dataset serves above 0.
func TestDeployAtZeroKeepsTheServedDataset(t *testing.T) {
	dep, servedDS, live := servedFixture()
	previousDS := builtDatasetForDate(dep, "260601")
	dep.Status.History = []osrmv1alpha1.PreviousDataset{historyEntryOf(previousDS)}
	atZero(dep)
	c, s, rec := fakeClusterWith(t, dep, servedDS, previousDS, live)

	result := mustReconcile(t, newDeployReconciler(c, s, rec), dep, "pass at zero")

	if result != (ctrl.Result{}) {
		t.Errorf("result = %+v, want no requeue", result)
	}
	assertServingReplicas(t, c, dep, 0)
	assertTemplateRestoresFrom(t, c, dep, servedDS)
	if ready := assertScaledToZeroReady(t, c, dep); !strings.Contains(ready.Message, servedDS.Name) {
		t.Errorf("Ready message %q should name the kept dataset %q", ready.Message, servedDS.Name)
	}
	upToDate := assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
	if strings.HasPrefix(upToDate.Message, "Serving") {
		t.Errorf("DatasetUpToDate message %q claims serving at zero", upToDate.Message)
	}
	assertServed(t, c, dep, servedDS.Name)
	assertDatasetExists(t, c, servedDS)
	assertDatasetExists(t, c, previousDS)
	assertHistory(t, c, dep, historyEntryOf(previousDS))
	assertScaleStatus(t, c, dep, 1) // the pod is still stopping
	assertNoEvent(t, rec)
}

// A swap under way when the count reaches zero keeps its target: the template stays
// on it at 0, which is what the spec asks, the served dataset is kept, and nothing is
// recorded as served on zero pods.
func TestDeployAtZeroMidSwapKeepsTheTarget(t *testing.T) {
	dep, servedDS, _ := swapFixture()
	targetDS := builtDataset(dep)
	live := liveServingDeployment(dep, targetDS, 1, noPods())
	atZero(dep)
	c, s, rec := fakeClusterWith(t, dep, servedDS, targetDS, live)
	r := newDeployReconciler(c, s, rec)

	mustReconcile(t, r, dep, "pass at zero")
	mustReconcile(t, r, dep, "second pass at zero")

	assertTemplateRestoresFrom(t, c, dep, targetDS)
	assertServingReplicas(t, c, dep, 0)
	assertServed(t, c, dep, servedDS.Name)
	assertScaledToZeroReady(t, c, dep)
	upToDate := assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
	if !strings.Contains(upToDate.Message, "pod template") || !strings.Contains(upToDate.Message, "above 0") {
		t.Errorf("DatasetUpToDate message %q should say the target is in the pod template and serves above 0",
			upToDate.Message)
	}
	assertDatasetExists(t, c, servedDS)
	assertDatasetExists(t, c, targetDS)
}

// A spec edit at zero builds its dataset at once. The served dataset keeps the
// template, at zero.
func TestDeployAtZeroAnEditBuildsItsDataset(t *testing.T) {
	dep, servedDS, live := swapFixture()
	live.Status = noPods()
	atZero(dep)
	c, s, rec := fakeClusterWith(t, dep, servedDS, live)

	mustReconcile(t, newDeployReconciler(c, s, rec), dep, "pass at zero")

	assertDatasetExists(t, c, ownedDataset(dep))
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonBuildingDataset)
	assertTemplateRestoresFrom(t, c, dep, servedDS)
	assertServingReplicas(t, c, dep, 0)
	assertScaledToZeroReady(t, c, dep)
}

// A new deployment created at zero builds its first dataset, then waits at zero:
// the serving objects are applied at 0 and nothing is served until the count rises.
func TestDeployCreatedAtZeroBuildsThenWaits(t *testing.T) {
	dep := unitOSRMDeployment()
	atZero(dep)
	c, s, rec := fakeClusterWith(t, dep)
	r := newDeployReconciler(c, s, rec)

	mustReconcile(t, r, dep, "first pass at zero")
	first := ownedDataset(dep)
	assertDatasetExists(t, c, first)
	assertNoServingDeployment(t, c, dep)

	markBuilt(t, c, dep, first)
	mustReconcile(t, r, dep, "pass with the first dataset built")
	assertTemplateRestoresFrom(t, c, dep, first)
	assertServingReplicas(t, c, dep, 0)
	assertServed(t, c, dep, "")
	assertScaledToZeroReady(t, c, dep)

	scaleTo(t, c, dep, 1)
	mustReconcile(t, r, dep, "scale-up pass")
	assertServingReplicas(t, c, dep, 1)
	assertServed(t, c, dep, "")
	setServingStatus(t, c, dep, rolledOutStatus())
	mustReconcile(t, r, dep, "pass with the first pod up")
	assertServed(t, c, dep, first.Name)
	assertDeployReadyTrue(t, c, dep)
}

// A deployment created at 0 and then edited moves its template to each newly built
// target; the earlier one, never served, is collected.
func TestDeployCreatedAtZeroEditsMoveTheTemplate(t *testing.T) {
	dep := unitOSRMDeployment()
	atZero(dep)
	c, s, rec := fakeClusterWith(t, dep)
	r := newDeployReconciler(c, s, rec)
	mustReconcile(t, r, dep, "first pass at zero")
	first := ownedDataset(dep)
	markBuilt(t, c, dep, first)
	mustReconcile(t, r, dep, "pass with the first dataset built")

	editSpec(t, c, dep, func(got *osrmv1alpha1.OSRMDeployment) { got.Spec.Dataset.SourceDate = newestDate })
	mustReconcile(t, r, dep, "pass after the edit")
	assertDatasetExists(t, c, first) // the template is on it until the next one is built
	second := ownedDataset(getDeploy(t, c, dep))
	markBuilt(t, c, dep, second)
	mustReconcile(t, r, dep, "pass with the second dataset built")

	assertTemplateRestoresFrom(t, c, dep, second)
	assertDatasetGone(t, c, first)
	assertServed(t, c, dep, "")
	if n := datasetCount(t, c, dep); n != 1 {
		t.Errorf("owned datasets = %d, want only the newest", n)
	}
}

// A first rollout cut short at zero has served nothing. On the scale-up the
// template's dataset is not reported as served before a pod runs it.
func TestDeployScaleUpAfterAFirstRolloutCutShortAtZero(t *testing.T) {
	dep := unitOSRMDeployment()
	ds := builtDataset(dep)
	live := liveServingDeployment(dep, ds, 1,
		appsv1.DeploymentStatus{ObservedGeneration: 999, Replicas: 1, UpdatedReplicas: 1})
	atZero(dep)
	c, s, rec := fakeClusterWith(t, dep, ds, live)
	r := newDeployReconciler(c, s, rec)

	mustReconcile(t, r, dep, "pass at zero")
	setServingStatus(t, c, dep, noPods())
	mustReconcile(t, r, dep, "pass with the pod gone")
	assertServed(t, c, dep, "")

	scaleTo(t, c, dep, 1)
	mustReconcile(t, r, dep, "scale-up pass")
	assertServed(t, c, dep, "")
	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDeploying)
}

// A scale-up from zero serves the kept dataset again, with no new dataset.
func TestDeployScaleUpFromZeroServesTheKeptDataset(t *testing.T) {
	dep, servedDS, live := servedFixture()
	atZero(dep)
	c, s, rec := fakeClusterWith(t, dep, servedDS, live)
	r := newDeployReconciler(c, s, rec)

	mustReconcile(t, r, dep, "pass at zero")
	setServingStatus(t, c, dep, noPods())
	scaleTo(t, c, dep, 1)
	mustReconcile(t, r, dep, "scale-up pass")

	assertServingReplicas(t, c, dep, 1)
	assertTemplateRestoresFrom(t, c, dep, servedDS)
	if n := datasetCount(t, c, dep); n != 1 {
		t.Errorf("owned datasets = %d, want the kept one only (no rebuild)", n)
	}
	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonUnavailable)
	setServingStatus(t, c, dep, rolledOutStatus())
	mustReconcile(t, r, dep, "pass with the pod up")
	assertDeployReadyTrue(t, c, dep)
}

// A scheduled check that comes due at zero does not run: no upstream call, no new
// dataset, and the slot stays armed. The scale-up pass runs it at once.
func TestDeployAtZeroAScheduledCheckWaitsForTheScaleUp(t *testing.T) {
	dep, servedDS, live := trackingFixture()
	atZero(dep)
	resolver := &stubResolver{date: newerUpstreamDate}
	c, s, rec := fakeClusterWith(t, dep, servedDS, live)
	r := trackingReconciler(c, s, rec, resolver)

	mustReconcile(t, r, dep, "pass at zero")
	if resolver.calls != 0 {
		t.Errorf("upstream checked %d times at zero, want 0", resolver.calls)
	}
	if _, built := ownedDatasetDates(t, c, dep)[newerUpstreamDate]; built {
		t.Errorf("a dataset for %s was created at zero", newerUpstreamDate)
	}
	assertUpstreamTracking(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonTracking)
	if next := getDeploy(t, c, dep).Status.Upgrade.NextCheckTime; next == nil || next.After(trackingNow) {
		t.Errorf("status.upgrade.nextCheckTime = %v, want the due slot kept", next)
	}

	scaleTo(t, c, dep, 1)
	mustReconcile(t, r, dep, "scale-up pass")
	if resolver.calls != 1 {
		t.Errorf("upstream checked %d times on the scale-up, want 1", resolver.calls)
	}
	if _, built := ownedDatasetDates(t, c, dep)[newerUpstreamDate]; !built {
		t.Errorf("no dataset for %s after the scale-up's check", newerUpstreamDate)
	}
}

// An engine edit at zero builds its dataset at once from the known date, without
// asking upstream.
func TestDeployAtZeroAnEngineEditBuildsWithoutACheck(t *testing.T) {
	dep, servedDS, live := trackingFixture()
	dep.Status.Upgrade.NextCheckTime = metaTime(trackingNextSlot)
	dep.Generation = 2
	dep.Spec.Dataset.BackendVersion = editedBackendVersion
	atZero(dep)
	resolver := &stubResolver{date: newerUpstreamDate}
	c, s, rec := fakeClusterWith(t, dep, servedDS, live)

	mustReconcile(t, trackingReconciler(c, s, rec, resolver), dep, "pass at zero")

	if resolver.calls != 0 {
		t.Errorf("upstream checked %d times at zero, want 0", resolver.calls)
	}
	bumped := &osrmv1alpha1.OSRMDataset{}
	key := types.NamespacedName{Name: dataset.GetTargetDatasetName(getDeploy(t, c, dep)), Namespace: dep.Namespace}
	if err := c.Get(context.Background(), key, bumped); err != nil {
		t.Fatalf("get the target dataset: %v", err)
	}
	if bumped.Spec.SourceDate != servedDS.Spec.SourceDate || bumped.Spec.BackendVersion != editedBackendVersion {
		t.Errorf("target dataset = %s on %s, want %s on %s", bumped.Spec.SourceDate, bumped.Spec.BackendVersion,
			servedDS.Spec.SourceDate, editedBackendVersion)
	}
	assertServed(t, c, dep, servedDS.Name)
}

// A foreign Deployment under the serving name is a conflict at zero as at any
// count: it is left as it is, a warning names it, and the pass polls.
func TestDeployAtZeroDeploymentConflict(t *testing.T) {
	dep, servedDS, _ := servedFixture()
	atZero(dep)
	foreign := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: serving.GetServingName(dep), Namespace: dep.Namespace},
		Spec:       appsv1.DeploymentSpec{Replicas: ptr.To(int32(3))},
	}
	c, s, rec := fakeClusterWith(t, dep, servedDS, foreign)

	result := mustReconcile(t, newDeployReconciler(c, s, rec), dep, "pass at zero")

	if result.RequeueAfter != blockedPollInterval {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, blockedPollInterval)
	}
	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDeploymentConflict)
	assertServingReplicas(t, c, dep, 3)
	if e := drainEvent(rec); !strings.Contains(e, string(EventDeploymentConflict)) {
		t.Errorf("event = %q, want a %s warning", e, EventDeploymentConflict)
	}
}

// At zero the autoscaler and the budget are applied as on any pass. The autoscaler
// stops on its own at a zero target, and a budget over no pods blocks nothing.
func TestDeployAtZeroAppliesAutoscalerAndBudget(t *testing.T) {
	dep, servedDS, live := servedFixture()
	enableAutoscaling(dep, 2, 4)
	enableDisruptionBudget(dep)
	atZero(dep)
	c, s, rec := fakeClusterWith(t, dep, servedDS, live)

	mustReconcile(t, newDeployReconciler(c, s, rec), dep, "pass at zero")

	if hpa := getAutoscaler(t, c, dep); hpa.Spec.MaxReplicas != 4 {
		t.Errorf("autoscaler maxReplicas = %d, want 4", hpa.Spec.MaxReplicas)
	}
	getDisruptionBudget(t, c, dep)
	assertServingReplicas(t, c, dep, 0)
	assertScaledToZeroReady(t, c, dep)
}

// A build running when the count reaches zero finishes, and the template moves to it
// at zero. The scale-up starts its pods on it directly; the old served dataset stays
// recorded and kept until that rollout completes; then the history rule keeps it.
func TestDeployBuildFinishedAtZeroMovesTheTemplate(t *testing.T) {
	dep, servedDS, live := swapFixture()
	building := ownedDataset(dep)
	atZero(dep)
	c, s, rec := fakeClusterWith(t, dep, servedDS, building, live)
	r := newDeployReconciler(c, s, rec)

	mustReconcile(t, r, dep, "pass at zero")
	setServingStatus(t, c, dep, noPods())
	markBuilt(t, c, dep, building)
	mustReconcile(t, r, dep, "pass at zero with the build done")
	assertTemplateRestoresFrom(t, c, dep, building)
	assertServingReplicas(t, c, dep, 0)
	assertServed(t, c, dep, servedDS.Name)
	assertDatasetExists(t, c, servedDS)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)

	scaleTo(t, c, dep, 2)
	mustReconcile(t, r, dep, "scale-up pass")
	assertTemplateRestoresFrom(t, c, dep, building)
	assertServingReplicas(t, c, dep, 2)
	assertServed(t, c, dep, servedDS.Name)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonRollingOut)

	setServingStatus(t, c, dep, appsv1.DeploymentStatus{
		ObservedGeneration: 999, Replicas: 2, UpdatedReplicas: 2, ReadyReplicas: 2, AvailableReplicas: 2,
	})
	mustReconcile(t, r, dep, "pass with the rollout complete")
	assertServed(t, c, dep, building.Name)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
	// The old served dataset is now a previous one, kept by the default history limit.
	assertDatasetExists(t, c, servedDS)
	if h := getDeploy(t, c, dep).Status.History; len(h) != 1 || h[0].Dataset != servedDS.Name {
		t.Errorf("history = %+v, want the old served dataset", h)
	}
}

// Repeated edits at zero leave the served dataset and the newest built one: each
// built target takes the template, and the one before it is collected.
func TestDeployAtZeroRepeatedEditsDoNotLeakDatasets(t *testing.T) {
	dep, servedDS, live := swapFixture()
	live.Status = noPods()
	firstEdit := builtDataset(dep)
	atZero(dep)
	c, s, rec := fakeClusterWith(t, dep, servedDS, firstEdit, live)
	r := newDeployReconciler(c, s, rec)

	mustReconcile(t, r, dep, "pass at zero")
	assertTemplateRestoresFrom(t, c, dep, firstEdit)

	editSpec(t, c, dep, func(got *osrmv1alpha1.OSRMDeployment) { got.Spec.Dataset.SourceDate = newestDate })
	mustReconcile(t, r, dep, "pass after the second edit")
	assertDatasetExists(t, c, firstEdit) // the template is still on it
	secondEdit := ownedDataset(getDeploy(t, c, dep))
	markBuilt(t, c, dep, secondEdit)
	mustReconcile(t, r, dep, "pass with the second edit built")

	assertTemplateRestoresFrom(t, c, dep, secondEdit)
	assertDatasetGone(t, c, firstEdit)
	assertDatasetExists(t, c, servedDS)
	assertServed(t, c, dep, servedDS.Name)
	if n := datasetCount(t, c, dep); n != 2 {
		t.Errorf("owned datasets = %d, want the served one and the newest target", n)
	}
}

// A served dataset deleted by hand at zero is handled as above zero: the pass
// recreates it under its name, and the serving Deployment keeps its count until
// that build is done.
func TestDeployAtZeroAfterTheServedDatasetWasDeleted(t *testing.T) {
	dep, servedDS, live := servedFixture()
	atZero(dep)
	c, s, rec := fakeClusterWith(t, dep, live)

	mustReconcile(t, newDeployReconciler(c, s, rec), dep, "pass at zero")

	assertDatasetExists(t, c, servedDS)
	assertServingReplicas(t, c, dep, 1)
	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDatasetNotReady)
}

// Neither a scale to zero nor the scale-up after it is a retry. The swap to B stalls
// and reverts to A; scaled to 0 the template stays on A; scaled back to 1 the only
// pod starts on A, not on the dataset that just failed.
func TestDeployAtZeroKeepsAFailedSwap(t *testing.T) {
	dep, servedDS, _ := swapFixture()
	retriesOff(dep)
	failedDS := builtDataset(dep)
	stalledOnFailed := liveServingDeployment(dep, failedDS, 2, stalledStatus(1))
	c, s, rec := fakeClusterWith(t, dep, servedDS, failedDS, stalledOnFailed)
	r := newDeployReconciler(c, s, rec)

	mustReconcile(t, r, dep, "pass that gives the swap up")
	assertTemplateRestoresFrom(t, c, dep, servedDS)
	assertFailedSwapDataset(t, c, dep, failedDS.Name)
	setServingStatus(t, c, dep, rolledOutStatus())

	scaleTo(t, c, dep, 0)
	mustReconcile(t, r, dep, "pass at zero")
	assertTemplateRestoresFrom(t, c, dep, servedDS)
	assertServingReplicas(t, c, dep, 0)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonSwapFailed)
	assertScaledToZeroReady(t, c, dep)
	assertDatasetExists(t, c, servedDS)
	assertDatasetExists(t, c, failedDS)
	setServingStatus(t, c, dep, noPods())

	scaleTo(t, c, dep, 1)
	mustReconcile(t, r, dep, "pass after the scale-up")
	assertTemplateRestoresFrom(t, c, dep, servedDS)
	assertServingReplicas(t, c, dep, 1)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonSwapFailed)
	assertFailedSwapDataset(t, c, dep, failedDS.Name)

	setServingStatus(t, c, dep, rolledOutStatus())
	mustReconcile(t, r, dep, "pass with the pod up")
	assertDeployReadyTrue(t, c, dep)
	assertServed(t, c, dep, servedDS.Name)
}

// Status is the operator's only memory of a failed swap. A restarted operator,
// reading nothing but the stored objects, still keeps the failed swap through a new
// replica count.
func TestDeploySwapFailedSurvivesAnOperatorRestart(t *testing.T) {
	dep, servedDS, _ := swapFixture()
	retriesOff(dep)
	failedDS := builtDataset(dep)
	stalledOnFailed := liveServingDeployment(dep, failedDS, 2, stalledStatus(1))
	before, s, rec := fakeClusterWith(t, dep, servedDS, failedDS, stalledOnFailed)
	mustReconcile(t, newDeployReconciler(before, s, rec), dep, "pass that gives the swap up")

	stored := getDeploy(t, before, dep)
	reverted := servingDeploymentOf(t, before, dep)
	reverted.Status = rolledOutStatus()
	for _, obj := range []client.Object{stored, reverted} {
		obj.SetResourceVersion("")
	}
	after, s, rec := fakeClusterWith(t, stored, servedDS, failedDS, reverted)
	scaleTo(t, after, dep, 3)
	mustReconcile(t, newDeployReconciler(after, s, rec), dep, "first pass of the restarted operator")

	assertTemplateRestoresFrom(t, after, dep, servedDS)
	assertDatasetUpToDate(t, after, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonSwapFailed)
	assertFailedSwapDataset(t, after, dep, failedDS.Name)
}

// A failed swap outlives a missing prerequisite. While the StorageClass is gone,
// DatasetUpToDate reads StorageClassNotFound and the template stays on the served
// dataset. Once it is back the failed dataset is not applied again: the condition
// returns to SwapFailed, and a scale-up starts the pod on the served dataset.
func TestDeploySwapFailedOutlivesAMissingStorageClass(t *testing.T) {
	for _, tc := range []struct {
		name     string
		replicas int32
	}{
		{"above zero", 1},
		{"at zero", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dep, servedDS, _ := swapFixture()
			retriesOff(dep)
			failedDS := builtDataset(dep)
			stalledOnFailed := liveServingDeployment(dep, failedDS, 2, stalledStatus(1))
			c, s, rec := fakeClusterWith(t, dep, servedDS, failedDS, stalledOnFailed)
			r := newDeployReconciler(c, s, rec)
			mustReconcile(t, r, dep, "pass that gives the swap up")
			setServingStatus(t, c, dep, rolledOutStatus())
			scaleTo(t, c, dep, tc.replicas)

			if err := c.Delete(context.Background(), wffcStorageClass()); err != nil {
				t.Fatalf("delete the StorageClass: %v", err)
			}
			mustReconcile(t, r, dep, "pass without the StorageClass")
			assertTemplateRestoresFrom(t, c, dep, servedDS)
			assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonStorageClassNotFound)
			assertFailedSwapDataset(t, c, dep, failedDS.Name)

			if err := c.Create(context.Background(), wffcStorageClass()); err != nil {
				t.Fatalf("recreate the StorageClass: %v", err)
			}
			mustReconcile(t, r, dep, "pass with the StorageClass back")
			assertTemplateRestoresFrom(t, c, dep, servedDS)
			cond := assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonSwapFailed)
			if !strings.Contains(cond.Message, failedDS.Name) || !strings.Contains(cond.Message, servedDS.Name) ||
				!strings.Contains(cond.Message, "given up on in an earlier pass") {
				t.Errorf("DatasetUpToDate message %q does not say which swap was given up on earlier", cond.Message)
			}
			assertFailedSwapDataset(t, c, dep, failedDS.Name)

			scaleTo(t, c, dep, 1)
			mustReconcile(t, r, dep, "pass at one replica")
			assertTemplateRestoresFrom(t, c, dep, servedDS)
			assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonSwapFailed)
		})
	}
}

// A SwapFailed written by an operator from before status.datasetSwap.failedDataset
// existed names no dataset. It is about the current target, above zero and at zero: the template stays
// on the served dataset, the first pass names the failed dataset, and a scale-up
// starts the pod on the served dataset.
func TestDeployKeepsASwapFailedThatNamesNoDataset(t *testing.T) {
	for _, tc := range []struct {
		name     string
		replicas int32
	}{
		{"above zero", 1},
		{"at zero", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dep, servedDS, live := swapFixture()
			failedDS := builtDataset(dep)
			markSwapFailedFromAnOlderOperator(dep)
			dep.Spec.Serving.Replicas = ptr.To(tc.replicas)
			c, s, rec := fakeClusterWith(t, dep, servedDS, failedDS, live)
			r := newDeployReconciler(c, s, rec)

			mustReconcile(t, r, dep, "first pass of the upgraded operator")
			assertTemplateRestoresFrom(t, c, dep, servedDS)
			assertServingReplicas(t, c, dep, tc.replicas)
			assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonSwapFailed)
			assertFailedSwapDataset(t, c, dep, failedDS.Name)

			scaleTo(t, c, dep, 2)
			mustReconcile(t, r, dep, "pass after the scale-up")
			assertTemplateRestoresFrom(t, c, dep, servedDS)

			// Its failure time is unknown, so it is never retried.
			setServingStatus(t, c, dep, rolledOutStatus())
			stepClock(t, r, 7*24*time.Hour)
			mustReconcile(t, r, dep, "a week later")
			assertTemplateRestoresFrom(t, c, dep, servedDS)
			assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonSwapFailed)
		})
	}
}

// A SwapFailed from an operator from before the field existed names no dataset. A target that was served, or
// is kept in the history, never failed a swap, so a rollback made while no operator
// ran is not blocked: the template moves to it and no failed dataset is recorded.
func TestDeployASwapFailedThatNamesNoDatasetDoesNotBlockARollback(t *testing.T) {
	t.Run("back to the served dataset", func(t *testing.T) {
		dep, servedDS, live := servedFixture()
		markSwapFailedFromAnOlderOperator(dep)
		c, s, rec := fakeClusterWith(t, dep, servedDS, live)

		mustReconcile(t, newDeployReconciler(c, s, rec), dep, "first pass of the upgraded operator")
		assertTemplateRestoresFrom(t, c, dep, servedDS)
		assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
		assertFailedSwapDataset(t, c, dep, "")
	})
	t.Run("to a dataset kept in the history", func(t *testing.T) {
		dep := unitOSRMDeployment()
		keptDS := builtDataset(dep)
		keptSpec := *dep.Spec.Dataset.DeepCopy()
		retargetDatasetSpec(dep)
		servedDS := builtDataset(dep)
		markServed(dep, servedDS)
		dep.Status.History = []osrmv1alpha1.PreviousDataset{{Dataset: keptDS.Name}}
		dep.Spec.Dataset = keptSpec
		markSwapFailedFromAnOlderOperator(dep)
		live := liveServingDeployment(dep, servedDS, 1, rolledOutStatus())
		c, s, rec := fakeClusterWith(t, dep, servedDS, keptDS, live)

		mustReconcile(t, newDeployReconciler(c, s, rec), dep, "first pass of the upgraded operator")
		assertTemplateRestoresFrom(t, c, dep, keptDS)
		assertFailedSwapDataset(t, c, dep, "")
	})
}

// An edit at zero that moves the target is a new target, not the failed one: it
// builds, then takes the template at zero as any edit does.
func TestDeployAtZeroAnEditPastAFailedSwapProceeds(t *testing.T) {
	dep, servedDS, live := swapFixture()
	failedDS := builtDataset(dep)
	markSwapFailed(dep)
	atZero(dep)
	c, s, rec := fakeClusterWith(t, dep, servedDS, failedDS, live)
	r := newDeployReconciler(c, s, rec)

	editSpec(t, c, dep, func(got *osrmv1alpha1.OSRMDeployment) { got.Spec.Dataset.SourceDate = newestDate })
	mustReconcile(t, r, dep, "pass after the edit")
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonBuildingDataset)
	newTarget := ownedDataset(getDeploy(t, c, dep))
	markBuilt(t, c, dep, newTarget)
	mustReconcile(t, r, dep, "pass with the new target built")

	assertTemplateRestoresFrom(t, c, dep, newTarget)
	assertServingReplicas(t, c, dep, 0)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
}

// The failed swap is about the failed dataset, not about the next target. An edit at
// zero to a dataset that is already built moves the template to it at zero, as any
// built target does, and DatasetUpToDate names that dataset rather than repeating the
// old failure. The scale-up then starts the pods on it.
func TestDeployAtZeroAnEditToABuiltDatasetMovesTheTemplate(t *testing.T) {
	dep, servedDS, live := swapFixture()
	failedDS := builtDataset(dep)
	markSwapFailed(dep)
	atZero(dep)
	builtDS := builtDatasetForDate(dep, newestDate)
	c, s, rec := fakeClusterWith(t, dep, servedDS, failedDS, builtDS, live)
	r := newDeployReconciler(c, s, rec)

	editSpec(t, c, dep, func(got *osrmv1alpha1.OSRMDeployment) { got.Spec.Dataset.SourceDate = newestDate })
	mustReconcile(t, r, dep, "pass after the edit")
	assertTemplateRestoresFrom(t, c, dep, builtDS)
	cond := assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
	if !strings.Contains(cond.Message, builtDS.Name) {
		t.Errorf("DatasetUpToDate message %q does not name the new target %q", cond.Message, builtDS.Name)
	}
	assertFailedSwapDataset(t, c, dep, "")

	scaleTo(t, c, dep, 2)
	mustReconcile(t, r, dep, "pass after the scale-up")
	assertTemplateRestoresFrom(t, c, dep, builtDS)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonRollingOut)
}

// ---------------------------------------------------------------------------
// Retrying a failed swap (proposal 0010): the same built dataset is applied again
// after spec.swapRetry.interval, a bounded number of times, and only while every
// serving pod runs the served dataset and is available.
// ---------------------------------------------------------------------------

// retriesOff sets spec.swapRetry.limit to 0: the first failed try is final, the
// behaviour from before retries. The rows pinning that held state set it.
func retriesOff(dep *osrmv1alpha1.OSRMDeployment) {
	dep.Spec.SwapRetry.Limit = ptr.To(int32(0))
}

// settleServing gives the serving Deployment a complete rollout of its current
// template. Unlike rolledOutStatus, the observed generation is the Deployment's own,
// so the next template change reads as a rollout under way, as on a real cluster.
func settleServing(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment) {
	t.Helper()
	status := rolledOutStatus()
	status.ObservedGeneration = servingDeploymentOf(t, c, dep).Generation
	setServingStatus(t, c, dep, status)
}

// retryFaults are the API failures a retry test switches on for a pass.
type retryFaults struct {
	// budgetApplyFails rejects the disruption budget's apply, the last write of the
	// serving pass.
	budgetApplyFails bool
	// serviceApplyFails rejects the Service's apply, the write right after the
	// Deployment's.
	serviceApplyFails bool
	// statusPatchFails rejects the OSRMDeployment's status patch, the last write of
	// the whole pass.
	statusPatchFails bool
}

var errStatusPatchRejected = errors.New("status patch rejected")

var errBudgetRejected = errors.New("admission webhook rejected the PodDisruptionBudget")

var errServiceRejected = errors.New("admission webhook rejected the Service")

// stillFailingLater names a later pass in a test whose fault stays on.
const stillFailingLater = "a later pass, still failing"

// retryInterceptor makes the fake client move a Deployment's metadata.generation
// when an apply changes its pod template, as the API server does, and injects
// faults. Without the bump a retry's apply would leave the previous rollout's status
// looking complete for the new template.
func retryInterceptor(faults *retryFaults) interceptor.Funcs {
	return interceptor.Funcs{SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string,
		obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
		if _, isDeploy := obj.(*osrmv1alpha1.OSRMDeployment); isDeploy && faults.statusPatchFails {
			return errStatusPatchRejected
		}
		return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
	}, Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration,
		opts ...client.ApplyOption) error {
		if _, isBudget := obj.(*policyv1ac.PodDisruptionBudgetApplyConfiguration); isBudget && faults.budgetApplyFails {
			return errBudgetRejected
		}
		if _, isService := obj.(*corev1ac.ServiceApplyConfiguration); isService && faults.serviceApplyFails {
			return errServiceRejected
		}
		ac, ok := obj.(*appsv1ac.DeploymentApplyConfiguration)
		if !ok {
			return c.Apply(ctx, obj, opts...)
		}
		key := types.NamespacedName{Namespace: *ac.Namespace, Name: *ac.Name}
		before := &appsv1.Deployment{}
		if err := c.Get(ctx, key, before); client.IgnoreNotFound(err) != nil {
			return err
		}
		if err := c.Apply(ctx, obj, opts...); err != nil {
			return err
		}
		after := &appsv1.Deployment{}
		if err := c.Get(ctx, key, after); err != nil {
			return err
		}
		if equality.Semantic.DeepEqual(before.Spec.Template, after.Spec.Template) {
			return nil
		}
		after.Generation = before.Generation + 1
		if err := c.Update(ctx, after); err != nil {
			return err
		}
		// Apply hands the server's view back through obj; it must carry the bump too.
		ac.WithGeneration(after.Generation)
		return nil
	}}
}

// retryFakeCluster is fakeClusterWith on a client whose applies move a Deployment's
// generation on a template change.
func retryFakeCluster(t *testing.T, dep *osrmv1alpha1.OSRMDeployment, faults *retryFaults,
	objs ...client.Object) (client.Client, *runtime.Scheme, *events.FakeRecorder) {
	t.Helper()
	s := deployUnitScheme(t)
	all := append([]client.Object{dep, wffcStorageClass(), defaultSnapshotClass()}, objs...)
	c := deployFakeClientBuilder(s).WithObjects(all...).WithInterceptorFuncs(retryInterceptor(faults)).Build()
	return c, s, events.NewFakeRecorder(10)
}

// progressDeadlineExceeded is the Deployment controller's reason for a stalled rollout.
const progressDeadlineExceeded = "ProgressDeadlineExceeded"

// swapResultLabel is the label of osrm_deployment_swaps_total that names the outcome.
const swapResultLabel = "result"

// retryInterval is the short spec.swapRetry.interval the retry rows set.
const retryInterval = 2 * time.Minute

// retryCluster is a fake cluster with one deployment whose swap from servedDS to
// failedDS failed, and the reconciler that runs it.
type retryCluster struct {
	c                  client.Client
	r                  *OSRMDeploymentReconciler
	rec                *events.FakeRecorder
	reg                *prometheus.Registry
	dep                *osrmv1alpha1.OSRMDeployment
	servedDS, failedDS *osrmv1alpha1.OSRMDataset
	faults             *retryFaults
}

// failedSwapCluster is a cluster right after a pass gave the swap to failedDS up:
// the template is back on servedDS, whose pods are all available again. The
// deployment retries every retryInterval, at most limit times.
func failedSwapCluster(t *testing.T, limit int32) retryCluster {
	t.Helper()
	return failedSwapClusterWith(t, limit, func(*osrmv1alpha1.OSRMDeployment) {})
}

// failedSwapClusterWith is failedSwapCluster with spec changes on top.
func failedSwapClusterWith(t *testing.T, limit int32, edit func(*osrmv1alpha1.OSRMDeployment)) retryCluster {
	t.Helper()
	k := stalledSwapCluster(t, limit, edit)
	mustReconcile(t, k.r, k.dep, "pass that gives the swap up")
	assertTemplateRestoresFrom(t, k.c, k.dep, k.servedDS)
	settleServing(t, k.c, k.dep)
	drainEvent(k.rec)
	return k
}

// stalledSwapCluster is a cluster whose first swap, from servedDS to failedDS, has
// stalled and no pass has seen it yet. extra objects are added to the cluster.
func stalledSwapCluster(t *testing.T, limit int32, edit func(*osrmv1alpha1.OSRMDeployment),
	extra ...client.Object) retryCluster {
	t.Helper()
	dep, servedDS, _ := swapFixture()
	dep.Spec.SwapRetry = osrmv1alpha1.SwapRetrySpec{Limit: ptr.To(limit),
		Interval: &metav1.Duration{Duration: retryInterval}}
	edit(dep)
	failedDS := builtDataset(dep)
	stalledOnFailed := liveServingDeployment(dep, failedDS, 2, stalledStatus(1))
	faults := &retryFaults{}
	objs := append([]client.Object{servedDS, failedDS, stalledOnFailed}, extra...)
	c, s, rec := retryFakeCluster(t, dep, faults, objs...)
	r := newDeployReconciler(c, s, rec)
	reg := prometheus.NewRegistry()
	r.Metrics = metrics.New(reg)
	return retryCluster{c: c, r: r, rec: rec, reg: reg, dep: dep, servedDS: servedDS, failedDS: failedDS,
		faults: faults}
}

// startedRetryCluster is failedSwapCluster after the retry came due and started.
func startedRetryCluster(t *testing.T, limit int32) retryCluster {
	t.Helper()
	return startedRetryClusterWith(t, limit, func(*osrmv1alpha1.OSRMDeployment) {})
}

// startedRetryClusterWith is startedRetryCluster with spec changes on top.
func startedRetryClusterWith(t *testing.T, limit int32, edit func(*osrmv1alpha1.OSRMDeployment)) retryCluster {
	t.Helper()
	k := failedSwapClusterWith(t, limit, edit)
	stepClock(t, k.r, retryInterval)
	mustReconcile(t, k.r, k.dep, "pass that starts the retry")
	assertTemplateRestoresFrom(t, k.c, k.dep, k.failedDS)
	setServingStatus(t, k.c, k.dep, stalledStatus(0))
	return k
}

func stepClock(t *testing.T, r *OSRMDeploymentReconciler, d time.Duration) {
	t.Helper()
	clk, ok := r.Clock.(*clocktesting.FakeClock)
	if !ok {
		t.Fatalf("reconciler clock is %T, want a fake clock", r.Clock)
	}
	clk.Step(d)
}

func retryPlanOf(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment) osrmv1alpha1.DatasetSwapStatus {
	t.Helper()
	return getDeploy(t, c, dep).Status.DatasetSwap
}

// assertRetryPlan compares status.datasetSwap field by field; times compare at the
// second the API stores them with.
func assertRetryPlan(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment,
	want osrmv1alpha1.DatasetSwapStatus) {
	t.Helper()
	got := retryPlanOf(t, c, dep)
	if got.FailedDataset != want.FailedDataset || got.Attempts != want.Attempts ||
		!sameSecond(got.LastFailureTime, want.LastFailureTime) ||
		!sameSecond(got.NextRetryTime, want.NextRetryTime) ||
		!sameSecond(got.RetryStartTime, want.RetryStartTime) {
		t.Errorf("status.datasetSwap = %+v, want %+v", got, want)
	}
}

func sameSecond(a, b *metav1.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Unix() == b.Unix()
}

func revertedSwaps(t *testing.T, reg prometheus.Gatherer) float64 {
	t.Helper()
	got, _ := sampleValue(t, reg, "osrm_deployment_swaps_total", map[string]string{swapResultLabel: "reverted"})
	return got
}

// Before the interval passes the failed swap is held on the served dataset, and the
// operator wakes when the retry is due.
func TestDeployRetryPendingWaitsForTheInterval(t *testing.T) {
	k := failedSwapCluster(t, 3)
	c := k.c
	r := k.r
	rec := k.rec
	dep := k.dep
	servedDS := k.servedDS
	failedDS := k.failedDS
	plan := retryPlanOf(t, c, dep)

	stepClock(t, r, time.Minute)
	result := mustReconcile(t, r, dep, "pass before the retry is due")

	assertTemplateRestoresFrom(t, c, dep, servedDS)
	assertDeployReadyTrue(t, c, dep)
	cond := assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonSwapRetryPending)
	if !strings.Contains(cond.Message, "Retry 1 of 3 at 2026-09-12T12:02:00Z") {
		t.Errorf("message %q does not say when retry 1 of 3 is due", cond.Message)
	}
	assertRetryPlan(t, c, dep, plan)
	if plan.FailedDataset != failedDS.Name {
		t.Errorf("failed dataset = %q, want %q", plan.FailedDataset, failedDS.Name)
	}
	if result.RequeueAfter != time.Minute {
		t.Errorf("RequeueAfter = %v, want the minute left until the retry", result.RequeueAfter)
	}
	assertNoEvent(t, rec)
}

// Once due, with every pod on the served dataset and available, the same built
// dataset is applied again: no new dataset, no build.
func TestDeployRetryStartsWhenDue(t *testing.T) {
	k := failedSwapCluster(t, 3)
	c := k.c
	r := k.r
	rec := k.rec
	dep := k.dep
	failedDS := k.failedDS
	datasets := datasetCount(t, c, dep)

	stepClock(t, r, retryInterval)
	mustReconcile(t, r, dep, "pass when the retry is due")

	assertTemplateRestoresFrom(t, c, dep, failedDS)
	assertDeployReadyTrue(t, c, dep)
	cond := assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonRollingOut)
	if want := fmt.Sprintf("Retrying the swap to dataset %q (retry 1 of 3)", failedDS.Name); cond.Message != want {
		t.Errorf("message = %q, want %q", cond.Message, want)
	}
	assertRetryPlan(t, c, dep, osrmv1alpha1.DatasetSwapStatus{FailedDataset: failedDS.Name, Attempts: 1,
		LastFailureTime: metaTime(trackingNow), RetryStartTime: metaTime(trackingNow.Add(retryInterval))})
	if got := datasetCount(t, c, dep); got != datasets {
		t.Errorf("datasets = %d, want %d: a retry builds nothing", got, datasets)
	}
	assertNoEvent(t, rec)
}

// A due retry waits while the served pods are not all available.
func TestDeployRetryWaitsForServingPods(t *testing.T) {
	k := failedSwapCluster(t, 3)
	c := k.c
	r := k.r
	dep := k.dep
	servedDS := k.servedDS
	setServingStatus(t, c, dep, appsv1.DeploymentStatus{ObservedGeneration: 999, Replicas: 1, UpdatedReplicas: 1})

	stepClock(t, r, retryInterval)
	mustReconcile(t, r, dep, "pass with the retry due and no pod available")

	assertTemplateRestoresFrom(t, c, dep, servedDS)
	cond := assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonSwapRetryPending)
	want := fmt.Sprintf("Retry 1 of 3 is due and starts once every serving pod runs dataset %q and is available",
		servedDS.Name)
	if !strings.Contains(cond.Message, want) {
		t.Errorf("message %q does not contain %q", cond.Message, want)
	}
}

// A retry never starts from zero replicas. It waits at zero, the scale-up starts the
// pods on the served dataset, and the retry starts once they are available.
func TestDeployAtZeroRetryWaitsForTheScaleUp(t *testing.T) {
	k := failedSwapCluster(t, 3)
	c := k.c
	r := k.r
	dep := k.dep
	servedDS := k.servedDS
	failedDS := k.failedDS
	scaleTo(t, c, dep, 0)
	stepClock(t, r, retryInterval)

	mustReconcile(t, r, dep, "pass at zero with the retry due")
	assertTemplateRestoresFrom(t, c, dep, servedDS)
	assertServingReplicas(t, c, dep, 0)
	assertScaledToZeroReady(t, c, dep)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonSwapRetryPending)
	setServingStatus(t, c, dep, noPods())

	scaleTo(t, c, dep, 1)
	mustReconcile(t, r, dep, "pass after the scale-up, pod starting")
	assertTemplateRestoresFrom(t, c, dep, servedDS)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonSwapRetryPending)

	settleServing(t, c, dep)
	mustReconcile(t, r, dep, "pass with the pod up on the served dataset")
	assertTemplateRestoresFrom(t, c, dep, failedDS)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonRollingOut)
}

// A retry under way is cut short by a scale to zero: the template goes back to the
// served dataset, so the scale-up never starts pods on the failed one. It is no
// failed try, and the retry is due again once pods serve.
func TestDeployRetryCutShortAtZero(t *testing.T) {
	k := startedRetryCluster(t, 3)
	c := k.c
	r := k.r
	rec := k.rec
	dep := k.dep
	servedDS := k.servedDS
	failedDS := k.failedDS

	scaleTo(t, c, dep, 0)
	mustReconcile(t, r, dep, "pass at zero mid-retry")

	assertTemplateRestoresFrom(t, c, dep, servedDS)
	assertServingReplicas(t, c, dep, 0)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonSwapRetryPending)
	assertRetryPlan(t, c, dep, osrmv1alpha1.DatasetSwapStatus{FailedDataset: failedDS.Name, Attempts: 1,
		LastFailureTime: metaTime(trackingNow), NextRetryTime: metaTime(trackingNow.Add(retryInterval))})
	if got := revertedSwaps(t, k.reg); got != 1 {
		t.Errorf("reverted swaps = %v, want 1: a retry cut short is no failed try", got)
	}
	assertNoEvent(t, rec)
}

// A retry whose rollout stalls is one more failed try: back to the served dataset,
// the count and the reverted counter move once, and the next retry is planned.
func TestDeployFailedRetryCountsTheAttempt(t *testing.T) {
	k := startedRetryCluster(t, 3)
	c := k.c
	r := k.r
	rec := k.rec
	dep := k.dep
	servedDS := k.servedDS
	failedDS := k.failedDS
	setServingStatus(t, c, dep, stalledStatus(1))

	stepClock(t, r, time.Minute)
	mustReconcile(t, r, dep, "pass that sees the retry stall")

	failedAt := trackingNow.Add(retryInterval + time.Minute)
	assertTemplateRestoresFrom(t, c, dep, servedDS)
	cond := assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonSwapRetryPending)
	if !strings.Contains(cond.Message, "Retry 2 of 3 at 2026-09-12T12:05:00Z") {
		t.Errorf("message %q does not plan retry 2 of 3", cond.Message)
	}
	assertRetryPlan(t, c, dep, osrmv1alpha1.DatasetSwapStatus{FailedDataset: failedDS.Name, Attempts: 2,
		LastFailureTime: metaTime(failedAt), NextRetryTime: metaTime(failedAt.Add(retryInterval))})
	if e := drainEvent(rec); !strings.Contains(e, string(EventSwapReverted)) {
		t.Errorf("expected a %s warning event, got %q", EventSwapReverted, e)
	}
	if got := revertedSwaps(t, k.reg); got != 2 {
		t.Errorf("reverted swaps = %v, want 2", got)
	}
}

// Right after a revert the cache can still show the stalled rollout toward the failed
// dataset. With no retry under way that stall is the failure already counted.
func TestDeployStaleStallAfterARevertIsNotCountedAgain(t *testing.T) {
	k := failedSwapCluster(t, 3)
	c := k.c
	r := k.r
	rec := k.rec
	dep := k.dep
	servedDS := k.servedDS
	failedDS := k.failedDS
	plan := retryPlanOf(t, c, dep)
	stale := servingDeploymentOf(t, c, dep)
	stale.Spec = liveServingDeployment(dep, failedDS, 2, appsv1.DeploymentStatus{}).Spec
	if err := c.Update(context.Background(), stale); err != nil {
		t.Fatalf("seed the stale view: %v", err)
	}
	setServingStatus(t, c, dep, stalledStatus(1))

	mustReconcile(t, r, dep, "pass reading the stale stall")

	assertTemplateRestoresFrom(t, c, dep, servedDS)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonSwapRetryPending)
	assertRetryPlan(t, c, dep, plan)
	assertNoEvent(t, rec)
	if got := revertedSwaps(t, k.reg); got != 1 {
		t.Errorf("reverted swaps = %v, want 1", got)
	}
}

// After the last retry fails the swap is given up on, as with no retries: SwapFailed,
// no next retry, held on later passes.
func TestDeployLastRetryFailsGivesUp(t *testing.T) {
	k := startedRetryCluster(t, 1)
	c := k.c
	r := k.r
	rec := k.rec
	dep := k.dep
	servedDS := k.servedDS
	failedDS := k.failedDS
	setServingStatus(t, c, dep, stalledStatus(1))

	mustReconcile(t, r, dep, "pass that sees the last retry stall")
	assertTemplateRestoresFrom(t, c, dep, servedDS)
	cond := assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonSwapFailed)
	if !strings.Contains(cond.Message, "given up on after 2 attempts") {
		t.Errorf("message %q does not say every attempt failed", cond.Message)
	}
	assertRetryPlan(t, c, dep, osrmv1alpha1.DatasetSwapStatus{FailedDataset: failedDS.Name, Attempts: 2,
		LastFailureTime: metaTime(trackingNow.Add(retryInterval))})
	if e := drainEvent(rec); !strings.Contains(e, string(EventSwapReverted)) {
		t.Errorf("expected a %s warning event, got %q", EventSwapReverted, e)
	}
	if got := revertedSwaps(t, k.reg); got != 2 {
		t.Errorf("reverted swaps = %v, want 2", got)
	}

	settleServing(t, c, dep)
	stepClock(t, r, 24*time.Hour)
	result := mustReconcile(t, r, dep, "a day later")
	assertTemplateRestoresFrom(t, c, dep, servedDS)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonSwapFailed)
	if result.RequeueAfter != blockedPollInterval {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, blockedPollInterval)
	}
	assertNoEvent(t, rec)
}

// A retry whose rollout completes ends the failed swap: the dataset is served and
// status.datasetSwap is cleared in the same pass.
func TestDeployRetrySucceeds(t *testing.T) {
	k := startedRetryCluster(t, 3)
	c := k.c
	r := k.r
	dep := k.dep
	failedDS := k.failedDS
	settleServing(t, c, dep)

	mustReconcile(t, r, dep, "pass that sees the retry complete")

	assertTemplateRestoresFrom(t, c, dep, failedDS)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
	assertServed(t, c, dep, failedDS.Name)
	assertRetryPlan(t, c, dep, osrmv1alpha1.DatasetSwapStatus{})
	if got := revertedSwaps(t, k.reg); got != 1 {
		t.Errorf("reverted swaps = %v, want 1", got)
	}
}

// A replica change, by a person or by the autoscaler, changes nothing in the retry
// plan: no early retry, no reset.
func TestDeployReplicaChangeKeepsTheRetryPlan(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*osrmv1alpha1.OSRMDeployment)
	}{
		{"a user edits spec.serving.replicas", func(*osrmv1alpha1.OSRMDeployment) {}},
		{"the autoscaler writes the count", func(dep *osrmv1alpha1.OSRMDeployment) { enableAutoscaling(dep, 2, 9) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k := failedSwapCluster(t, 3)
			c := k.c
			r := k.r
			rec := k.rec
			dep := k.dep
			servedDS := k.servedDS
			editSpec(t, c, dep, tc.setup)
			plan := retryPlanOf(t, c, dep)

			scaleTo(t, c, dep, 3)
			mustReconcile(t, r, dep, "pass after the new count")

			assertTemplateRestoresFrom(t, c, dep, servedDS)
			assertServingReplicas(t, c, dep, 3)
			assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonSwapRetryPending)
			assertRetryPlan(t, c, dep, plan)
			assertNoEvent(t, rec)
		})
	}
}

// Status is the operator's only memory of the plan. A restarted operator reading
// nothing but the stored objects keeps it, and retries when it is due.
func TestDeployRetryPlanSurvivesAnOperatorRestart(t *testing.T) {
	k := failedSwapCluster(t, 3)
	before := k.c
	dep := k.dep
	servedDS := k.servedDS
	failedDS := k.failedDS
	stored := getDeploy(t, before, dep)
	reverted := servingDeploymentOf(t, before, dep)
	for _, obj := range []client.Object{stored, reverted} {
		obj.SetResourceVersion("")
	}
	plan := stored.Status.DatasetSwap

	after, s, rec := retryFakeCluster(t, stored, &retryFaults{}, servedDS, failedDS, reverted)
	restarted := newDeployReconciler(after, s, rec)
	stepClock(t, restarted, time.Minute)
	mustReconcile(t, restarted, dep, "first pass of the restarted operator")
	assertTemplateRestoresFrom(t, after, dep, servedDS)
	assertRetryPlan(t, after, dep, plan)

	stepClock(t, restarted, time.Minute)
	mustReconcile(t, restarted, dep, "pass when the retry is due")
	assertTemplateRestoresFrom(t, after, dep, failedDS)
	assertDatasetUpToDate(t, after, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonRollingOut)
}

// A new target ends the failed swap and its plan, as an edit always has.
func TestDeployNewTargetDropsThePendingRetry(t *testing.T) {
	k := failedSwapCluster(t, 3)
	c := k.c
	r := k.r
	dep := k.dep
	editSpec(t, c, dep, func(got *osrmv1alpha1.OSRMDeployment) { got.Spec.Dataset.SourceDate = "260101" })
	newTarget := builtDataset(getDeploy(t, c, dep))
	if err := c.Create(context.Background(), newTarget); err != nil {
		t.Fatalf("seed the new target: %v", err)
	}

	mustReconcile(t, r, dep, "pass after the edit")

	assertTemplateRestoresFrom(t, c, dep, newTarget)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonRollingOut)
	assertRetryPlan(t, c, dep, osrmv1alpha1.DatasetSwapStatus{})
}

// A newer tracked date ends the failed swap and its plan: the new dataset builds.
func TestDeployNewerDateDropsThePendingRetry(t *testing.T) {
	dep, servedDS, targetDS, live := failedSwapTrackingFixture()
	dep.Status.DatasetSwap.Attempts = 1
	dep.Status.DatasetSwap.LastFailureTime = metaTime(trackingNow.Add(-time.Hour))
	resolver := &stubResolver{date: newestDate}
	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, targetDS, live).Build()

	if _, err := reconcileDeploy(t, trackingReconciler(c, s, events.NewFakeRecorder(10), resolver), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonBuildingDataset)
	assertRetryPlan(t, c, dep, osrmv1alpha1.DatasetSwapStatus{})
}

// limit 0 is the behaviour from before retries: the first failure is final.
func TestDeployRetriesOffGivesUpAtOnce(t *testing.T) {
	k := failedSwapCluster(t, 0)
	c := k.c
	r := k.r
	dep := k.dep
	servedDS := k.servedDS
	failedDS := k.failedDS

	cond := assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonSwapFailed)
	for _, want := range []string{failedDS.Name, servedDS.Name, progressDeadlineExceeded,
		"not tried again while it stays the target"} {
		if !strings.Contains(cond.Message, want) {
			t.Errorf("SwapFailed message %q does not mention %q", cond.Message, want)
		}
	}
	assertRetryPlan(t, c, dep, osrmv1alpha1.DatasetSwapStatus{FailedDataset: failedDS.Name, Attempts: 1,
		LastFailureTime: metaTime(trackingNow)})

	stepClock(t, r, 7*24*time.Hour)
	mustReconcile(t, r, dep, "a week later")
	assertTemplateRestoresFrom(t, c, dep, servedDS)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonSwapFailed)
}

// Raising the limit after giving up plans a retry from the last failure, which is a
// way to retry by hand without a rebuild.
func TestDeployLimitRaisedAfterGivingUpRetries(t *testing.T) {
	k := failedSwapCluster(t, 0)
	c := k.c
	r := k.r
	dep := k.dep
	failedDS := k.failedDS
	editSpec(t, c, dep, func(got *osrmv1alpha1.OSRMDeployment) { got.Spec.SwapRetry.Limit = ptr.To(int32(1)) })
	stepClock(t, r, retryInterval)

	mustReconcile(t, r, dep, "pass after the limit was raised")

	assertTemplateRestoresFrom(t, c, dep, failedDS)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonRollingOut)
}

// An interval edit moves the next retry at once.
func TestDeployIntervalEditMovesTheNextRetry(t *testing.T) {
	k := failedSwapCluster(t, 3)
	c := k.c
	r := k.r
	dep := k.dep
	failedDS := k.failedDS
	editSpec(t, c, dep, func(got *osrmv1alpha1.OSRMDeployment) {
		got.Spec.SwapRetry.Interval = &metav1.Duration{Duration: time.Hour}
	})

	result := mustReconcile(t, r, dep, "pass after the interval edit")
	assertRetryPlan(t, c, dep, osrmv1alpha1.DatasetSwapStatus{FailedDataset: failedDS.Name, Attempts: 1,
		LastFailureTime: metaTime(trackingNow), NextRetryTime: metaTime(trackingNow.Add(time.Hour))})
	if result.RequeueAfter != time.Hour {
		t.Errorf("RequeueAfter = %v, want the hour left to the retry", result.RequeueAfter)
	}

	stepClock(t, r, time.Hour)
	mustReconcile(t, r, dep, "pass an hour later")
	assertTemplateRestoresFrom(t, c, dep, failedDS)
}

func withBudget(dep *osrmv1alpha1.OSRMDeployment) {
	dep.Spec.Serving.DisruptionBudget = &osrmv1alpha1.DisruptionBudgetSpec{MinAvailable: ptr.To(intstr.FromInt32(1))}
}

// A retry stalls and the pass reverts it, then the disruption budget's apply fails.
// The revert went out, so the pass still records the failed attempt before it
// returns the error.
func TestDeployFailedRetryRecordedWhenTheBudgetApplyFails(t *testing.T) {
	k := startedRetryClusterWith(t, 3, withBudget)
	c, r, rec, dep := k.c, k.r, k.rec, k.dep
	setServingStatus(t, c, dep, stalledStatus(1))
	stepClock(t, r, time.Minute)
	failedAt := trackingNow.Add(retryInterval + time.Minute)

	k.faults.budgetApplyFails = true
	if _, err := reconcileDeploy(t, r, dep); !errors.Is(err, errBudgetRejected) {
		t.Fatalf("pass that reverts the retry: err = %v, want the budget rejection", err)
	}
	assertTemplateRestoresFrom(t, c, dep, k.servedDS)
	assertRetryPlan(t, c, dep, osrmv1alpha1.DatasetSwapStatus{FailedDataset: k.failedDS.Name, Attempts: 2,
		LastFailureTime: metaTime(failedAt), NextRetryTime: metaTime(failedAt.Add(retryInterval))})
	if e := drainEvent(rec); !strings.Contains(e, string(EventSwapReverted)) {
		t.Errorf("expected a %s warning event, got %q", EventSwapReverted, e)
	}
	if got := revertedSwaps(t, k.reg); got != 2 {
		t.Errorf("reverted swaps = %v, want 2: the first attempt and the retry, once each", got)
	}
}

// With the budget's apply rejected on every pass, a retry that starts still records
// its start, so the next pass keeps it rolling out instead of reverting it uncounted.
func TestDeployRetryStartRecordedWhenTheBudgetApplyFails(t *testing.T) {
	k := failedSwapClusterWith(t, 3, withBudget)
	c, r, dep := k.c, k.r, k.dep
	stepClock(t, r, retryInterval)
	started := trackingNow.Add(retryInterval)

	k.faults.budgetApplyFails = true
	for _, pass := range []string{"pass that starts the retry", stillFailingLater} {
		if _, err := reconcileDeploy(t, r, dep); !errors.Is(err, errBudgetRejected) {
			t.Fatalf("%s: err = %v, want the budget rejection", pass, err)
		}
		assertTemplateRestoresFrom(t, c, dep, k.failedDS)
		assertRetryPlan(t, c, dep, osrmv1alpha1.DatasetSwapStatus{FailedDataset: k.failedDS.Name, Attempts: 1,
			LastFailureTime: metaTime(trackingNow), RetryStartTime: metaTime(started)})
	}
}

// The first swap stalls and the pass reverts it, then the Service's apply fails. The
// revert went out, so the pass records the failed attempt, and later passes keep the
// served dataset instead of applying the failed one again.
func TestDeployFirstFailedSwapRecordedWhenTheServiceApplyFails(t *testing.T) {
	k := stalledSwapCluster(t, 3, func(*osrmv1alpha1.OSRMDeployment) {})
	k.faults.serviceApplyFails = true
	for _, pass := range []string{"pass that reverts the swap", stillFailingLater} {
		if _, err := reconcileDeploy(t, k.r, k.dep); !errors.Is(err, errServiceRejected) {
			t.Fatalf("%s: err = %v, want the Service rejection", pass, err)
		}
		assertFirstFailedSwapRecordedOnce(t, k, pass)
		settleServing(t, k.c, k.dep)
	}
}

// The same with a same-named Service the deployment does not own: the conflict ends
// the pass after the revert went out, and the failed attempt is still recorded.
func TestDeployFirstFailedSwapRecordedOnAServiceConflict(t *testing.T) {
	dep, _, _ := swapFixture()
	foreign := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: serving.GetServiceName(dep), Namespace: dep.Namespace}}
	k := stalledSwapCluster(t, 3, func(*osrmv1alpha1.OSRMDeployment) {}, foreign)
	for _, pass := range []string{"pass that reverts the swap", "a later pass, still in conflict"} {
		if _, err := reconcileDeploy(t, k.r, k.dep); err != nil {
			t.Fatalf("%s: unexpected error: %v", pass, err)
		}
		assertDeployReadyFalse(t, k.c, k.dep, osrmv1alpha1.DeployReasonServiceConflict)
		assertFirstFailedSwapRecordedOnce(t, k, pass)
		settleServing(t, k.c, k.dep)
	}
}

// assertFirstFailedSwapRecordedOnce checks that the first stalled swap is reverted,
// recorded as attempt 1 at trackingNow, and counted once.
func assertFirstFailedSwapRecordedOnce(t *testing.T, k retryCluster, pass string) {
	t.Helper()
	assertTemplateRestoresFrom(t, k.c, k.dep, k.servedDS)
	assertRetryPlan(t, k.c, k.dep, osrmv1alpha1.DatasetSwapStatus{FailedDataset: k.failedDS.Name, Attempts: 1,
		LastFailureTime: metaTime(trackingNow), NextRetryTime: metaTime(trackingNow.Add(retryInterval))})
	if got := revertedSwaps(t, k.reg); got != 1 {
		t.Errorf("%s: reverted swaps = %v, want 1", pass, got)
	}
}

// With the Service's apply rejected on every pass, a retry that starts still records
// its start, so the next pass keeps it rolling out instead of reverting it uncounted.
func TestDeployRetryStartRecordedWhenTheServiceApplyFails(t *testing.T) {
	k := failedSwapCluster(t, 3)
	c, r, dep := k.c, k.r, k.dep
	stepClock(t, r, retryInterval)
	started := trackingNow.Add(retryInterval)

	k.faults.serviceApplyFails = true
	for _, pass := range []string{"pass that starts the retry", stillFailingLater} {
		if _, err := reconcileDeploy(t, r, dep); !errors.Is(err, errServiceRejected) {
			t.Fatalf("%s: err = %v, want the Service rejection", pass, err)
		}
		assertTemplateRestoresFrom(t, c, dep, k.failedDS)
		assertRetryPlan(t, c, dep, osrmv1alpha1.DatasetSwapStatus{FailedDataset: k.failedDS.Name, Attempts: 1,
			LastFailureTime: metaTime(trackingNow), RetryStartTime: metaTime(started)})
	}
}

// A retry stalls and the pass reverts it, but the status patch fails, so its record
// is lost. The next pass finds the template back on the served dataset and counts
// that attempt then, once, instead of applying the failed dataset again.
func TestDeployFailedRetryCountedWhenTheStatusPatchFails(t *testing.T) {
	k := startedRetryCluster(t, 3)
	c, r, rec, dep := k.c, k.r, k.rec, k.dep
	started := trackingNow.Add(retryInterval)
	setServingStatus(t, c, dep, stalledStatus(1))
	stepClock(t, r, time.Minute)

	k.faults.statusPatchFails = true
	if _, err := reconcileDeploy(t, r, dep); !errors.Is(err, errStatusPatchRejected) {
		t.Fatalf("pass that reverts the retry: err = %v, want the status patch rejection", err)
	}
	assertTemplateRestoresFrom(t, c, dep, k.servedDS)
	assertRetryPlan(t, c, dep, osrmv1alpha1.DatasetSwapStatus{FailedDataset: k.failedDS.Name, Attempts: 1,
		LastFailureTime: metaTime(trackingNow), RetryStartTime: metaTime(started)})
	drainEvent(rec)

	k.faults.statusPatchFails = false
	settleServing(t, c, dep)
	stepClock(t, r, 10*time.Second)
	mustReconcile(t, r, dep, "pass that finds the retry reverted")
	foundAt := started.Add(time.Minute + 10*time.Second)
	assertTemplateRestoresFrom(t, c, dep, k.servedDS)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonSwapRetryPending)
	assertRetryPlan(t, c, dep, osrmv1alpha1.DatasetSwapStatus{FailedDataset: k.failedDS.Name, Attempts: 2,
		LastFailureTime: metaTime(foundAt), NextRetryTime: metaTime(foundAt.Add(retryInterval))})
	if e := drainEvent(rec); !strings.Contains(e, string(EventSwapReverted)) {
		t.Errorf("expected a %s warning event, got %q", EventSwapReverted, e)
	}

	mustReconcile(t, r, dep, "a later pass")
	assertTemplateRestoresFrom(t, c, dep, k.servedDS)
	assertRetryPlan(t, c, dep, osrmv1alpha1.DatasetSwapStatus{FailedDataset: k.failedDS.Name, Attempts: 2,
		LastFailureTime: metaTime(foundAt), NextRetryTime: metaTime(foundAt.Add(retryInterval))})
}

// A serving Deployment deleted while a retry rolls out is recreated on the served
// dataset, never with every pod on the dataset that failed. The retry is cut short,
// not counted, and due again at once.
func TestDeployDeletedDeploymentCutsARetryShort(t *testing.T) {
	k := startedRetryCluster(t, 3)
	c, r, dep := k.c, k.r, k.dep
	started := trackingNow.Add(retryInterval)
	deleteServingDeployment(t, c, dep)

	mustReconcile(t, r, dep, "pass after the Deployment was deleted")
	assertTemplateRestoresFrom(t, c, dep, k.servedDS)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonSwapRetryPending)
	assertRetryPlan(t, c, dep, osrmv1alpha1.DatasetSwapStatus{FailedDataset: k.failedDS.Name, Attempts: 1,
		LastFailureTime: metaTime(trackingNow), NextRetryTime: metaTime(started)})
	if got := revertedSwaps(t, k.reg); got != 1 {
		t.Errorf("reverted swaps = %v, want 1: a retry cut short is not a failed attempt", got)
	}
}

func deleteServingDeployment(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment) {
	t.Helper()
	live := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: serving.GetServingName(dep), Namespace: dep.Namespace}}
	if err := c.Delete(context.Background(), live); err != nil {
		t.Fatalf("deleting the serving Deployment: %v", err)
	}
}

// A retry under way finishes after its limit is lowered, so the count can pass the
// limit; the message then gives no total smaller than the retry number.
func TestRetryNumber(t *testing.T) {
	cases := []struct {
		name     string
		limit    int32
		attempts int32
		want     string
	}{
		{"first retry", 3, 1, "1 of 3"},
		{"last retry", 3, 3, "3 of 3"},
		{"limit lowered under a retry", 1, 2, "2"},
		{"retries turned off under a retry", 0, 1, "1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dep := unitOSRMDeployment()
			dep.Spec.SwapRetry.Limit = ptr.To(tc.limit)
			got := retryNumber(dep, osrmv1alpha1.DatasetSwapStatus{Attempts: tc.attempts})
			if got != tc.want {
				t.Errorf("retryNumber = %q, want %q", got, tc.want)
			}
		})
	}
}
