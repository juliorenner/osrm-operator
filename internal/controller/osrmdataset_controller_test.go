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
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/clock"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/compiler"
	"github.com/juliorenner/osrm-operator/internal/metrics"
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
				Client: k8sClient,
				// envtest has no informer cache in play.
				APIReader:       k8sClient,
				StorageHandler:  storage.New(k8sClient, k8sClient.Scheme()),
				CompilerHandler: compiler.New(k8sClient, k8sClient, k8sClient.Scheme()),
				SnapshotHandler: snapshot.New(k8sClient, k8sClient, k8sClient.Scheme(), clock.RealClock{}),
				Recorder:        events.NewFakeRecorder(10),
				Metrics:         metrics.New(prometheus.NewRegistry()),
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
			Expect(result.RequeueAfter).To(Equal(blockedPollInterval))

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

// Shared fixture values for the controller test package (goconst).
const (
	testProfileCar       = "car"
	testStorageClassName = "standard"
	resourceNamespace    = "default"
	testCSIDriver        = "test.csi.example.com"
	testRegionMonaco     = "europe/monaco"
	// Scheduling fixture values: one selector label and taint key, with two
	// distinct pools so specs can tell the build pair from the serving pair.
	testPoolLabelKey       = "pool"
	testSchedulingTaintKey = "dedicated"
	testBuildPool          = "osrm-build"
	testServePool          = "osrm-serve"
)

// quantityPtr parses a quantity literal into the pointer form the
// ComputeResources leaves take; panics on a bad literal like MustParse.
func quantityPtr(value string) *resource.Quantity {
	q := resource.MustParse(value)
	return &q
}

func unitScheme(t *testing.T) *runtime.Scheme {
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		osrmv1alpha1.AddToScheme, corev1.AddToScheme, batchv1.AddToScheme,
		storagev1.AddToScheme, snapshotv1.AddToScheme,
	} {
		if err := add(s); err != nil {
			t.Fatalf("failed to build scheme: %v", err)
		}
	}
	return s
}

// datasetTestNow is the snapshot handler's clock in the fake-client tests.
var datasetTestNow = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func unitDataset() *osrmv1alpha1.OSRMDataset {
	return &osrmv1alpha1.OSRMDataset{
		ObjectMeta: metav1.ObjectMeta{Name: "ds", Namespace: resourceNamespace, UID: "uid"},
		Spec: osrmv1alpha1.OSRMDatasetSpec{
			Region:     "europe/germany",
			Profile:    testProfileCar,
			SourceDate: "260713",
			Storage: osrmv1alpha1.StorageSpec{
				StorageClassName: testStorageClassName,
				Size:             resource.MustParse("10Gi"),
			},
		},
	}
}

func newFakeReconciler(c client.Client, s *runtime.Scheme, rec events.EventRecorder) *OSRMDatasetReconciler {
	// The fake client serves as both the cached client and the API reader.
	return &OSRMDatasetReconciler{
		Client:          c,
		APIReader:       c,
		StorageHandler:  storage.New(c, s),
		CompilerHandler: compiler.New(c, c, s),
		SnapshotHandler: snapshot.New(c, c, s, clocktesting.NewFakePassiveClock(datasetTestNow)),
		Recorder:        rec,
		Metrics:         metrics.New(prometheus.NewRegistry()),
	}
}

// drainEvent returns the next buffered event string, or "" if none.
func drainEvent(rec *events.FakeRecorder) string {
	select {
	case e := <-rec.Events:
		return e
	default:
		return ""
	}
}

func readyReason(t *testing.T, c client.Client, ds *osrmv1alpha1.OSRMDataset) string {
	t.Helper()
	got := &osrmv1alpha1.OSRMDataset{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace}, got); err != nil {
		t.Fatalf("get dataset: %v", err)
	}
	cond := meta.FindStatusCondition(got.Status.Conditions, string(osrmv1alpha1.ConditionReady))
	if cond == nil {
		t.Fatal("expected a Ready condition")
	}
	if cond.Status != metav1.ConditionFalse {
		t.Errorf("Ready status = %q, want False", cond.Status)
	}
	return cond.Reason
}

func TestReconcileJobFailed(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()
	failedJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:            compiler.GetCompileJobName(ds.Name),
			Namespace:       ds.Namespace,
			OwnerReferences: []metav1.OwnerReference{datasetOwnerRef(ds)},
		},
		Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{
			{Type: batchv1.JobFailed, Status: corev1.ConditionTrue},
		}},
	}

	s := unitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, failedJob, ownedBuildPVC(ds), wffcStorageClass(), defaultSnapshotClass()).
		Build()

	result, err := newFakeReconciler(c, s, rec).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != (ctrl.Result{}) {
		t.Errorf("result = %+v, want no requeue (terminal failure)", result)
	}
	if reason := readyReason(t, c, ds); reason != string(osrmv1alpha1.ReasonCompileJobFailed) {
		t.Errorf("Ready reason = %q, want %q", reason, osrmv1alpha1.ReasonCompileJobFailed)
	}
	if e := drainEvent(rec); !strings.Contains(e, string(EventCompileJobFailed)) {
		t.Errorf("event %q should mention %q", e, EventCompileJobFailed)
	}
	// A failed compile is a terminal failure: Finished=True (Ready stays False), and
	// the build PVC is reclaimed — the partial data is never reused.
	assertFinished(t, c, ds, metav1.ConditionTrue)
	assertBuildPVCGone(t, c, ds)
}

// assertBuildPVCGone checks the build PVC was reclaimed: on every terminal outcome the
// disk behind it must not outlive the build.
func assertBuildPVCGone(t *testing.T, c client.Client, ds *osrmv1alpha1.OSRMDataset) {
	t.Helper()
	pvc := &corev1.PersistentVolumeClaim{}
	err := c.Get(context.Background(),
		types.NamespacedName{Name: storage.GetBuildStorageName(ds.Name), Namespace: ds.Namespace}, pvc)
	if !apierrors.IsNotFound(err) {
		t.Errorf("build PVC should be deleted on a terminal outcome, get err = %v", err)
	}
}

// snapshotDriverError is the error text a CSI driver left on a VolumeSnapshot whose
// CreateSnapshot call timed out and was retried while the first call still ran.
const snapshotDriverError = "rpc error: code = Aborted desc = An operation with the given Volume ID already exists"

// erroringSnapshot is the dataset's VolumeSnapshot, created age before datasetTestNow,
// not ready and reporting a driver error.
func erroringSnapshot(ds *osrmv1alpha1.OSRMDataset, age time.Duration) *snapshotv1.VolumeSnapshot {
	snap := readySnapshot(ds)
	snap.CreationTimestamp = metav1.NewTime(datasetTestNow.Add(-age))
	snap.Status = &snapshotv1.VolumeSnapshotStatus{
		ReadyToUse: ptr.To(false),
		Error:      &snapshotv1.VolumeSnapshotError{Message: ptr.To(snapshotDriverError)},
	}
	return snap
}

