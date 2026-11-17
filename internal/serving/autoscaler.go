package serving

import (
	"context"
	"fmt"

	"github.com/juliorenner/osrm-operator/api/v1alpha1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	autoscalingv2ac "k8s.io/client-go/applyconfigurations/autoscaling/v2"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// reconcileAutoscaler brings the owned HorizontalPodAutoscaler in line with
// spec.serving.autoscaling: applied while the block is set, deleted once it is gone.
// It reports a conflict instead of writing when an autoscaler of the generated name
// exists that this OSRMDeployment does not control.
//
// The conflict is reported rather than returned as an error on purpose: the pass has
// already reconciled the Deployment and the Service by the time it runs, and a
// foreign object holding this name must not be able to hold up a dataset swap, a pod
// template fix, or the status the controller writes afterwards.
//
// With the block unset there is nothing to contend over, so a foreign autoscaler is
// left alone and reported as nothing: the operator wants no autoscaler, and whose
// object holds the name is then not its business. Only the delete is guarded, so an
// autoscaler the operator never created is never removed either.
//
// Worth knowing, because nothing here can detect it: the serving Deployment carries
// the same name as the OSRMDeployment, so a user-made autoscaler on
// Deployment/<name> ends up driving the same pods as the one applied here. Two
// autoscalers over one set of pods make both stop with ScalingActive=False
// AmbiguousSelector, and neither recovers on its own. A name-based read cannot see
// that one — it holds a different name — so the remedy is documented rather than
// detected: drive the pod count through this field or through your own autoscaler on
// the OSRMDeployment, never both.
func (h *ServingHandler) reconcileAutoscaler(ctx context.Context,
	dep *v1alpha1.OSRMDeployment) (conflict bool, err error) {
	key := client.ObjectKey{Name: GetAutoscalerName(dep), Namespace: dep.Namespace}
	live, exists, err := h.k8s.getAutoscaler(ctx, key)
	if err != nil {
		return false, fmt.Errorf("retrieving autoscaler: %w", err)
	}
	owned := exists && metav1.IsControlledBy(live, dep)

	if dep.Spec.Serving.Autoscaling == nil {
		if !owned {
			return false, nil
		}
		if err := h.k8s.deleteAutoscaler(ctx, key); err != nil {
			return false, fmt.Errorf("deleting autoscaler: %w", err)
		}
		return false, nil
	}

	if exists && !owned {
		return true, nil
	}
	if err := h.k8s.applyAutoscaler(ctx, dep, owned); err != nil {
		return false, fmt.Errorf("applying autoscaler: %w", err)
	}
	return false, nil
}

func (k *k8sHandler) getAutoscaler(ctx context.Context,
	key client.ObjectKey) (*autoscalingv2.HorizontalPodAutoscaler, bool, error) {
	hpa := &autoscalingv2.HorizontalPodAutoscaler{}
	err := k.client.Get(ctx, key, hpa)

	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}

	return hpa, true, nil
}

// applyAutoscaler reconciles the owned autoscaler toward the desired spec via
// server-side apply under the operator's field manager, creating it if absent, so a
// hand edit to the fields the operator asserts is corrected on the next pass
// (ADR-0011). force has the same ownership-verdict semantics as applyDeployment.
func (k *k8sHandler) applyAutoscaler(ctx context.Context, dep *v1alpha1.OSRMDeployment, force bool) error {
	return k.client.Apply(ctx, BuildServingAutoscaler(dep), applyOpts(force)...)
}

// deleteAutoscaler removes the autoscaler the operator no longer wants. A NotFound is
// the state it was after, so it is not an error: the garbage collector, a user, or an
// earlier pass may have removed the object already.
func (k *k8sHandler) deleteAutoscaler(ctx context.Context, key client.ObjectKey) error {
	hpa := &autoscalingv2.HorizontalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
	}
	return client.IgnoreNotFound(k.client.Delete(ctx, hpa))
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
// Exported so the manifest renderer (hack/render) can emit the generated autoscaler
// for static scanning.
func BuildServingAutoscaler(
	dep *v1alpha1.OSRMDeployment) *autoscalingv2ac.HorizontalPodAutoscalerApplyConfiguration {
	autoscaling := dep.Spec.Serving.Autoscaling

	return autoscalingv2ac.HorizontalPodAutoscaler(GetAutoscalerName(dep), dep.Namespace).
		WithLabels(v1alpha1.DeploymentLabels(dep.Name)).
		WithOwnerReferences(controllerOwnerRef(dep)).
		WithSpec(autoscalingv2ac.HorizontalPodAutoscalerSpec().
			WithScaleTargetRef(autoscalingv2ac.CrossVersionObjectReference().
				WithAPIVersion(v1alpha1.GroupVersion.String()).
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
	autoscaling *v1alpha1.AutoscalingSpec) *autoscalingv2ac.MetricSpecApplyConfiguration {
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
		WithScaleUp(onePodPer(autoscalerScaleUpStabilizationSeconds)).
		WithScaleDown(onePodPer(autoscalerScaleDownStabilizationSeconds))
}

// onePodPer is one scaling direction: a single whole-pod policy behind the given
// stabilization window. Pods and not Percent, because a percentage policy moves the
// count by a multiple of itself, which is the doubling this workload cannot absorb.
func onePodPer(stabilizationSeconds int32) *autoscalingv2ac.HPAScalingRulesApplyConfiguration {
	return autoscalingv2ac.HPAScalingRules().
		WithStabilizationWindowSeconds(stabilizationSeconds).
		WithPolicies(autoscalingv2ac.HPAScalingPolicy().
			WithType(autoscalingv2.PodsScalingPolicy).
			WithValue(autoscalerPolicyPods).
			WithPeriodSeconds(autoscalerPolicyPeriodSeconds))
}
