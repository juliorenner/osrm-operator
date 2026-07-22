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
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/storage"
)

var _ = Describe("OSRMDataset Controller", func() {
	Context("When reconciling a resource", func() {
		const (
			resourceName = "test-resource"
		)

		var (
			testNamespace      string
			typeNamespacedName types.NamespacedName
			pvcKey             types.NamespacedName
		)

		ctx := context.Background()

		osrmdataset := &osrmv1alpha1.OSRMDataset{}

		BeforeEach(func() {
			testNamespace = fmt.Sprintf("test-%s", rand.String(8))
			typeNamespacedName = types.NamespacedName{
				Name:      resourceName,
				Namespace: testNamespace,
			}
			pvcKey = client.ObjectKey{Name: storage.GetBuildStorageName(resourceName), Namespace: testNamespace}

			Expect(k8sClient.Create(ctx, &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{Name: testNamespace},
			})).To(Succeed())

			By("creating the custom resource for the Kind OSRMDataset")
			err := k8sClient.Get(ctx, typeNamespacedName, osrmdataset)
			if err != nil && errors.IsNotFound(err) {
				resource := &osrmv1alpha1.OSRMDataset{
					ObjectMeta: metav1.ObjectMeta{
						Name:      resourceName,
						Namespace: testNamespace,
					},
					Spec: osrmv1alpha1.OSRMDatasetSpec{
						Region:  "europe/germany",
						Profile: "car",
						// Algorithm:      "ch",
						// BackendVersion: "v5.27.0",
						// SourceDate: "260713",
						Storage: osrmv1alpha1.StorageSpec{
							StorageClassName: "standard",
							Size:             resource.MustParse("10Gi"),
						},
					},
				}
				Expect(k8sClient.Create(ctx, resource)).To(Succeed())
			}
		})

		It("should successfully reconcile the resource", func() {
			By("Reconciling the created resource")
			controllerReconciler := &OSRMDatasetReconciler{
				Client:         k8sClient,
				Scheme:         k8sClient.Scheme(),
				StorageHandler: storage.New(k8sClient, k8sClient.Scheme()),
			}

			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: typeNamespacedName,
			})
			Expect(err).ToNot(HaveOccurred())

			pvc := &corev1.PersistentVolumeClaim{}
			pvcErr := k8sClient.Get(ctx, pvcKey, pvc)
			Expect(pvcErr).ToNot(HaveOccurred())
			Expect(pvc.OwnerReferences).To(HaveLen(1))
			Expect(pvc.OwnerReferences[0].Kind).To(Equal("OSRMDataset"))
		})
	})
})