func mustReconcileDataset(t *testing.T, r *OSRMDatasetReconciler, ds *osrmv1alpha1.OSRMDataset) ctrl.Result {
	t.Helper()
	result, err := reconcileDataset(r, ds)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	return result
}

// assertBuildPVCKept checks the build PVC still exists: while the snapshot can still
// become ready, it is the only copy of the compiled data.
func assertBuildPVCKept(t *testing.T, c client.Client, ds *osrmv1alpha1.OSRMDataset) {
	t.Helper()
	pvc := &corev1.PersistentVolumeClaim{}
	if err := c.Get(context.Background(),
		types.NamespacedName{Name: storage.GetBuildStorageName(ds.Name), Namespace: ds.Namespace}, pvc); err != nil {
		t.Errorf("build PVC should be kept while the snapshot can still become ready, get err = %v", err)
	}
}

// A snapshot error inside the deadline is waited out: the dataset keeps CreatingSnapshot,
// shows the driver's text, keeps the build PVC, and wakes at the deadline even if no
// watch event comes.
func TestReconcileSnapshotErrorWaitsUntilDeadline(t *testing.T) {
	ds := unitDataset()
	age := 10 * time.Minute

	s := unitScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, succeededJob(ds), erroringSnapshot(ds, age), ownedBuildPVC(ds), wffcStorageClass(),
			defaultSnapshotClass()).
		Build()

	rec := events.NewFakeRecorder(10)
	result := mustReconcileDataset(t, newFakeReconciler(c, s, rec), ds)

	if e := drainEvent(rec); e != "" {
		t.Errorf("event %q, want none while the snapshot can still become ready", e)
	}
	if want := snapshot.SnapshotReadyDeadline - age; result.RequeueAfter != want {
		t.Errorf("RequeueAfter = %v, want %v (the deadline)", result.RequeueAfter, want)
	}
	cond := readyCondition(t, c, ds)
	if cond.Reason != string(osrmv1alpha1.ReasonCreatingSnapshot) {
		t.Errorf("Ready reason = %q, want %q", cond.Reason, osrmv1alpha1.ReasonCreatingSnapshot)
	}
	if !strings.Contains(cond.Message, snapshotDriverError) {
		t.Errorf("Ready message = %q, want it to carry the driver error %q", cond.Message, snapshotDriverError)
	}
	assertFinished(t, c, ds, metav1.ConditionFalse)
	assertBuildPVCKept(t, c, ds)
}

// The case seen on a real cluster: the snapshot reports an error, then the driver
// finishes, the error is cleared and the snapshot becomes ready. The build succeeds.
func TestReconcileSnapshotErrorClearedThenReadySucceeds(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()

	s := unitScheme(t)
	snap := erroringSnapshot(ds, 5*time.Minute)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, succeededJob(ds), snap, ownedBuildPVC(ds), wffcStorageClass(), defaultSnapshotClass()).
		Build()
	r := newFakeReconciler(c, s, events.NewFakeRecorder(10))

	mustReconcileDataset(t, r, ds)
	assertFinished(t, c, ds, metav1.ConditionFalse)
	assertBuildPVCKept(t, c, ds)

	if err := c.Get(ctx, client.ObjectKeyFromObject(snap), snap); err != nil {
		t.Fatalf("get snapshot: %v", err)
	}
	snap.Status = &snapshotv1.VolumeSnapshotStatus{ReadyToUse: ptr.To(true)}
	if err := c.Update(ctx, snap); err != nil {
		t.Fatalf("mark snapshot ready: %v", err)
	}

	mustReconcileDataset(t, r, ds)

	if cond := readyCondition(t, c, ds); cond.Reason != string(osrmv1alpha1.ReasonSucceeded) {
		t.Errorf("Ready reason = %q, want %q", cond.Reason, osrmv1alpha1.ReasonSucceeded)
	}
	assertFinished(t, c, ds, metav1.ConditionTrue)
	assertBuildPVCGone(t, c, ds)
}

// The cache can lag behind the snapshot controller. A cached copy that still shows the
// error past the deadline must not fail a build whose snapshot is already ready.
func TestReconcileSnapshotStaleCacheDoesNotFailTheBuild(t *testing.T) {
	ds := unitDataset()
	pastDeadline := snapshot.SnapshotReadyDeadline + time.Minute
	ready := erroringSnapshot(ds, pastDeadline)
	ready.Status = &snapshotv1.VolumeSnapshotStatus{ReadyToUse: ptr.To(true)}

	s := unitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, succeededJob(ds), erroringSnapshot(ds, pastDeadline), ownedBuildPVC(ds), wffcStorageClass(),
			defaultSnapshotClass()).
		Build()
	uncached := fake.NewClientBuilder().WithScheme(s).WithObjects(ready).Build()
	r := newFakeReconciler(c, s, rec)
	r.SnapshotHandler = snapshot.New(c, uncached, s, clocktesting.NewFakePassiveClock(datasetTestNow))

	mustReconcileDataset(t, r, ds)

	if cond := readyCondition(t, c, ds); cond.Reason != string(osrmv1alpha1.ReasonSucceeded) {
		t.Errorf("Ready reason = %q, want %q from the uncached read", cond.Reason, osrmv1alpha1.ReasonSucceeded)
	}
	if e := drainEvent(rec); e != "" {
		t.Errorf("event %q, want none: the build did not fail", e)
	}
}

// The events.k8s.io API rejects an event whose note is over 1024 bytes, so a long driver
// error would lose the warning. The event is capped; the condition keeps the full text.
func TestReconcileSnapshotFailedCapsTheEventNote(t *testing.T) {
	ds := unitDataset()
	longDetail := strings.Repeat("é", 1000) // 2000 bytes
	snap := erroringSnapshot(ds, snapshot.SnapshotReadyDeadline+time.Minute)
	snap.Status.Error.Message = ptr.To(longDetail)

	s := unitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, succeededJob(ds), snap, ownedBuildPVC(ds), wffcStorageClass(), defaultSnapshotClass()).
		Build()

	mustReconcileDataset(t, newFakeReconciler(c, s, rec), ds)

	if cond := readyCondition(t, c, ds); !strings.Contains(cond.Message, longDetail) {
		t.Errorf("Ready message should keep the full driver error, got %d bytes", len(cond.Message))
	}
	note := strings.TrimPrefix(drainEvent(rec), "Warning "+string(EventSnapshotFailed)+" ")
	if len(note) > 1024 || !utf8.ValidString(note) {
		t.Errorf("event note is %d bytes (valid UTF-8: %t), want at most 1024 valid bytes",
			len(note), utf8.ValidString(note))
	}
}

