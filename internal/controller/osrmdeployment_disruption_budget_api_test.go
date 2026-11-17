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
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/serving"
)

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

		// The row: a budget the operator owns is recreated after someone — a person,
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
			// Gone, so the recreate below cannot be the original object still lying
			// around: a Get that never failed would make the assertion vacuous.
			Eventually(func() bool {
				return apierrors.IsNotFound(
					k8sClient.Get(ctx, budgetKey(deployment), &policyv1.PodDisruptionBudget{}))
			}, 30*time.Second, 200*time.Millisecond).Should(BeTrue())

			recreated := &policyv1.PodDisruptionBudget{}
			Eventually(func() error {
				return k8sClient.Get(ctx, budgetKey(deployment), recreated)
			}, 30*time.Second, 200*time.Millisecond).Should(Succeed(),
				"deleting the owned disruption budget must wake a pass that puts it back")
			Expect(recreated.UID).NotTo(Equal(created.UID),
				"a new object, not the one the spec deleted")
			Expect(metav1.IsControlledBy(recreated, deployment)).To(BeTrue())
			Expect(recreated.Spec.MinAvailable).To(HaveValue(Equal(intstr.FromInt32(1))))
		})
	})
})
