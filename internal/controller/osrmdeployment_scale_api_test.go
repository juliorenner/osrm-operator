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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/serving"
)

// The status half of the scale subresource is the operator's to maintain, so these
// specs run real reconcile passes against the API server and read the result back
// through the subresource. The schema rules for the same fields are validated in
// osrmdeployment_serving_api_test.go.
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