// A snapshot still not ready at the deadline is terminal like a failed compile, carries
// the driver's text, and reclaims the build PVC the same way.
func TestReconcileSnapshotFailedReclaimsBuildPVC(t *testing.T) {
	ds := unitDataset()

	s := unitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, succeededJob(ds), erroringSnapshot(ds, snapshot.SnapshotReadyDeadline+time.Minute),
			ownedBuildPVC(ds), wffcStorageClass(), defaultSnapshotClass()).
		Build()

	result := mustReconcileDataset(t, newFakeReconciler(c, s, rec), ds)

	if result != (ctrl.Result{}) {
		t.Errorf("result = %+v, want no requeue (terminal failure)", result)
	}
	cond := readyCondition(t, c, ds)
	if cond.Reason != string(osrmv1alpha1.ReasonSnapshotFailed) {
		t.Errorf("Ready reason = %q, want %q", cond.Reason, osrmv1alpha1.ReasonSnapshotFailed)
	}
	if !strings.Contains(cond.Message, snapshotDriverError) {
		t.Errorf("Ready message = %q, want it to carry the driver error %q", cond.Message, snapshotDriverError)
	}
	if e := drainEvent(rec); !strings.Contains(e, string(EventSnapshotFailed)) {
		t.Errorf("event %q should mention %q", e, EventSnapshotFailed)
	}
	assertFinished(t, c, ds, metav1.ConditionTrue)
	assertBuildPVCGone(t, c, ds)
}

// A terminal failure whose PVC delete fails must not become Finished: the terminal
// short-circuit would strand the leaked disk. It surfaces BuildVolumeCleanupFailed and
// returns an error so the pass — and the delete — is retried.
func TestReconcileTerminalFailureCleanupFailedIsNotTerminal(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()
	failedJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:            compiler.GetCompileJobName(ds.Name),
			Namespace:       ds.Namespace,
			OwnerReferences: []metav1.OwnerReference{datasetOwnerRef(ds)},
		},
		Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{
			{Type: batchv1.JobFailed, Status: corev1.ConditionTrue},
		}},
	}

	s := unitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, failedJob, ownedBuildPVC(ds), wffcStorageClass(), defaultSnapshotClass()).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object,
				opts ...client.DeleteOption) error {
				if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
					return apierrors.NewInternalError(errors.New("boom"))
				}
				return cl.Delete(ctx, obj, opts...)
			},
		}).
		Build()

	_, err := newFakeReconciler(c, s, rec).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err == nil {
		t.Fatal("expected an error so the cleanup is retried with backoff")
	}
	if reason := readyReason(t, c, ds); reason != string(osrmv1alpha1.ReasonBuildVolumeCleanupFailed) {
		t.Errorf("Ready reason = %q, want %q", reason, osrmv1alpha1.ReasonBuildVolumeCleanupFailed)
	}
	assertFinished(t, c, ds, metav1.ConditionFalse)
}

func TestReconcileSourceNotFound(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()
	// A compile Job that failed via the podFailurePolicy FailJob rule (curl 404 on a
	// missing dated extract) — attributed from the failed pod's download termination
	// and surfaced distinctly as SourceNotFound.
	failedJob := failedDatasetCompileJob(ds)
	failedPod := failedCompilePod(ds, func(pod *corev1.Pod) {
		pod.Status.InitContainerStatuses = []corev1.ContainerStatus{{
			Name: compileDownloadContainerName,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				Reason: "Error", ExitCode: 44, // the download script's dedicated source-not-found code
			}},
		}}
	})

	s := unitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, failedJob, failedPod, ownedBuildPVC(ds), wffcStorageClass(), defaultSnapshotClass()).
		Build()

	result, err := newFakeReconciler(c, s, rec).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != (ctrl.Result{}) {
		t.Errorf("result = %+v, want no requeue (terminal failure, no retry)", result)
	}
	if reason := readyReason(t, c, ds); reason != string(osrmv1alpha1.ReasonSourceNotFound) {
		t.Errorf("Ready reason = %q, want %q", reason, osrmv1alpha1.ReasonSourceNotFound)
	}
	if e := drainEvent(rec); !strings.Contains(e, string(EventSourceNotFound)) {
		t.Errorf("event %q should mention %q", e, EventSourceNotFound)
	}
	// SourceNotFound is terminal: Finished=True so the short-circuit stops any further
	// work (incl. a recompile after the failed Job's TTL fires). The build PVC is
	// reclaimed: a failed target is kept as the swap's tombstone until a human acts, and
	// its disk must not be held for that long.
	assertFinished(t, c, ds, metav1.ConditionTrue)
	assertBuildPVCGone(t, c, ds)
}

func TestReconcileTransientBuildVolumeError(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()

	s := unitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds).
		WithInterceptorFuncs(interceptor.Funcs{
			// Fail only PVC reads; the dataset Get must still succeed.
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey,
				obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
					return apierrors.NewInternalError(errors.New("boom"))
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}).
		Build()

	result, err := newFakeReconciler(c, s, rec).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err == nil {
		t.Fatal("expected an error so the request is requeued with backoff")
	}
	if result != (ctrl.Result{}) {
		t.Errorf("result = %+v, want empty (backoff comes from the returned error)", result)
	}
	if reason := readyReason(t, c, ds); reason != string(osrmv1alpha1.ReasonBuildVolumeSyncFailed) {
		t.Errorf("Ready reason = %q, want %q", reason, osrmv1alpha1.ReasonBuildVolumeSyncFailed)
	}
	if e := drainEvent(rec); !strings.Contains(e, string(EventBuildVolumeSyncFailed)) {
		t.Errorf("event %q should mention %q", e, EventBuildVolumeSyncFailed)
	}
}

// readyCondition returns the dataset's Ready condition without asserting its status.
func readyCondition(t *testing.T, c client.Client, ds *osrmv1alpha1.OSRMDataset) *metav1.Condition {
	t.Helper()
	got := &osrmv1alpha1.OSRMDataset{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace}, got); err != nil {
		t.Fatalf("get dataset: %v", err)
	}
	cond := meta.FindStatusCondition(got.Status.Conditions, string(osrmv1alpha1.ConditionReady))
	if cond == nil {
		t.Fatal("expected a Ready condition")
	}
	return cond
}

// assertFinished asserts the dataset's Finished condition has the expected status.
func assertFinished(t *testing.T, c client.Client, ds *osrmv1alpha1.OSRMDataset, want metav1.ConditionStatus) {
	t.Helper()
	got := &osrmv1alpha1.OSRMDataset{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace}, got); err != nil {
		t.Fatalf("get dataset: %v", err)
	}
	cond := meta.FindStatusCondition(got.Status.Conditions, string(osrmv1alpha1.ConditionFinished))
	if cond == nil {
		t.Fatal("expected a Finished condition")
	}
	if cond.Status != want {
		t.Errorf("Finished status = %q, want %q", cond.Status, want)
	}
}

