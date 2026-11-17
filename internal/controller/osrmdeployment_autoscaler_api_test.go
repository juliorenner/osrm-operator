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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/serving"
)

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
