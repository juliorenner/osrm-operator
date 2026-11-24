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
	"k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/dataset"
	"github.com/juliorenner/osrm-operator/internal/serving"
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
		Scheme:         k8sClient.Scheme(),
		DatasetHandler: dataset.New(k8sClient, k8sClient.Scheme()),
		ServingHandler: serving.New(k8sClient),
		UpgradeHandler: upgrade.New(&stubResolver{err: errUpstreamDown},
			clocktesting.NewFakeClock(trackingNow)),
		Recorder: events.NewFakeRecorder(10),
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
			if err != nil && errors.IsNotFound(err) {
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
			// reports StorageClassNotFound and polls with terminalRequeueAfter.
			Expect(result.RequeueAfter).To(Equal(terminalRequeueAfter))
			Expect(k8sClient.Get(ctx, typeNamespacedName, osrmdeployment)).To(Succeed())
			cond := apimeta.FindStatusCondition(osrmdeployment.Status.Conditions, string(osrmv1alpha1.DeployConditionReady))
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal(string(osrmv1alpha1.DeployReasonStorageClassNotFound)))
		})
	})
})