// datasetOwnerRef is a controller owner reference to the dataset, so the handlers'
// IsControlledBy ownership check treats the seeded resource as owned.
func datasetOwnerRef(ds *osrmv1alpha1.OSRMDataset) metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion: "osrm.juliorenner/v1alpha1",
		Kind:       "OSRMDataset",
		Name:       ds.Name,
		UID:        ds.UID,
		Controller: new(true),
	}
}

// succeededJob is a compile Job carrying JobComplete=True, so reconcile advances to Step 3.
func succeededJob(ds *osrmv1alpha1.OSRMDataset) *batchv1.Job {
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:            compiler.GetCompileJobName(ds.Name),
			Namespace:       ds.Namespace,
			OwnerReferences: []metav1.OwnerReference{datasetOwnerRef(ds)},
		},
		Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{
			{Type: batchv1.JobComplete, Status: corev1.ConditionTrue},
		}},
	}
}

// readySnapshot was created a minute before datasetTestNow, the snapshot handler's clock
// in the unit tests.
func readySnapshot(ds *osrmv1alpha1.OSRMDataset) *snapshotv1.VolumeSnapshot {
	ready := true
	return &snapshotv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:              ds.Name,
			Namespace:         ds.Namespace,
			OwnerReferences:   []metav1.OwnerReference{datasetOwnerRef(ds)},
			CreationTimestamp: metav1.NewTime(datasetTestNow.Add(-time.Minute)),
		},
		Status: &snapshotv1.VolumeSnapshotStatus{ReadyToUse: &ready},
	}
}

func TestReconcileSnapshotReady(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()

	s := unitScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, succeededJob(ds), readySnapshot(ds), wffcStorageClass(), defaultSnapshotClass()).
		Build()

	result, err := newFakeReconciler(c, s, events.NewFakeRecorder(10)).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != (ctrl.Result{}) {
		t.Errorf("result = %+v, want no requeue", result)
	}

	cond := readyCondition(t, c, ds)
	if cond.Status != metav1.ConditionTrue {
		t.Errorf("Ready status = %q, want True", cond.Status)
	}
	if cond.Reason != string(osrmv1alpha1.ReasonSucceeded) {
		t.Errorf("Ready reason = %q, want %q", cond.Reason, osrmv1alpha1.ReasonSucceeded)
	}

	// A successful build is terminal: Finished=True.
	assertFinished(t, c, ds, metav1.ConditionTrue)

	// Step 4 — the build PVC (created in Step 1) must be reclaimed once the snapshot is durable.
	pvc := &corev1.PersistentVolumeClaim{}
	err = c.Get(ctx, types.NamespacedName{Name: storage.GetBuildStorageName(ds.Name), Namespace: ds.Namespace}, pvc)
	if !apierrors.IsNotFound(err) {
		t.Errorf("build PVC should be deleted after readyToUse, get err = %v", err)
	}
}

func TestReconcileTerminalShortCircuit(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()
	// Already finished: Finished=True (the short-circuit keys on Finished). No Job,
	// snapshot, or PVC seeded — a re-run of the pipeline would create them.
	meta.SetStatusCondition(&ds.Status.Conditions, metav1.Condition{
		Type:    string(osrmv1alpha1.ConditionFinished),
		Status:  metav1.ConditionTrue,
		Reason:  string(osrmv1alpha1.ReasonSucceeded),
		Message: "Dataset is ready",
	})

	s := unitScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds).
		Build()

	result, err := newFakeReconciler(c, s, events.NewFakeRecorder(10)).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// The one thing a terminal dataset still does is come back to reclaim its compile
	// pods (ADR-0001, 2026-11-11 amendment), so a dataset that just finished schedules
	// the remainder of that window. Everything else stays short-circuited.
	if result.RequeueAfter <= 0 || result.RequeueAfter > compilePodRetention {
		t.Errorf("RequeueAfter = %v, want the remainder of the %v pod-retention window",
			result.RequeueAfter, compilePodRetention)
	}

	// The pipeline must not re-run: no compile Job and no build PVC recreated.
	job := &batchv1.Job{}
	if err := c.Get(ctx, types.NamespacedName{Name: compiler.GetCompileJobName(ds.Name), Namespace: ds.Namespace}, job); !apierrors.IsNotFound(err) {
		t.Errorf("compile Job should not be created for a finished dataset, get err = %v", err)
	}
	pvc := &corev1.PersistentVolumeClaim{}
	if err := c.Get(ctx, types.NamespacedName{Name: storage.GetBuildStorageName(ds.Name), Namespace: ds.Namespace}, pvc); !apierrors.IsNotFound(err) {
		t.Errorf("build PVC should not be recreated for a finished dataset, get err = %v", err)
	}
}

func TestReconcileBuildVolumeCleanupFailed(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()

	s := unitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, succeededJob(ds), readySnapshot(ds), wffcStorageClass(), defaultSnapshotClass()).
		WithInterceptorFuncs(interceptor.Funcs{
			// Fail only the build-PVC delete; everything else proceeds normally.
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object,
				opts ...client.DeleteOption) error {
				if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
					return apierrors.NewInternalError(errors.New("boom"))
				}
				return cl.Delete(ctx, obj, opts...)
			},
		}).
		Build()

	result, err := newFakeReconciler(c, s, rec).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err == nil {
		t.Fatal("expected an error so the cleanup is retried with backoff")
	}
	if result != (ctrl.Result{}) {
		t.Errorf("result = %+v, want empty (backoff comes from the returned error)", result)
	}
	if reason := readyReason(t, c, ds); reason != string(osrmv1alpha1.ReasonBuildVolumeCleanupFailed) {
		t.Errorf("Ready reason = %q, want %q", reason, osrmv1alpha1.ReasonBuildVolumeCleanupFailed)
	}
	if e := drainEvent(rec); !strings.Contains(e, string(EventBuildVolumeCleanupFailed)) {
		t.Errorf("event %q should mention %q", e, EventBuildVolumeCleanupFailed)
	}
}

