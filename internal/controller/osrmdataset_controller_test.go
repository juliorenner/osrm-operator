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

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/compiler"
	"github.com/juliorenner/osrm-operator/internal/snapshot"
	"github.com/juliorenner/osrm-operator/internal/storage"
)

var _ = Describe("OSRMDataset Controller", func() {
	Context("When reconciling a resource", func() {
		const resourceName = "test-resource"

		var (
			testNamespace      string
			testSCName         string
			typeNamespacedName types.NamespacedName
			pvcKey             types.NamespacedName
			jobKey             types.NamespacedName
		)

		ctx := context.Background()

		newReconciler := func() *OSRMDatasetReconciler {
			return &OSRMDatasetReconciler{
				Client:          k8sClient,
				Scheme:          k8sClient.Scheme(),
				StorageHandler:  storage.New(k8sClient, k8sClient.Scheme()),
				CompilerHandler: compiler.New(k8sClient, k8sClient, k8sClient.Scheme()),
				SnapshotHandler: snapshot.New(k8sClient, k8sClient.Scheme()),
				Recorder:        events.NewFakeRecorder(10),
			}
		}

		// readyCondition re-fetches the dataset and returns its Ready condition (or nil).
		readyCondition := func() *metav1.Condition {
			ds := &osrmv1alpha1.OSRMDataset{}
			Expect(k8sClient.Get(ctx, typeNamespacedName, ds)).To(Succeed())
			return meta.FindStatusCondition(ds.Status.Conditions, string(osrmv1alpha1.ConditionReady))
		}

		BeforeEach(func() {
			testNamespace = fmt.Sprintf("test-%s", rand.String(8))
			typeNamespacedName = types.NamespacedName{Name: resourceName, Namespace: testNamespace}
			pvcKey = types.NamespacedName{Name: storage.GetBuildStorageName(resourceName), Namespace: testNamespace}
			jobKey = types.NamespacedName{Name: compiler.GetCompileJobName(resourceName), Namespace: testNamespace}

			Expect(k8sClient.Create(ctx, &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{Name: testNamespace},
			})).To(Succeed())

			By("creating the build prerequisites the dataset gate validates")
			// A per-test StorageClass name keeps this suite from satisfying the
			// deployment tests' expectation that no StorageClass exists (both are
			// cluster-scoped).
			testSCName = fmt.Sprintf("sc-%s", rand.String(8))
			Expect(k8sClient.Create(ctx, &storagev1.StorageClass{
				ObjectMeta:  metav1.ObjectMeta{Name: testSCName},
				Provisioner: testCSIDriver,
			})).To(Succeed())
			defaultClass := &snapshotv1.VolumeSnapshotClass{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "envtest-default-snapclass",
					Annotations: map[string]string{snapshot.DefaultSnapshotClassAnnotation: "true"},
				},
				Driver:         testCSIDriver,
				DeletionPolicy: snapshotv1.VolumeSnapshotContentDelete,
			}
			Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, defaultClass))).To(Succeed())

			By("creating the custom resource for the Kind OSRMDataset")
			resource := &osrmv1alpha1.OSRMDataset{
				ObjectMeta: metav1.ObjectMeta{Name: resourceName, Namespace: testNamespace},
				Spec: osrmv1alpha1.OSRMDatasetSpec{
					Region:     "europe/germany",
					Profile:    testProfileCar,
					SourceDate: "260713",
					Storage: osrmv1alpha1.StorageSpec{
						StorageClassName: testSCName,
						Size:             resource.MustParse("10Gi"),
					},
				},
			}
			Expect(k8sClient.Create(ctx, resource)).To(Succeed())
		})

		It("creates the build PVC and compile Job, and marks Ready=False/Compiling", func() {
			result, err := newReconciler().Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).ToNot(HaveOccurred())
			Expect(result).To(Equal(reconcile.Result{}), "job just created is running; no requeue")

			By("owning the build PVC")
			pvc := &corev1.PersistentVolumeClaim{}
			Expect(k8sClient.Get(ctx, pvcKey, pvc)).To(Succeed())
			Expect(pvc.OwnerReferences).To(HaveLen(1))
			Expect(pvc.OwnerReferences[0].Kind).To(Equal("OSRMDataset"))

			By("owning the compile Job")
			job := &batchv1.Job{}
			Expect(k8sClient.Get(ctx, jobKey, job)).To(Succeed())
			Expect(job.OwnerReferences).To(HaveLen(1))
			Expect(job.OwnerReferences[0].Kind).To(Equal("OSRMDataset"))

			By("setting Ready=False, Reason=Compiling")
			cond := readyCondition()
			Expect(cond).ToNot(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal(string(osrmv1alpha1.ReasonCompiling)))
		})

		It("marks Ready=False/BuildVolumeConflict and requeues when the build PVC is not owned", func() {
			By("pre-creating a foreign PVC that squats on the build name")
			foreign := &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Name: pvcKey.Name, Namespace: testNamespace},
				Spec: corev1.PersistentVolumeClaimSpec{
					AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")},
					},
				},
			}
			Expect(k8sClient.Create(ctx, foreign)).To(Succeed())

			result, err := newReconciler().Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).ToNot(HaveOccurred(), "terminal, not retried via backoff")
			Expect(result.RequeueAfter).To(Equal(terminalRequeueAfter))

			cond := readyCondition()
			Expect(cond).ToNot(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal(string(osrmv1alpha1.ReasonBuildVolumeConflict)))
		})

		It("does not requeue for a terminal not-found (deleted dataset)", func() {
			Expect(k8sClient.Delete(ctx, &osrmv1alpha1.OSRMDataset{
				ObjectMeta: metav1.ObjectMeta{Name: resourceName, Namespace: testNamespace},
			})).To(Succeed())

			result, err := newReconciler().Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Expect(err).ToNot(HaveOccurred())
			Expect(result).To(Equal(reconcile.Result{}))
		})
	})

	Context("API validation", func() {
		ctx := context.Background()

		newDataset := func(name string) *osrmv1alpha1.OSRMDataset {
			return &osrmv1alpha1.OSRMDataset{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: resourceNamespace},
				Spec: osrmv1alpha1.OSRMDatasetSpec{
					Region:     testRegionMonaco,
					Profile:    testProfileCar,
					SourceDate: "260713",
					Storage: osrmv1alpha1.StorageSpec{
						StorageClassName: testStorageClassName,
						Size:             resource.MustParse("10Gi"),
					},
				},
			}
		}

		It("rejects updating nodeSelector via the whole-spec immutability rule", func() {
			// The spec-level `self == oldSelf` rule must keep covering fields
			// added after it was written — no per-field marker exists for these.
			ds := newDataset("immutable-node-selector")
			ds.Spec.Job = &osrmv1alpha1.BuildJobSpec{NodeSelector: map[string]string{testPoolLabelKey: testBuildPool}}
			Expect(k8sClient.Create(ctx, ds)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, ds)).To(Succeed())
			})

			ds.Spec.Job.NodeSelector = map[string]string{testPoolLabelKey: "other"}
			err := k8sClient.Update(ctx, ds)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec is immutable"))
		})

		It("defaults algorithm to ch and rejects updating it via the whole-spec immutability rule", func() {
			ds := newDataset("immutable-algorithm")
			Expect(k8sClient.Create(ctx, ds)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, ds)).To(Succeed())
			})
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ds), ds)).To(Succeed())
			Expect(ds.Spec.Algorithm).To(Equal(osrmv1alpha1.AlgorithmCH))

			ds.Spec.Algorithm = osrmv1alpha1.AlgorithmMLD
			err := k8sClient.Update(ctx, ds)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec is immutable"))
		})

		It("rejects a toleration with an unknown operator or effect, and accepts a corrected one", func() {
			// The imported Toleration type carries no enum markers, so the
			// item-level CEL rules on the array are what reject bad enums.
			ds := newDataset("toleration-enum")
			ds.Spec.Job = &osrmv1alpha1.BuildJobSpec{Tolerations: []corev1.Toleration{{
				Key:      testSchedulingTaintKey,
				Operator: corev1.TolerationOpEqual,
				Value:    testBuildPool,
				Effect:   corev1.TaintEffect("BadEffect"),
			}}}
			err := k8sClient.Create(ctx, ds)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("toleration effect must be NoSchedule, PreferNoSchedule or NoExecute"))

			ds.Spec.Job.Tolerations[0].Effect = corev1.TaintEffectNoSchedule
			ds.Spec.Job.Tolerations[0].Operator = corev1.TolerationOperator("BadOperator")
			err = k8sClient.Create(ctx, ds)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("toleration operator must be Exists or Equal"))

			ds.Spec.Job.Tolerations[0].Operator = corev1.TolerationOpEqual
			Expect(k8sClient.Create(ctx, ds)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, ds)).To(Succeed())
			})
		})

		It("rejects resources where a request exceeds its limit", func() {
			ds := newDataset("resources-request-over-limit")
			ds.Spec.Job = &osrmv1alpha1.BuildJobSpec{Resources: &osrmv1alpha1.ComputeResources{
				Requests: &osrmv1alpha1.ComputeQuantities{Memory: quantityPtr("2Gi")},
				Limits:   &osrmv1alpha1.ComputeQuantities{Memory: quantityPtr("1Gi")},
			}}
			err := k8sClient.Create(ctx, ds)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("memory request must not exceed memory limit"))

			ds.Spec.Job = &osrmv1alpha1.BuildJobSpec{Resources: &osrmv1alpha1.ComputeResources{
				Requests: &osrmv1alpha1.ComputeQuantities{CPU: quantityPtr("2")},
				Limits:   &osrmv1alpha1.ComputeQuantities{CPU: quantityPtr("500m")},
			}}
			err = k8sClient.Create(ctx, ds)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("cpu request must not exceed cpu limit"))
		})

		It("rejects negative resource quantities and accepts zero", func() {
			ds := newDataset("resources-negative-quantity")
			ds.Spec.Job = &osrmv1alpha1.BuildJobSpec{Resources: &osrmv1alpha1.ComputeResources{
				Limits: &osrmv1alpha1.ComputeQuantities{Memory: quantityPtr("-8Gi")},
			}}
			err := k8sClient.Create(ctx, ds)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("memory must not be negative"))

			ds.Spec.Job = &osrmv1alpha1.BuildJobSpec{Resources: &osrmv1alpha1.ComputeResources{
				Requests: &osrmv1alpha1.ComputeQuantities{CPU: quantityPtr("-1")},
			}}
			err = k8sClient.Create(ctx, ds)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("cpu must not be negative"))

			// Zero stays allowed because core Kubernetes permits zero requests.
			ds.Spec.Job = &osrmv1alpha1.BuildJobSpec{Resources: &osrmv1alpha1.ComputeResources{
				Requests: &osrmv1alpha1.ComputeQuantities{CPU: quantityPtr("0"), Memory: quantityPtr("0")},
			}}
			Expect(k8sClient.Create(ctx, ds)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, ds)).To(Succeed())
			})
		})

		It("accepts valid resources blocks and round-trips the values", func() {
			// The one-sided cases prove the cross-field rules guard for an
			// absent requests/limits parent instead of erroring on it.
			cases := []struct {
				name      string
				resources *osrmv1alpha1.ComputeResources
			}{
				{"resources-requests-only", &osrmv1alpha1.ComputeResources{
					Requests: &osrmv1alpha1.ComputeQuantities{CPU: quantityPtr("500m"), Memory: quantityPtr("1Gi")},
				}},
				{"resources-limits-only", &osrmv1alpha1.ComputeResources{
					Limits: &osrmv1alpha1.ComputeQuantities{CPU: quantityPtr("2"), Memory: quantityPtr("4Gi")},
				}},
				{"resources-both", &osrmv1alpha1.ComputeResources{
					Requests: &osrmv1alpha1.ComputeQuantities{CPU: quantityPtr("500m"), Memory: quantityPtr("1Gi")},
					Limits:   &osrmv1alpha1.ComputeQuantities{CPU: quantityPtr("2"), Memory: quantityPtr("4Gi")},
				}},
				{"resources-empty", &osrmv1alpha1.ComputeResources{}},
			}
			for _, tc := range cases {
				ds := newDataset(tc.name)
				ds.Spec.Job = &osrmv1alpha1.BuildJobSpec{Resources: tc.resources}
				Expect(k8sClient.Create(ctx, ds)).To(Succeed(), tc.name)
				DeferCleanup(func() {
					Expect(k8sClient.Delete(ctx, ds)).To(Succeed())
				})

				fetched := &osrmv1alpha1.OSRMDataset{}
				Expect(k8sClient.Get(ctx, types.NamespacedName{
					Name:      ds.Name,
					Namespace: ds.Namespace,
				}, fetched)).To(Succeed())
				Expect(fetched.Spec.Job.Resources).To(Equal(tc.resources), tc.name)
			}
		})

		It("rejects updating resources via the whole-spec immutability rule", func() {
			ds := newDataset("immutable-resources")
			ds.Spec.Job = &osrmv1alpha1.BuildJobSpec{Resources: &osrmv1alpha1.ComputeResources{
				Limits: &osrmv1alpha1.ComputeQuantities{Memory: quantityPtr("4Gi")},
			}}
			Expect(k8sClient.Create(ctx, ds)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, ds)).To(Succeed())
			})

			ds.Spec.Job.Resources.Limits.Memory = quantityPtr("8Gi")
			err := k8sClient.Update(ctx, ds)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec is immutable"))
		})

		It("validates integer-form quantities, not just string-form", func() {
			// The typed client always serializes quantities as strings, so an
			// unstructured object is the only way to exercise the integer arm
			// of the int-or-string quantity schema against the cross-field rule.
			newUnstructuredDataset := func(name string, resources map[string]any) *unstructured.Unstructured {
				return &unstructured.Unstructured{Object: map[string]any{
					"apiVersion": osrmv1alpha1.SchemeGroupVersion.String(),
					"kind":       "OSRMDataset",
					"metadata":   map[string]any{"name": name, "namespace": resourceNamespace},
					"spec": map[string]any{
						"region":     testRegionMonaco,
						"profile":    testProfileCar,
						"sourceDate": "260713",
						"storage": map[string]any{
							"storageClassName": testStorageClassName,
							"size":             "10Gi",
						},
						"job": map[string]any{"resources": resources},
					},
				}}
			}

			memory := string(corev1.ResourceMemory)

			By("accepting an integer-form request equal to a string-form limit")
			ds := newUnstructuredDataset("resources-integer-form-ok", map[string]any{
				"requests": map[string]any{memory: int64(1073741824)}, // = 1Gi
				"limits":   map[string]any{memory: "1Gi"},
			})
			Expect(k8sClient.Create(ctx, ds)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, ds)).To(Succeed())
			})

			By("rejecting an integer-form request above a string-form limit")
			bad := newUnstructuredDataset("resources-integer-form-bad", map[string]any{
				"requests": map[string]any{memory: int64(2147483648)}, // = 2Gi
				"limits":   map[string]any{memory: "1Gi"},
			})
			err := k8sClient.Create(ctx, bad)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("memory request must not exceed memory limit"))
		})

		It("round-trips nodeSelector and tolerations", func() {
			ds := newDataset("scheduling-roundtrip")
			ds.Spec.Job = &osrmv1alpha1.BuildJobSpec{
				NodeSelector: map[string]string{testPoolLabelKey: testBuildPool},
				Tolerations: []corev1.Toleration{{
					Key:      testSchedulingTaintKey,
					Operator: corev1.TolerationOpEqual,
					Value:    testBuildPool,
					Effect:   corev1.TaintEffectNoSchedule,
				}},
			}
			Expect(k8sClient.Create(ctx, ds)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, ds)).To(Succeed())
			})

			fetched := &osrmv1alpha1.OSRMDataset{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name:      ds.Name,
				Namespace: ds.Namespace,
			}, fetched)).To(Succeed())
			Expect(fetched.Spec.Job.NodeSelector).To(Equal(ds.Spec.Job.NodeSelector))
			Expect(fetched.Spec.Job.Tolerations).To(Equal(ds.Spec.Job.Tolerations))
		})
	})
})
