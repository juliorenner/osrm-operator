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
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
)

// The serving config surface — the autoscaling bounds, the disruption budget, the
// placement fields and the scale subresource — is validated by the API server, so
// these specs exercise it through a real one.
var _ = Describe("OSRMDeployment Controller", func() {
	Context("Serving API validation", func() {
		ctx := context.Background()

		cpuRequest := func(cpu string) *osrmv1alpha1.ComputeResources {
			return &osrmv1alpha1.ComputeResources{
				Requests: &osrmv1alpha1.ComputeQuantities{CPU: quantityPtr(cpu)},
			}
		}

		minAvailable := func(value intstr.IntOrString) *osrmv1alpha1.DisruptionBudgetSpec {
			return &osrmv1alpha1.DisruptionBudgetSpec{MinAvailable: &value}
		}

		maxUnavailable := func(value intstr.IntOrString) *osrmv1alpha1.DisruptionBudgetSpec {
			return &osrmv1alpha1.DisruptionBudgetSpec{MaxUnavailable: &value}
		}

		It("should default targetCPUUtilizationPercentage to 60", func() {
			deployment := newDeployment("autoscaling-default-target")
			deployment.Spec.Serving.Resources = cpuRequest("2")
			deployment.Spec.Serving.Autoscaling = &osrmv1alpha1.AutoscalingSpec{MinReplicas: 2, MaxReplicas: 10}
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			})

			fetched := &osrmv1alpha1.OSRMDeployment{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), fetched)).To(Succeed())
			Expect(fetched.Spec.Serving.Autoscaling.TargetCPUUtilizationPercentage).To(Equal(ptr.To(int32(60))))
		})

		It("should reject maxReplicas below minReplicas, and minReplicas 0", func() {
			deployment := newDeployment("autoscaling-max-below-min")
			deployment.Spec.Serving.Resources = cpuRequest("2")
			deployment.Spec.Serving.Autoscaling = &osrmv1alpha1.AutoscalingSpec{MinReplicas: 5, MaxReplicas: 2}
			err := k8sClient.Create(ctx, deployment)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("maxReplicas must not be below minReplicas"))

			deployment = newDeployment("autoscaling-zero-min")
			deployment.Spec.Serving.Resources = cpuRequest("2")
			deployment.Spec.Serving.Autoscaling = &osrmv1alpha1.AutoscalingSpec{MinReplicas: 0, MaxReplicas: 10}
			err = k8sClient.Create(ctx, deployment)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("minReplicas"))

			// Equal bounds are a fixed count the autoscaler may not move, and
			// they are the edge the comparison has to admit.
			deployment = newDeployment("autoscaling-equal-bounds")
			deployment.Spec.Serving.Resources = cpuRequest("2")
			deployment.Spec.Serving.Autoscaling = &osrmv1alpha1.AutoscalingSpec{MinReplicas: 3, MaxReplicas: 3}
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
		})

		It("should reject autoscaling without a non-zero cpu request", func() {
			// The autoscaler's target is a percentage of the cpu request, so a
			// missing or zero request leaves it with nothing to scale on.
			deployment := newDeployment("autoscaling-no-cpu-request")
			deployment.Spec.Serving.Autoscaling = &osrmv1alpha1.AutoscalingSpec{MinReplicas: 2, MaxReplicas: 10}
			err := k8sClient.Create(ctx, deployment)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec.serving.resources.requests.cpu"))

			// "0m" is a second spelling of zero that only a quantity comparison
			// catches; a string check against "0" would let it through.
			for _, cpu := range []string{"0", "0m"} {
				deployment.Spec.Serving.Resources = cpuRequest(cpu)
				err = k8sClient.Create(ctx, deployment)
				Expect(err).To(HaveOccurred(), cpu)
				Expect(err.Error()).To(ContainSubstring("spec.serving.resources.requests.cpu"), cpu)
			}

			deployment.Spec.Serving.Resources = cpuRequest("100m")
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
		})

		It("should reject replicas above the autoscaling ceiling", func() {
			const aboveCeiling = "replicas must not be above the pod count ceiling"

			for i, tc := range []struct {
				replicas    int32
				autoscaling *osrmv1alpha1.AutoscalingSpec
				rejected    bool
			}{
				{replicas: 10, autoscaling: &osrmv1alpha1.AutoscalingSpec{MinReplicas: 2, MaxReplicas: 4},
					rejected: true},
				// The ceiling itself is a count the autoscaler writes, so the
				// comparison has to admit it.
				{replicas: 4, autoscaling: &osrmv1alpha1.AutoscalingSpec{MinReplicas: 2, MaxReplicas: 4}},
				{replicas: 3, autoscaling: &osrmv1alpha1.AutoscalingSpec{MinReplicas: 2, MaxReplicas: 4}},
				// Without autoscaling there is no ceiling to exceed.
				{replicas: 10},
			} {
				deployment := newDeployment(fmt.Sprintf("replicas-ceiling-%d", i))
				deployment.Spec.Serving.Replicas = ptr.To(tc.replicas)
				deployment.Spec.Serving.Autoscaling = tc.autoscaling
				deployment.Spec.Serving.Resources = cpuRequest("2")

				err := k8sClient.Create(ctx, deployment)
				if tc.rejected {
					Expect(err).To(HaveOccurred(), "case %d", i)
					Expect(err.Error()).To(ContainSubstring(aboveCeiling), "case %d", i)
					continue
				}
				Expect(err).NotTo(HaveOccurred(), "case %d", i)
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			}

			// The reported over-count came from an edit of a serving resource,
			// not a create, and that is the path the rule has to close.
			serving := newDeployment("replicas-ceiling-edit")
			serving.Spec.Serving.Replicas = ptr.To(int32(2))
			serving.Spec.Serving.Autoscaling = &osrmv1alpha1.AutoscalingSpec{MinReplicas: 2, MaxReplicas: 4}
			serving.Spec.Serving.Resources = cpuRequest("2")
			Expect(k8sClient.Create(ctx, serving)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, serving)).To(Succeed())
			})

			serving.Spec.Serving.Replicas = ptr.To(int32(10))
			err := k8sClient.Update(ctx, serving)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(aboveCeiling))
		})

		It("should reject a disruption budget with both fields or neither", func() {
			deployment := newDeployment("budget-both-fields")
			deployment.Spec.Serving.DisruptionBudget = &osrmv1alpha1.DisruptionBudgetSpec{
				MinAvailable:   ptr.To(intstr.FromInt32(1)),
				MaxUnavailable: ptr.To(intstr.FromInt32(1)),
			}
			err := k8sClient.Create(ctx, deployment)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("exactly one of minAvailable or maxUnavailable"))

			deployment = newDeployment("budget-neither-field")
			deployment.Spec.Serving.DisruptionBudget = &osrmv1alpha1.DisruptionBudgetSpec{}
			err = k8sClient.Create(ctx, deployment)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("exactly one of minAvailable or maxUnavailable"))
		})

		It("should reject a disruption budget that leaves no room to evict", func() {
			const (
				belowFloor     = "minAvailable must be below the pod count floor"
				percentageOver = "minAvailable percentage must round up to fewer pods than the pod count floor"
				resolvesToZero = "maxUnavailable must not resolve to zero pods"
			)

			for i, tc := range []struct {
				replicas    int32
				autoscaling *osrmv1alpha1.AutoscalingSpec
				budget      *osrmv1alpha1.DisruptionBudgetSpec
				message     string
			}{
				{replicas: 2, budget: minAvailable(intstr.FromInt32(2)),
					message: belowFloor},
				// The floor is minReplicas, not replicas: the autoscaler may walk
				// the count down to 2, where a budget of 4 blocks every eviction.
				{replicas: 5, autoscaling: &osrmv1alpha1.AutoscalingSpec{MinReplicas: 2, MaxReplicas: 10},
					budget: minAvailable(intstr.FromInt32(4)), message: belowFloor},
				{replicas: 2, budget: minAvailable(intstr.FromString("51%")),
					message: percentageOver},
				{replicas: 3, budget: minAvailable(intstr.FromString("67%")),
					message: percentageOver},
				// Against the minReplicas floor of 1 even half the pods is every
				// pod; a rule reading replicas would accept this.
				{replicas: 5, autoscaling: &osrmv1alpha1.AutoscalingSpec{MinReplicas: 1, MaxReplicas: 10},
					budget: minAvailable(intstr.FromString("50%")), message: percentageOver},
				{replicas: 2, budget: maxUnavailable(intstr.FromInt32(0)),
					message: resolvesToZero},
				{replicas: 2, budget: maxUnavailable(intstr.FromString("0%")),
					message: resolvesToZero},
				// "00%" matches the percentage pattern as readily as "0%", so the
				// rule has to test the value rather than the spelling.
				{replicas: 2, budget: maxUnavailable(intstr.FromString("00%")),
					message: resolvesToZero},
			} {
				deployment := newDeployment(fmt.Sprintf("budget-deadlock-%d", i))
				deployment.Spec.Serving.Replicas = ptr.To(tc.replicas)
				deployment.Spec.Serving.Autoscaling = tc.autoscaling
				deployment.Spec.Serving.DisruptionBudget = tc.budget
				deployment.Spec.Serving.Resources = cpuRequest("2")
				err := k8sClient.Create(ctx, deployment)
				Expect(err).To(HaveOccurred(), "case %d", i)
				Expect(err.Error()).To(ContainSubstring(tc.message), "case %d", i)
			}
		})

		It("should accept a disruption budget that stays inside the floor", func() {
			for i, tc := range []struct {
				replicas    int32
				autoscaling *osrmv1alpha1.AutoscalingSpec
				budget      *osrmv1alpha1.DisruptionBudgetSpec
			}{
				{replicas: 2, budget: minAvailable(intstr.FromInt32(1))},
				// A replicas-based check would wrongly reject this: replicas
				// carries its default of 1 while the floor is minReplicas.
				{replicas: 1, autoscaling: &osrmv1alpha1.AutoscalingSpec{MinReplicas: 5, MaxReplicas: 10},
					budget: minAvailable(intstr.FromInt32(3))},
				{replicas: 2, budget: minAvailable(intstr.FromString("50%"))},
				// A percentage against a minReplicas floor, where replicas is
				// left to its default: a rule reading replicas would reject it.
				{autoscaling: &osrmv1alpha1.AutoscalingSpec{MinReplicas: 5, MaxReplicas: 10},
					budget: minAvailable(intstr.FromString("80%"))},
				{replicas: 2, budget: maxUnavailable(intstr.FromInt32(1))},
				{replicas: 2, budget: maxUnavailable(intstr.FromString("25%"))},
				{replicas: 7, budget: maxUnavailable(intstr.FromString("25%"))},
			} {
				deployment := newDeployment(fmt.Sprintf("budget-valid-%d", i))
				if tc.replicas > 0 {
					deployment.Spec.Serving.Replicas = ptr.To(tc.replicas)
				}
				deployment.Spec.Serving.Autoscaling = tc.autoscaling
				deployment.Spec.Serving.DisruptionBudget = tc.budget
				deployment.Spec.Serving.Resources = cpuRequest("2")
				Expect(k8sClient.Create(ctx, deployment)).To(Succeed(), "case %d", i)
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			}
		})

		It("should reject a malformed disruption budget value", func() {
			const (
				shape      = `should match '^([0-9]{1,2}|100)%$'`
				wholeRange = "must be a whole number between 0 and 2147483647"
			)

			for i, tc := range []struct {
				budget  *osrmv1alpha1.DisruptionBudgetSpec
				message string
			}{
				{minAvailable(intstr.FromString("25 %")), shape},
				{minAvailable(intstr.FromString("120%")), shape},
				{maxUnavailable(intstr.FromString("25 %")), shape},
				{minAvailable(intstr.FromInt32(-1)), "minAvailable " + wholeRange},
				{maxUnavailable(intstr.FromInt32(-1)), "maxUnavailable " + wholeRange},
			} {
				deployment := newDeployment(fmt.Sprintf("budget-malformed-%d", i))
				deployment.Spec.Serving.Replicas = ptr.To(int32(4))
				deployment.Spec.Serving.DisruptionBudget = tc.budget
				err := k8sClient.Create(ctx, deployment)
				Expect(err).To(HaveOccurred(), "case %d", i)
				Expect(err.Error()).To(ContainSubstring(tc.message), "case %d", i)
				// The percentage rules check the shape before converting, so a
				// malformed value reports the shape and nothing else: no
				// conversion failure, and no complaint about the pod count.
				Expect(err.Error()).NotTo(ContainSubstring("type conversion error"), "case %d", i)
				if tc.message == shape {
					Expect(err.Error()).NotTo(ContainSubstring("pod count floor"), "case %d", i)
				}
			}
		})

		It("should reject a disruption budget number past the 32-bit limit", func() {
			// Such a number is stored verbatim and then decodes into nothing, so
			// one of them stalls every typed reader of the API. The Go field
			// cannot hold it, so only a written-out manifest can carry it.
			for i, field := range []string{"minAvailable", "maxUnavailable"} {
				raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(
					newDeployment(fmt.Sprintf("budget-overflow-%d", i)))
				Expect(err).NotTo(HaveOccurred())
				oversized := &unstructured.Unstructured{Object: raw}
				oversized.SetGroupVersionKind(osrmv1alpha1.SchemeGroupVersion.WithKind("OSRMDeployment"))
				Expect(unstructured.SetNestedField(oversized.Object, int64(2147483648),
					"spec", "serving", "disruptionBudget", field)).To(Succeed())

				err = k8sClient.Create(ctx, oversized)
				Expect(err).To(HaveOccurred(), field)
				Expect(err.Error()).To(ContainSubstring(
					field+" must be a whole number between 0 and 2147483647"), field)
			}
		})

		It("should reject a malformed priorityClassName", func() {
			deployment := newDeployment("bad-priority-class")
			deployment.Spec.Serving.PriorityClassName = "Bad_Name"
			err := k8sClient.Create(ctx, deployment)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("priorityClassName"))

			// An empty name only reaches the API server when it is written out:
			// the Go field omits itself from the request, which is how "unset"
			// is expressed. A manifest that spells it out is still rejected.
			raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(newDeployment("empty-priority-class"))
			Expect(err).NotTo(HaveOccurred())
			empty := &unstructured.Unstructured{Object: raw}
			empty.SetGroupVersionKind(osrmv1alpha1.SchemeGroupVersion.WithKind("OSRMDeployment"))
			Expect(unstructured.SetNestedField(empty.Object, "", "spec", "serving", "priorityClassName")).To(Succeed())
			err = k8sClient.Create(ctx, empty)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("priorityClassName"))
		})

		It("should round-trip a full affinity block", func() {
			deployment := newDeployment("affinity-roundtrip")
			deployment.Spec.Serving.PriorityClassName = "routing-critical"
			deployment.Spec.Serving.Affinity = &corev1.Affinity{
				NodeAffinity: &corev1.NodeAffinity{
					RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
						NodeSelectorTerms: []corev1.NodeSelectorTerm{{
							MatchExpressions: []corev1.NodeSelectorRequirement{{
								Key:      testPoolLabelKey,
								Operator: corev1.NodeSelectorOpIn,
								Values:   []string{testServePool},
							}},
						}},
					},
				},
				PodAntiAffinity: &corev1.PodAntiAffinity{
					PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{
						Weight: 100,
						PodAffinityTerm: corev1.PodAffinityTerm{
							TopologyKey: corev1.LabelTopologyZone,
							LabelSelector: &metav1.LabelSelector{
								MatchLabels: osrmv1alpha1.DeploymentLabels("affinity-roundtrip"),
							},
						},
					}},
				},
			}
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			})

			fetched := &osrmv1alpha1.OSRMDeployment{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), fetched)).To(Succeed())
			Expect(fetched.Spec.Serving.Affinity).To(Equal(deployment.Spec.Serving.Affinity))
			Expect(fetched.Spec.Serving.PriorityClassName).To(Equal("routing-critical"))
		})

		It("should report status.replicas and status.selector through the scale subresource", func() {
			deployment := newDeployment("scale-subresource")
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			})

			deployment.Status.Replicas = 3
			deployment.Status.Selector = osrmv1alpha1.DeploymentSelector(deployment.Name)
			Expect(k8sClient.Status().Update(ctx, deployment)).To(Succeed())

			scale := &autoscalingv1.Scale{}
			Expect(k8sClient.SubResource("scale").Get(ctx, deployment, scale)).To(Succeed())
			Expect(scale.Spec.Replicas).To(Equal(int32(1)))
			Expect(scale.Status.Replicas).To(Equal(int32(3)))
			Expect(scale.Status.Selector).To(Equal("osrm.juliorenner/deployment=scale-subresource"))
		})

		It("should write spec.serving.replicas through the scale subresource", func() {
			deployment := newDeployment("scale-write")
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			})
			generation := deployment.Generation

			scale := &autoscalingv1.Scale{}
			Expect(k8sClient.SubResource("scale").Get(ctx, deployment, scale)).To(Succeed())
			scale.Spec.Replicas = 4
			Expect(k8sClient.SubResource("scale").Update(ctx, deployment, client.WithSubResourceBody(scale))).To(Succeed())

			fetched := &osrmv1alpha1.OSRMDeployment{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), fetched)).To(Succeed())
			Expect(fetched.Spec.Serving.Replicas).To(Equal(ptr.To(int32(4))))
			// A scale write is a spec write: it moves generation, which is why an
			// autoscaler's write is not inert for the rest of the pass.
			Expect(fetched.Generation).To(BeNumerically(">", generation))
		})

		It("should admit a scale write at maxReplicas and refuse one above it", func() {
			// The scale subresource runs the same rules as a spec write, so a
			// ceiling rule the autoscaler's own writes could violate would stop
			// it scaling at all. maxReplicas is the highest count it writes.
			deployment := newDeployment("scale-write-ceiling")
			deployment.Spec.Serving.Replicas = ptr.To(int32(2))
			deployment.Spec.Serving.Autoscaling = &osrmv1alpha1.AutoscalingSpec{MinReplicas: 2, MaxReplicas: 4}
			deployment.Spec.Serving.Resources = cpuRequest("2")
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			})

			scale := &autoscalingv1.Scale{}
			Expect(k8sClient.SubResource("scale").Get(ctx, deployment, scale)).To(Succeed())
			scale.Spec.Replicas = 4
			Expect(k8sClient.SubResource("scale").Update(ctx, deployment,
				client.WithSubResourceBody(scale))).To(Succeed())

			fetched := &osrmv1alpha1.OSRMDeployment{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), fetched)).To(Succeed())
			Expect(fetched.Spec.Serving.Replicas).To(Equal(ptr.To(int32(4))))

			Expect(k8sClient.SubResource("scale").Get(ctx, fetched, scale)).To(Succeed())
			scale.Spec.Replicas = 5
			err := k8sClient.SubResource("scale").Update(ctx, fetched, client.WithSubResourceBody(scale))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("replicas must not be above the pod count ceiling"))
		})

		It("should serve the scale subresource for a resource that never mentions spec.serving", func() {
			// The Go struct always sends an (empty) serving object, so only a
			// hand-written manifest can leave the parent out — and the scale
			// subresource has to read a replica count out of it anyway.
			raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(newDeployment("scale-no-serving"))
			Expect(err).NotTo(HaveOccurred())
			bare := &unstructured.Unstructured{Object: raw}
			bare.SetGroupVersionKind(osrmv1alpha1.SchemeGroupVersion.WithKind("OSRMDeployment"))
			unstructured.RemoveNestedField(bare.Object, "spec", "serving")
			Expect(k8sClient.Create(ctx, bare)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, bare)).To(Succeed())
			})

			// The scale subresource is read through the typed object: the
			// unstructured client cannot carry a typed Scale body.
			fetched := &osrmv1alpha1.OSRMDeployment{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(bare), fetched)).To(Succeed())

			scale := &autoscalingv1.Scale{}
			Expect(k8sClient.SubResource("scale").Get(ctx, fetched, scale)).To(Succeed())
			Expect(scale.Spec.Replicas).To(Equal(int32(1)))
		})
	})
})