func TestReconcileSnapshotPending(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()

	s := unitScheme(t)
	// No snapshot seeded → reconcile creates it → SnapshotPending.
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, succeededJob(ds), wffcStorageClass(), defaultSnapshotClass()).
		Build()

	result, err := newFakeReconciler(c, s, events.NewFakeRecorder(10)).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != (ctrl.Result{}) {
		t.Errorf("result = %+v, want no requeue (Owns watch drives readiness)", result)
	}

	cond := readyCondition(t, c, ds)
	if cond.Status != metav1.ConditionFalse || cond.Reason != string(osrmv1alpha1.ReasonCreatingSnapshot) {
		t.Errorf("Ready = %q/%q, want False/%q", cond.Status, cond.Reason, osrmv1alpha1.ReasonCreatingSnapshot)
	}
	// Still in progress → not terminal.
	assertFinished(t, c, ds, metav1.ConditionFalse)

	snap := &snapshotv1.VolumeSnapshot{}
	if err := c.Get(ctx, types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace}, snap); err != nil {
		t.Errorf("expected the snapshot to have been created: %v", err)
	}
}

func TestReconcileSnapshotClassNotFound(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()
	className := "missing-class"
	ds.Spec.Storage.SnapshotClassName = &className

	s := unitScheme(t)
	// Succeeded Job + StorageClass, but the named VolumeSnapshotClass is not seeded —
	// the gate reports it before any further work.
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, succeededJob(ds), wffcStorageClass()).
		Build()

	result, err := newFakeReconciler(c, s, events.NewFakeRecorder(10)).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != blockedPollInterval {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, blockedPollInterval)
	}
	if cond := readyCondition(t, c, ds); cond.Reason != string(osrmv1alpha1.ReasonSnapshotClassNotFound) {
		t.Errorf("Ready reason = %q, want %q", cond.Reason, osrmv1alpha1.ReasonSnapshotClassNotFound)
	}
	// Auto-retried (RequeueAfter) config error → NOT terminal, so the short-circuit never
	// strands a dataset that recovers once the user installs the snapshot class.
	assertFinished(t, c, ds, metav1.ConditionFalse)
}

func TestReconcileCompileJobConflict(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()
	// A same-named compile Job the dataset does NOT own → conflict, not adoption.
	foreign := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: compiler.GetCompileJobName(ds.Name), Namespace: ds.Namespace},
	}

	s := unitScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, foreign, wffcStorageClass(), defaultSnapshotClass()).
		Build()

	result, err := newFakeReconciler(c, s, events.NewFakeRecorder(10)).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != blockedPollInterval {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, blockedPollInterval)
	}
	if reason := readyReason(t, c, ds); reason != string(osrmv1alpha1.ReasonCompileJobConflict) {
		t.Errorf("Ready reason = %q, want %q", reason, osrmv1alpha1.ReasonCompileJobConflict)
	}
	assertFinished(t, c, ds, metav1.ConditionFalse)
}

// ownedBuildPVC is the dataset's build PVC as Step 1 would create it, so the gate's
// PVC-exists scoping can be exercised.
func ownedBuildPVC(ds *osrmv1alpha1.OSRMDataset) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:            storage.GetBuildStorageName(ds.Name),
			Namespace:       ds.Namespace,
			OwnerReferences: []metav1.OwnerReference{datasetOwnerRef(ds)},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: &ds.Spec.Storage.StorageClassName,
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: ds.Spec.Storage.Size},
			},
		},
	}
}

func TestReconcileGateStorageClassNotFound(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()

	s := unitScheme(t)
	rec := events.NewFakeRecorder(10)
	// No StorageClass seeded: the gate must block before any build work starts.
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds).
		Build()

	result, err := newFakeReconciler(c, s, rec).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != blockedPollInterval {
		t.Errorf("RequeueAfter = %v, want %v (polling gate)", result.RequeueAfter, blockedPollInterval)
	}
	if reason := readyReason(t, c, ds); reason != string(osrmv1alpha1.ReasonStorageClassNotFound) {
		t.Errorf("Ready reason = %q, want %q", reason, osrmv1alpha1.ReasonStorageClassNotFound)
	}
	if e := drainEvent(rec); !strings.Contains(e, string(EventBuildStorageClassNotFound)) {
		t.Errorf("event %q should mention %q", e, EventStorageClassNotFound)
	}
	// The gate never yields Finished=True (KTD4): the derived Finished stays False so
	// the terminal short-circuit cannot strand a dataset that heals.
	assertFinished(t, c, ds, metav1.ConditionFalse)

	// No build work may have started.
	pvc := &corev1.PersistentVolumeClaim{}
	if err := c.Get(ctx, types.NamespacedName{Name: storage.GetBuildStorageName(ds.Name), Namespace: ds.Namespace}, pvc); !apierrors.IsNotFound(err) {
		t.Errorf("build PVC should not be created while the gate blocks, get err = %v", err)
	}
}

func TestReconcileGateSnapshotAPIMissing(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()
	noMatch := &meta.NoKindMatchError{GroupKind: schema.GroupKind{
		Group: "snapshot.storage.k8s.io", Kind: "VolumeSnapshotClass",
	}}

	s := unitScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, wffcStorageClass()).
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

	result, err := newFakeReconciler(c, s, events.NewFakeRecorder(10)).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != blockedPollInterval {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, blockedPollInterval)
	}
	if reason := readyReason(t, c, ds); reason != string(osrmv1alpha1.ReasonSnapshotAPIMissing) {
		t.Errorf("Ready reason = %q, want %q", reason, osrmv1alpha1.ReasonSnapshotAPIMissing)
	}
	assertFinished(t, c, ds, metav1.ConditionFalse)
}

func TestReconcileGateNoDefaultSnapshotClass(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()

	s := unitScheme(t)
	// StorageClass OK, but no VolumeSnapshotClass carries the default annotation.
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, wffcStorageClass()).
		Build()

	result, err := newFakeReconciler(c, s, events.NewFakeRecorder(10)).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != blockedPollInterval {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, blockedPollInterval)
	}
	if reason := readyReason(t, c, ds); reason != string(osrmv1alpha1.ReasonSnapshotClassNotFound) {
		t.Errorf("Ready reason = %q, want %q", reason, osrmv1alpha1.ReasonSnapshotClassNotFound)
	}
	assertFinished(t, c, ds, metav1.ConditionFalse)

	pvc := &corev1.PersistentVolumeClaim{}
	if err := c.Get(ctx, types.NamespacedName{Name: storage.GetBuildStorageName(ds.Name), Namespace: ds.Namespace}, pvc); !apierrors.IsNotFound(err) {
		t.Errorf("build PVC should not be created while the gate blocks, get err = %v", err)
	}
}

