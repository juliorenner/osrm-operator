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
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/dataset"
	"github.com/juliorenner/osrm-operator/internal/serving"
	"github.com/juliorenner/osrm-operator/internal/snapshot"
	"github.com/juliorenner/osrm-operator/internal/storage"
)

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
							Region:         "europe/monaco",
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
			controllerReconciler := &OSRMDeploymentReconciler{
				Client:          k8sClient,
				Scheme:          k8sClient.Scheme(),
				StorageHandler:  storage.New(k8sClient, k8sClient.Scheme()),
				SnapshotHandler: snapshot.New(k8sClient, k8sClient.Scheme()),
				DatasetHandler:  dataset.New(k8sClient, k8sClient.Scheme()),
				ServingHandler:  serving.New(k8sClient, k8sClient.Scheme()),
				Recorder:        events.NewFakeRecorder(10),
			}

			result, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: typeNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())

			// envtest has no StorageClass, so the storage-prerequisite gate (KTD5)
			// reports StorageClassNotFound and polls with terminalRequeueAfter.
			Expect(result.RequeueAfter).To(Equal(terminalRequeueAfter))
			Expect(k8sClient.Get(ctx, typeNamespacedName, osrmdeployment)).To(Succeed())
			cond := apimeta.FindStatusCondition(osrmdeployment.Status.Conditions, string(ConditionReady))
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal(string(DeployReasonStorageClassNotFound)))
		})
	})

	Context("API validation", func() {
		ctx := context.Background()

		newDeployment := func(name string) *osrmv1alpha1.OSRMDeployment {
			return &osrmv1alpha1.OSRMDeployment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      name,
					Namespace: resourceNamespace,
				},
				Spec: osrmv1alpha1.OSRMDeploymentSpec{
					Dataset: osrmv1alpha1.DatasetSpec{
						Region:         "europe/monaco",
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
		}

		It("should accept a valid resource", func() {
			deployment := newDeployment("valid-name")
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
		})

		It("should reject a metadata.name longer than 53 characters", func() {
			// 54 chars: still a valid DNS subdomain, but over the cap that keeps
			// child resource names and label values within their limits.
			deployment := newDeployment(strings.Repeat("a", 54))
			err := k8sClient.Create(ctx, deployment)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("metadata.name must be at most 53 characters"))
		})

		It("should reject an empty backendVersion", func() {
			deployment := newDeployment("empty-backend-version")
			deployment.Spec.Dataset.BackendVersion = ""
			err := k8sClient.Create(ctx, deployment)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("backendVersion"))
		})

		It("should reject a malformed backendVersion", func() {
			deployment := newDeployment("malformed-backend-version")
			deployment.Spec.Dataset.BackendVersion = "bad tag!"
			err := k8sClient.Create(ctx, deployment)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("backendVersion"))
		})
	})
})
