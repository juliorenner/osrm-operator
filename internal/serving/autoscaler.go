package serving

import (
	"context"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	autoscalingv2ac "k8s.io/client-go/applyconfigurations/autoscaling/v2"
	"k8s.io/utils/ptr"
)

const (
	// The autoscaler's behavior, which the operator sets itself and does not surface
	// in the API. Both directions are deliberately slow, and the numbers cannot be
	// recovered from the workload by reading them:
	//
	//   - Up: a new pod restores its own disk snapshot and loads a multi-GB graph, so
	//     it costs minutes rather than seconds. One pod per 600s is six per hour,
	//     which is at or under the roughly six disk-restores per snapshot, per target
	//     zone, per hour that GCP Compute Engine allows — the one provider limit this
	//     repo has measured, not a figure that holds everywhere. Past the limit the
	//     extra pods sit Pending until the window resets.
	//   - Down: removing a pod is instant and free, but RE-ADDING one costs the price
	//     above, so flapping is expensive in one direction only. The half-hour
	//     stabilization window is what keeps the count from flipping: a pod is
	//     dropped only after demand stayed low for the whole window.
	//
	// Kubernetes' own defaults are the opposite — scale up by doubling, scale down
	// after 300s — which suits a cheap stateless pod and not one that restores a disk.
	autoscalerScaleUpStabilizationSeconds   int32 = 120
	autoscalerScaleDownStabilizationSeconds int32 = 1800
	autoscalerPolicyPods                    int32 = 1
	autoscalerPolicyPeriodSeconds           int32 = 600

	// defaultTargetCPUUtilizationPercentage is the fallback when
	// spec.serving.autoscaling.targetCPUUtilizationPercentage is nil: the CRD carries
	// the same default, but a pure builder cannot rely on API-server defaulting.
	defaultTargetCPUUtilizationPercentage int32 = 60
)

// reconcileAutoscaler brings the owned HorizontalPodAutoscaler in line with
// spec.serving.autoscaling. The mechanics — the ownership guard, the conflict report,
// the guarded delete — are reconcileOptionalResource's, which the disruption budget
// step shares.
func (h *ServingHandler) reconcileAutoscaler(ctx context.Context,
	dep *osrmv1alpha1.OSRMDeployment) (conflict bool, err error) {
	return h.reconcileOptionalResource(ctx, dep, optionalResource{
		kind:   "autoscaler",
		name:   GetAutoscalerName(dep),
		live:   &autoscalingv2.HorizontalPodAutoscaler{},
		wanted: dep.Spec.Serving.Autoscaling != nil,
		build:  func() runtime.ApplyConfiguration { return BuildServingAutoscaler(dep) },
	})
}

// BuildServingAutoscaler constructs the apply configuration for the OSRMDeployment's
// HorizontalPodAutoscaler, controller-owned by it. Callers build it only when
// spec.serving.autoscaling is set.
//
// The scale target is the OSRMDeployment itself, through the scale subresource its
// CRD declares, and not the serving Deployment: the operator asserts that
// Deployment's own replica count on every apply, so an autoscaler pointed at it would
// be a second writer of one field. Writing the custom resource instead leaves
// spec.serving.replicas with exactly one writer at a time — the user, or this
// autoscaler — and the operator still reads it and asserts it downstream.
//
// It scales on CPU alone. An OSRM pod's memory follows the compiled dataset, not the
// request rate, so scaling horizontally on memory would add pods that each need the
// same large footprint without reducing any one pod's.
//
// Exported for the manifest renderer (hack/render), which the static scans read the
// generated serving resources from.
func BuildServingAutoscaler(
	dep *osrmv1alpha1.OSRMDeployment) *autoscalingv2ac.HorizontalPodAutoscalerApplyConfiguration {
	autoscaling := dep.Spec.Serving.Autoscaling

	return autoscalingv2ac.HorizontalPodAutoscaler(GetAutoscalerName(dep), dep.Namespace).
		WithLabels(osrmv1alpha1.DeploymentLabels(dep.Name)).
		WithOwnerReferences(controllerOwnerRef(dep)).
		WithSpec(autoscalingv2ac.HorizontalPodAutoscalerSpec().
			WithScaleTargetRef(autoscalingv2ac.CrossVersionObjectReference().
				WithAPIVersion(osrmv1alpha1.GroupVersion.String()).
				WithKind(osrmDeploymentKind).
				WithName(dep.Name)).
			WithMinReplicas(autoscaling.MinReplicas).
			WithMaxReplicas(autoscaling.MaxReplicas).
			WithMetrics(cpuUtilizationMetric(autoscaling)).
			WithBehavior(slowBothWaysBehavior()))
}

// cpuUtilizationMetric targets CPU as a percentage of the serving container's CPU
// request. Admission requires that request to exist and to be above zero, because a
// percentage of nothing leaves the autoscaler reporting an unknown metric for good.
func cpuUtilizationMetric(
	autoscaling *osrmv1alpha1.AutoscalingSpec) *autoscalingv2ac.MetricSpecApplyConfiguration {
	target := ptr.Deref(autoscaling.TargetCPUUtilizationPercentage, defaultTargetCPUUtilizationPercentage)

	return autoscalingv2ac.MetricSpec().
		WithType(autoscalingv2.ResourceMetricSourceType).
		WithResource(autoscalingv2ac.ResourceMetricSource().
			WithName(corev1.ResourceCPU).
			WithTarget(autoscalingv2ac.MetricTarget().
				WithType(autoscalingv2.UtilizationMetricType).
				WithAverageUtilization(target)))
}

// slowBothWaysBehavior is the scaling behavior the operator imposes — see the
// autoscaler constants for why each number is what it is. It is not user-settable, so
// every apply asserts it again and a hand edit does not survive the next pass.
func slowBothWaysBehavior() *autoscalingv2ac.HorizontalPodAutoscalerBehaviorApplyConfiguration {
	return autoscalingv2ac.HorizontalPodAutoscalerBehavior().
		WithScaleUp(oneWholePodBehind(autoscalerScaleUpStabilizationSeconds)).
		WithScaleDown(oneWholePodBehind(autoscalerScaleDownStabilizationSeconds))
}

// oneWholePodBehind is one scaling direction: a single whole-pod policy, on the shared
// period, behind the stabilization window this direction is given. Pods and not
// Percent, because a percentage policy moves the count by a multiple of itself, which
// is the doubling this workload cannot absorb.
func oneWholePodBehind(stabilizationSeconds int32) *autoscalingv2ac.HPAScalingRulesApplyConfiguration {
	return autoscalingv2ac.HPAScalingRules().
		WithStabilizationWindowSeconds(stabilizationSeconds).
		WithPolicies(autoscalingv2ac.HPAScalingPolicy().
			WithType(autoscalingv2.PodsScalingPolicy).
			WithValue(autoscalerPolicyPods).
			WithPeriodSeconds(autoscalerPolicyPeriodSeconds))
}