func TestReconcileGateSelfHeals(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()

	s := unitScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds).
		Build()
	r := newFakeReconciler(c, s, events.NewFakeRecorder(10))
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace}}

	// Blocked at the gate first.
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if reason := readyReason(t, c, ds); reason != string(osrmv1alpha1.ReasonStorageClassNotFound) {
		t.Fatalf("Ready reason = %q, want %q", reason, osrmv1alpha1.ReasonStorageClassNotFound)
	}

	// The admin fixes the cluster: SC + default snapshot class appear. The next poll
	// must resume the build without any CR edits (KTD4).
	if err := c.Create(ctx, wffcStorageClass()); err != nil {
		t.Fatalf("create StorageClass: %v", err)
	}
	if err := c.Create(ctx, defaultSnapshotClass()); err != nil {
		t.Fatalf("create VolumeSnapshotClass: %v", err)
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if reason := readyReason(t, c, ds); reason != string(osrmv1alpha1.ReasonCompiling) {
		t.Errorf("Ready reason = %q, want %q (build resumed)", reason, osrmv1alpha1.ReasonCompiling)
	}
	pvc := &corev1.PersistentVolumeClaim{}
	if err := c.Get(ctx, types.NamespacedName{Name: storage.GetBuildStorageName(ds.Name), Namespace: ds.Namespace}, pvc); err != nil {
		t.Errorf("build PVC should exist after the gate clears: %v", err)
	}
}

func TestReconcileStep3SnapshotClassNotFoundPastGate(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()
	className := "vanished-mid-build"
	ds.Spec.Storage.SnapshotClassName = &className

	s := unitScheme(t)
	rec := events.NewFakeRecorder(10)
	// The gate is skipped (build PVC exists) and the compile succeeded, but the named
	// snapshot class disappeared mid-build: Step 3's own mapping must surface the
	// same reason and detailed message the gate would have.
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, ownedBuildPVC(ds), succeededJob(ds)).
		Build()

	result, err := newFakeReconciler(c, s, rec).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != blockedPollInterval {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, blockedPollInterval)
	}
	cond := readyCondition(t, c, ds)
	if cond.Reason != string(osrmv1alpha1.ReasonSnapshotClassNotFound) {
		t.Errorf("Ready reason = %q, want %q", cond.Reason, osrmv1alpha1.ReasonSnapshotClassNotFound)
	}
	if !strings.Contains(cond.Message, className) {
		t.Errorf("message %q should name the missing class %q", cond.Message, className)
	}
	if e := drainEvent(rec); !strings.Contains(e, string(EventSnapshotClassNotFound)) {
		t.Errorf("event %q should mention %q", e, EventSnapshotClassNotFound)
	}
	assertFinished(t, c, ds, metav1.ConditionFalse)
}

func TestReconcileGateSkippedOncePVCExists(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()

	s := unitScheme(t)
	// The build PVC already exists and the compile succeeded, but the StorageClass is
	// gone (deleted mid-build — it is only needed at provisioning). The gate must NOT
	// re-run and stall the build: reconcile proceeds to the snapshot step.
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, ownedBuildPVC(ds), succeededJob(ds)).
		Build()

	result, err := newFakeReconciler(c, s, events.NewFakeRecorder(10)).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != (ctrl.Result{}) {
		t.Errorf("result = %+v, want no requeue", result)
	}
	if reason := readyReason(t, c, ds); reason != string(osrmv1alpha1.ReasonCreatingSnapshot) {
		t.Errorf("Ready reason = %q, want %q (gate skipped, build progressed)", reason, osrmv1alpha1.ReasonCreatingSnapshot)
	}
}

func TestReconcileSnapshotConflict(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()
	// Owned, succeeded Job → advance to Step 3; a same-named Snapshot the dataset does NOT own.
	foreign := &snapshotv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: ds.Name, Namespace: ds.Namespace},
	}

	s := unitScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, succeededJob(ds), foreign, wffcStorageClass(), defaultSnapshotClass()).
		Build()

	result, err := newFakeReconciler(c, s, events.NewFakeRecorder(10)).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != blockedPollInterval {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, blockedPollInterval)
	}
	if reason := readyReason(t, c, ds); reason != string(osrmv1alpha1.ReasonSnapshotConflict) {
		t.Errorf("Ready reason = %q, want %q", reason, osrmv1alpha1.ReasonSnapshotConflict)
	}
	assertFinished(t, c, ds, metav1.ConditionFalse)
}

// finishedDataset returns a dataset already terminal, with Finished stamped
// finishedAgo in the past — the shape every pass after a build sees.
func finishedDataset(finishedAgo time.Duration) *osrmv1alpha1.OSRMDataset {
	ds := unitDataset()
	ds.Status.Conditions = []metav1.Condition{
		{
			Type:               string(osrmv1alpha1.ConditionFinished),
			Status:             metav1.ConditionTrue,
			Reason:             string(osrmv1alpha1.ReasonSucceeded),
			LastTransitionTime: metav1.NewTime(time.Now().Add(-finishedAgo)),
		},
	}
	return ds
}

// compilePod returns a pod of the dataset's compile Job, matched the way the
// handler finds them: the job-name label plus the Job as controller owner.
func compilePod(ds *osrmv1alpha1.OSRMDataset, job *batchv1.Job, name string) *corev1.Pod {
	controller := true
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ds.Namespace,
			Labels:    map[string]string{batchv1.JobNameLabel: compiler.GetCompileJobName(ds.Name)},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "batch/v1", Kind: "Job", Name: job.Name, UID: job.UID, Controller: &controller,
			}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodSucceeded},
	}
}

func compilePodExists(t *testing.T, c client.Client, ds *osrmv1alpha1.OSRMDataset, name string) bool {
	t.Helper()
	err := c.Get(context.Background(), types.NamespacedName{Name: name, Namespace: ds.Namespace}, &corev1.Pod{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("unexpected error reading pod: %v", err)
	}
	return err == nil
}

// Inside the retention window the pods stay: a log collector, or a person running
// kubectl logs, still has them. The pass only schedules its own return.
func TestReconcileKeepsCompilePodsInsideRetentionWindow(t *testing.T) {
	ctx := context.Background()
	ds := finishedDataset(10 * time.Minute)
	job := succeededJob(ds)
	pod := compilePod(ds, job, "ds-compile-keep")

	s := unitScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, job, pod).
		Build()

	result, err := newFakeReconciler(c, s, events.NewFakeRecorder(10)).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter <= 0 || result.RequeueAfter > compilePodRetention {
		t.Errorf("RequeueAfter = %v, want the remainder of the %v window", result.RequeueAfter, compilePodRetention)
	}
	if !compilePodExists(t, c, ds, pod.Name) {
		t.Error("compile pod was deleted inside the retention window")
	}
}

