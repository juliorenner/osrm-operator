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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/dataset"
	"github.com/juliorenner/osrm-operator/internal/serving"
	"github.com/juliorenner/osrm-operator/internal/upgrade"
	clocktesting "k8s.io/utils/clock/testing"
)

// Recovering an owned autoscaler someone deleted is the one behaviour that cannot be
// tested by calling Reconcile: it is the watch that has to notice, so these specs run
// a real manager against the API server. A pinned deployment's steady state requeues
// after nothing at all — the upgrade step returns no wake for a pinned date and the
// blocker poll is zero while the target is ready — so if the deletion does not wake a
// pass, no later pass comes along to repair it.
var _ = Describe("OSRMDeployment Controller", func() {
	Context("Owned autoscaler recovery", func() {
		// startManager runs the controller the way cmd/main.go wires it, watches
		// included, and stops it when the spec ends.
		startManager := func() {
			mgr, err := ctrl.NewManager(cfg, ctrl.Options{
				Scheme:  k8sClient.Scheme(),
				Metrics: metricsserver.Options{BindAddress: "0"},
			})
			Expect(err).NotTo(HaveOccurred())

			reconciler := &OSRMDeploymentReconciler{
				Client:         mgr.GetClient(),
				APIReader:      mgr.GetAPIReader(),
				Scheme:         mgr.GetScheme(),
				DatasetHandler: dataset.New(mgr.GetClient(), mgr.GetScheme()),
				ServingHandler: serving.New(mgr.GetClient()),
				UpgradeHandler: upgrade.New(&stubResolver{err: errUpstreamDown},
					clocktesting.NewFakeClock(trackingNow)),
				Recorder: events.NewFakeRecorder(100),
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

		// seedCluster creates what a serving pass needs: the storage prerequisites,
		// the deployment itself, and its target dataset already built.
		seedCluster := func(dep *osrmv1alpha1.OSRMDeployment) {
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

			// Built after the deployment exists, so its owner reference carries the
			// UID the ownership checks compare against.
			ds := builtDataset(dep)
			built := ds.Status.DeepCopy()
			Expect(k8sClient.Create(ctx, ds)).To(Succeed())
			ds.Status = *built
			Expect(k8sClient.Status().Update(ctx, ds)).To(Succeed())

			DeferCleanup(func() {
				for _, obj := range []client.Object{
					dep, ds, storageClass, snapshotClass,
					&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
						Name: serving.GetServingName(dep), Namespace: dep.Namespace}},
					&corev1.Service{ObjectMeta: metav1.ObjectMeta{
						Name: serving.GetServiceName(dep), Namespace: dep.Namespace}},
					&autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: metav1.ObjectMeta{
						Name: serving.GetAutoscalerName(dep), Namespace: dep.Namespace}},
				} {
					Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
				}
			})
		}

		autoscalerKey := func(dep *osrmv1alpha1.OSRMDeployment) client.ObjectKey {
			return client.ObjectKey{
				Name: serving.GetAutoscalerName(dep), Namespace: dep.Namespace,
			}
		}

		// quiesce waits until the operator stops writing: once the deployment's
		// resourceVersion holds still, no pass is in flight and none is queued, so
		// anything that happens next was woken by what the spec does next. Without
		// it a pass still settling could recreate the autoscaler and the spec would
		// pass with no watch at all.
		quiesce := func(dep *osrmv1alpha1.OSRMDeployment) {
			resourceVersion := func() string {
				fetched := &osrmv1alpha1.OSRMDeployment{}
				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dep), fetched)).To(Succeed())
				return fetched.ResourceVersion
			}
			Eventually(resourceVersion, 30*time.Second, 200*time.Millisecond).ShouldNot(BeEmpty())
			settled := resourceVersion()
			Consistently(resourceVersion, 3*time.Second, 300*time.Millisecond).Should(Equal(settled))
		}

		// The row: an autoscaler the operator owns is recreated after someone — a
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

			startManager()
			seedCluster(deployment)

			created := &autoscalingv2.HorizontalPodAutoscaler{}
			Eventually(func() error {
				return k8sClient.Get(ctx, autoscalerKey(deployment), created)
			}, 30*time.Second, 200*time.Millisecond).Should(Succeed(),
				"the operator should create the autoscaler for a servable deployment")
			Expect(created.Spec.ScaleTargetRef.Kind).To(Equal("OSRMDeployment"))

			quiesce(deployment)
			Expect(k8sClient.Delete(ctx, created)).To(Succeed())
			// Gone, so the recreate below cannot be the original object still lying
			// around: a Get that never failed would make the assertion vacuous.
			Eventually(func() bool {
				return apierrors.IsNotFound(
					k8sClient.Get(ctx, autoscalerKey(deployment), &autoscalingv2.HorizontalPodAutoscaler{}))
			}, 30*time.Second, 200*time.Millisecond).Should(BeTrue())

			recreated := &autoscalingv2.HorizontalPodAutoscaler{}
			Eventually(func() error {
				return k8sClient.Get(ctx, autoscalerKey(deployment), recreated)
			}, 30*time.Second, 200*time.Millisecond).Should(Succeed(),
				"deleting the owned autoscaler must wake a pass that puts it back")
			Expect(recreated.UID).NotTo(Equal(created.UID),
				"a new object, not the one the spec deleted")
			Expect(metav1.IsControlledBy(recreated, deployment)).To(BeTrue())
			Expect(ptr.Deref(recreated.Spec.MinReplicas, 0)).To(Equal(int32(2)))
		})
	})
})