// Past the window the pods go, which is what releases the build PVC they pin.
func TestReconcileReclaimsCompilePodsAfterRetentionWindow(t *testing.T) {
	ctx := context.Background()
	ds := finishedDataset(compilePodRetention + time.Minute)
	job := succeededJob(ds)
	pod := compilePod(ds, job, "ds-compile-reclaim")

	s := unitScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, job, pod).
		Build()

	result, err := newFakeReconciler(c, s, events.NewFakeRecorder(10)).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// A delete only asks the pod to go, so the pass polls rather than declaring victory.
	if result.RequeueAfter <= 0 {
		t.Errorf("result = %+v, want a requeue until the pods are observed gone", result)
	}
	if compilePodExists(t, c, ds, pod.Name) {
		t.Error("compile pod outlived the retention window")
	}

	// Second pass: nothing left, so the dataset finally goes quiet.
	result, err = newFakeReconciler(c, s, events.NewFakeRecorder(10)).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error on the second pass: %v", err)
	}
	if result != (ctrl.Result{}) {
		t.Errorf("result = %+v, want no requeue once no pods remain", result)
	}
}

// A delete cannot be taken back, so the reclaim must verify ownership and not trust
// the client-forgeable job-name label: a labeled pod this Job does not control is
// someone else's workload.
func TestReconcileReclaimLeavesForeignPodsAlone(t *testing.T) {
	ctx := context.Background()
	ds := finishedDataset(compilePodRetention + time.Minute)
	job := succeededJob(ds)

	ours := compilePod(ds, job, "ds-compile-ours")
	// Same label, no controller owner at all — a bare pod someone created.
	orphan := compilePod(ds, job, "someone-elses-pod")
	orphan.OwnerReferences = nil
	// Same label, controlled by a different Job that merely reuses the name.
	foreignJob := succeededJob(ds)
	foreignJob.UID = "a-different-job"
	adopted := compilePod(ds, foreignJob, "another-jobs-pod")

	s := unitScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, job, ours, orphan, adopted).
		Build()

	if _, err := newFakeReconciler(c, s, events.NewFakeRecorder(10)).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if compilePodExists(t, c, ds, ours.Name) {
		t.Error("the dataset's own compile pod should have been reclaimed")
	}
	if !compilePodExists(t, c, ds, orphan.Name) {
		t.Error("deleted an unowned pod that merely carried the job-name label")
	}
	if !compilePodExists(t, c, ds, adopted.Name) {
		t.Error("deleted a pod controlled by a different Job of the same name")
	}
}

// The Job itself is checked too: one this dataset does not control is not ours, and
// neither are its pods.
func TestReconcileReclaimIgnoresAForeignJob(t *testing.T) {
	ctx := context.Background()
	ds := finishedDataset(compilePodRetention + time.Minute)
	job := succeededJob(ds)
	job.OwnerReferences = nil
	pod := compilePod(ds, job, "not-our-job-pod")

	s := unitScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, job, pod).
		Build()

	result, err := newFakeReconciler(c, s, events.NewFakeRecorder(10)).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != (ctrl.Result{}) {
		t.Errorf("result = %+v, want no requeue for a Job we do not own", result)
	}
	if !compilePodExists(t, c, ds, pod.Name) {
		t.Error("deleted a pod belonging to a Job this dataset does not control")
	}
}

// The invariant the terminal short-circuit exists for: a Finished dataset whose Job
// has already been collected by its TTL must not rebuild anything. The cleanup
// carve-out must not become a path back into the build steps.
func TestReconcileFinishedDatasetNeverRecompiles(t *testing.T) {
	ctx := context.Background()
	ds := finishedDataset(compilePodRetention + time.Hour)

	s := unitScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, wffcStorageClass(), defaultSnapshotClass()).
		Build()

	result, err := newFakeReconciler(c, s, events.NewFakeRecorder(10)).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != (ctrl.Result{}) {
		t.Errorf("result = %+v, want no requeue", result)
	}

	jobs := &batchv1.JobList{}
	if err := c.List(ctx, jobs, client.InNamespace(ds.Namespace)); err != nil {
		t.Fatalf("listing jobs: %v", err)
	}
	if len(jobs.Items) != 0 {
		t.Errorf("a Finished dataset recreated %d compile Job(s)", len(jobs.Items))
	}
	pvcs := &corev1.PersistentVolumeClaimList{}
	if err := c.List(ctx, pvcs, client.InNamespace(ds.Namespace)); err != nil {
		t.Fatalf("listing pvcs: %v", err)
	}
	if len(pvcs.Items) != 0 {
		t.Errorf("a Finished dataset recreated %d build PVC(s)", len(pvcs.Items))
	}
}

// Container names inside the compile Job's pods. Unexported by the compiler
// package; a rename there makes the seeded pod unattributable and fails these
// tests loudly, so the literals cannot drift silently.
const (
	compileContainerName         = "compile"
	compileDownloadContainerName = "download"
)

// failedDatasetCompileJob is the dataset's compile Job failed via a
// podFailurePolicy fail-fast rule.
func failedDatasetCompileJob(ds *osrmv1alpha1.OSRMDataset) *batchv1.Job {
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:            compiler.GetCompileJobName(ds.Name),
			Namespace:       ds.Namespace,
			UID:             types.UID("compile-job-uid-" + ds.Name),
			OwnerReferences: []metav1.OwnerReference{datasetOwnerRef(ds)},
		},
		Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{
			{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: batchv1.JobReasonPodFailurePolicy},
		}},
	}
}

// failedCompilePod is a Failed pod of the dataset's compile Job (job-name
// labeled and Job-controlled — attribution verifies ownership, so the fixture
// must carry the controller ref a real Job-created pod has), shaped further by
// mutate.
func failedCompilePod(ds *osrmv1alpha1.OSRMDataset, mutate func(*corev1.Pod)) *corev1.Pod {
	job := failedDatasetCompileJob(ds)
	controller := true
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      compiler.GetCompileJobName(ds.Name) + "-abc12",
			Namespace: ds.Namespace,
			Labels:    map[string]string{batchv1.JobNameLabel: compiler.GetCompileJobName(ds.Name)},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "batch/v1",
				Kind:       "Job",
				Name:       job.Name,
				UID:        job.UID,
				Controller: &controller,
			}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodFailed},
	}
	mutate(pod)
	return pod
}

// readyMessage returns the dataset's Ready condition message (asserting the
// expected reason on the way).
func readyMessage(t *testing.T, c client.Client, ds *osrmv1alpha1.OSRMDataset,
	wantReason osrmv1alpha1.OSRMDatasetConditionReason) string {
	t.Helper()
	got := &osrmv1alpha1.OSRMDataset{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace}, got); err != nil {
		t.Fatalf("get dataset: %v", err)
	}
	cond := meta.FindStatusCondition(got.Status.Conditions, string(osrmv1alpha1.ConditionReady))
	if cond == nil {
		t.Fatal("expected a Ready condition")
	}
	if cond.Reason != string(wantReason) {
		t.Errorf("Ready reason = %q, want %q", cond.Reason, wantReason)
	}
	return cond.Message
}

// An OOMKilled compile surfaces terminally with a message naming the dataset's
// own field to raise — the actionable half of the OOM fail-fast contract.
func TestReconcileCompileOOMKilled(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()
	failedPod := failedCompilePod(ds, func(pod *corev1.Pod) {
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name: compileContainerName,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				Reason: "OOMKilled", ExitCode: 137,
			}},
		}}
	})

	s := unitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, failedDatasetCompileJob(ds), failedPod, ownedBuildPVC(ds), wffcStorageClass(), defaultSnapshotClass()).
		Build()

	result, err := newFakeReconciler(c, s, rec).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != (ctrl.Result{}) {
		t.Errorf("result = %+v, want no requeue (terminal failure)", result)
	}
	assertBuildPVCGone(t, c, ds)

	msg := readyMessage(t, c, ds, osrmv1alpha1.ReasonCompileOOMKilled)
	if !strings.Contains(msg, "spec.job.resources.limits.memory") {
		t.Errorf("message %q should name the dataset's own field spec.job.resources.limits.memory", msg)
	}
	if e := drainEvent(rec); !strings.Contains(e, string(EventCompileOOMKilled)) {
		t.Errorf("event %q should mention %q", e, EventCompileOOMKilled)
	}
	// The spec is immutable: no retry against the same limit can succeed, so the
	// failure is terminal and the short-circuit stops further work.
	assertFinished(t, c, ds, metav1.ConditionTrue)
}

// A generic compile failure relays the Job's own condition, so e.g. a 24h
// deadline expiry is diagnosable from the dataset alone.
func TestReconcileJobFailedRelaysJobCondition(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()
	failedJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:            compiler.GetCompileJobName(ds.Name),
			Namespace:       ds.Namespace,
			OwnerReferences: []metav1.OwnerReference{datasetOwnerRef(ds)},
		},
		Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{
			Type: batchv1.JobFailed, Status: corev1.ConditionTrue,
			Reason:  batchv1.JobReasonDeadlineExceeded,
			Message: "Job was active longer than specified deadline",
		}}},
	}

	s := unitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, failedJob, wffcStorageClass(), defaultSnapshotClass()).
		Build()

	if _, err := newFakeReconciler(c, s, rec).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	msg := readyMessage(t, c, ds, osrmv1alpha1.ReasonCompileJobFailed)
	if !strings.Contains(msg, "DeadlineExceeded") {
		t.Errorf("message %q should relay the Job's own failure reason", msg)
	}
	assertFinished(t, c, ds, metav1.ConditionTrue)
}

// The pass that finishes a build counts it; the terminal pass after it does not.
func TestDatasetMetricsCountFinishedBuild(t *testing.T) {
	ds := unitDataset()
	s := unitScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, succeededJob(ds), readySnapshot(ds), wffcStorageClass(), defaultSnapshotClass()).
		Build()
	r := newFakeReconciler(c, s, events.NewFakeRecorder(10))
	reg := prometheus.NewRegistry()
	r.Metrics = metrics.New(reg)

	for pass := 1; pass <= 2; pass++ {
		if _, err := reconcileDataset(r, ds); err != nil {
			t.Fatalf("pass %d: unexpected error: %v", pass, err)
		}
		if got, _ := sampleValue(t, reg, "osrm_dataset_builds_total", succeededBuild); got != 1 {
			t.Errorf("after pass %d: osrm_dataset_builds_total{reason=Succeeded} = %v, want 1", pass, got)
		}
	}
}

// A finishing pass whose status patch fails counts nothing; the retry that stores the
// status counts the build once.
func TestDatasetMetricsSkippedWhenStatusPatchFails(t *testing.T) {
	ds := unitDataset()
	s := unitScheme(t)
	failStatusPatch := true
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, succeededJob(ds), readySnapshot(ds), wffcStorageClass(), defaultSnapshotClass()).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, cl client.Client, subResource string, obj client.Object,
				patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if failStatusPatch {
					return apierrors.NewInternalError(errors.New("boom"))
				}
				return cl.SubResource(subResource).Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()
	r := newFakeReconciler(c, s, events.NewFakeRecorder(10))
	reg := prometheus.NewRegistry()
	r.Metrics = metrics.New(reg)

	if _, err := reconcileDataset(r, ds); err == nil {
		t.Fatal("expected the failed status patch to surface as a reconcile error")
	}
	if _, found := sampleValue(t, reg, "osrm_dataset_builds_total", succeededBuild); found {
		t.Error("osrm_dataset_builds_total{reason=Succeeded} exists after a failed status patch, want no series")
	}

	failStatusPatch = false
	if _, err := reconcileDataset(r, ds); err != nil {
		t.Fatalf("retry: unexpected error: %v", err)
	}
	if got, _ := sampleValue(t, reg, "osrm_dataset_builds_total", succeededBuild); got != 1 {
		t.Errorf("after the retry: osrm_dataset_builds_total{reason=Succeeded} = %v, want 1", got)
	}
}

// The pass reads the dataset from the API server, so a cache that still shows the
// finished build as running cannot make it finish, and count, a second time.
func TestDatasetMetricsCountedOnceWithStaleCache(t *testing.T) {
	stale := unitDataset()
	finished := unitDataset()
	meta.SetStatusCondition(&finished.Status.Conditions, metav1.Condition{
		Type: string(osrmv1alpha1.ConditionFinished), Status: metav1.ConditionTrue,
		Reason: string(osrmv1alpha1.ReasonSucceeded), Message: "Build finished",
	})

	s := unitScheme(t)
	statusPatches := 0
	cached := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(stale, succeededJob(stale), readySnapshot(stale), wffcStorageClass(), defaultSnapshotClass()).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, cl client.Client, subResource string, obj client.Object,
				patch client.Patch, opts ...client.SubResourcePatchOption) error {
				statusPatches++
				return cl.SubResource(subResource).Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()
	apiServer := fake.NewClientBuilder().WithScheme(s).WithObjects(finished).Build()
	r := newFakeReconciler(cached, s, events.NewFakeRecorder(10))
	r.APIReader = apiServer
	reg := prometheus.NewRegistry()
	r.Metrics = metrics.New(reg)

	if _, err := reconcileDataset(r, stale); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if _, found := sampleValue(t, reg, "osrm_dataset_builds_total", succeededBuild); found {
		t.Error("osrm_dataset_builds_total{reason=Succeeded} exists, want no series: the pass must not be observed")
	}
	if statusPatches != 0 {
		t.Errorf("%d status patches sent, want none for a finished dataset", statusPatches)
	}
}

// succeededBuild selects the builds_total series of successful builds. Each test's
// registry holds one dataset, so the reason alone names the series.
var succeededBuild = map[string]string{"reason": string(osrmv1alpha1.ReasonSucceeded)}

func reconcileDataset(r *OSRMDatasetReconciler, ds *osrmv1alpha1.OSRMDataset) (ctrl.Result, error) {
	return r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
}
