package serving

import (
	"context"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/intstr"
	appsv1ac "k8s.io/client-go/applyconfigurations/apps/v1"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	metav1ac "k8s.io/client-go/applyconfigurations/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// defaultReplicas is the fallback when spec.serving.replicas is nil (the CRD
	// defaults it to 1, but a pure builder cannot rely on API-server defaulting).
	defaultReplicas int32 = 1

	// The Deployment's progress deadline must be explicit: the API default is far
	// below the startup-probe ceiling (see the pod spec's probe constants), so every
	// healthy dataset swap would be stamped ProgressDeadlineExceeded mid-rollout.
	// Derived from the startup probe constants so the arithmetic has one owner; the
	// margin absorbs pod scheduling, snapshot-restore provisioning, and image pull —
	// the time before the startup probe even begins counting.
	servingProgressDeadlineMarginSeconds int32 = 300
	servingProgressDeadlineSeconds             = startupProbePeriodSeconds*startupProbeFailureThreshold +
		servingProgressDeadlineMarginSeconds
)

func (k *k8sHandler) getDeployment(ctx context.Context, key client.ObjectKey) (*appsv1.Deployment, bool, error) {
	return getDeploymentFrom(ctx, k.client, key)
}

func (k *k8sHandler) getDeploymentUncached(ctx context.Context,
	key client.ObjectKey) (*appsv1.Deployment, bool, error) {
	return getDeploymentFrom(ctx, k.uncached, key)
}

func getDeploymentFrom(ctx context.Context, r client.Reader,
	key client.ObjectKey) (*appsv1.Deployment, bool, error) {
	deploy := &appsv1.Deployment{}
	err := r.Get(ctx, key, deploy)

	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}

	return deploy, true, nil
}

// applyDeployment reconciles the serving Deployment toward the desired spec, creating
// it if absent. owned is the caller's ownership verdict: only an object verified as
// ours may have its fields taken over (ADR-0011).
func (k *k8sHandler) applyDeployment(ctx context.Context,
	dep *osrmv1alpha1.OSRMDeployment, ds *osrmv1alpha1.OSRMDataset, owned bool) (*appsv1.Deployment, error) {
	desired, err := BuildServingDeployment(dep, ds)
	if err != nil {
		return nil, err
	}
	// Apply decodes the server's merged view back into desired, so the caller
	// derives phase from live metadata and status without a second read.
	if err := k.client.Apply(ctx, desired, applyOpts(owned)...); err != nil {
		return nil, err
	}
	return fromApply[appsv1.Deployment](desired)
}

// BuildServingDeployment constructs the apply configuration for the OSRMDeployment's
// serving Deployment, controller-owned by it. Every field in the configuration is
// asserted by the operator — anything not set here is left to other field managers.
// Every pod restores its own copy of the compiled dataset from the built OSRMDataset's
// VolumeSnapshot through a generic ephemeral volume (snapshot-per-pod), and runs
// osrm-routed with the engine version the dataset was BUILT with — never the
// deployment's desired build version — because compiled OSRM data only loads with the
// engine that produced it. Exported so the manifest renderer (hack/render) can
// emit the generated Deployment for static scanning.
//
// It returns an error because the pod spec's affinity is converted by JSON
// round-trip: a conversion failure must reach the caller rather than leave the
// affinity silently out of an otherwise valid payload.
func BuildServingDeployment(dep *osrmv1alpha1.OSRMDeployment,
	ds *osrmv1alpha1.OSRMDataset) (*appsv1ac.DeploymentApplyConfiguration, error) {
	labels := osrmv1alpha1.DeploymentLabels(dep.Name)

	podSpec, err := servingPodSpec(dep, ds, labels)
	if err != nil {
		return nil, err
	}

	replicas := ptr.Deref(dep.Spec.Serving.Replicas, defaultReplicas)

	return appsv1ac.Deployment(GetServingName(dep), dep.Namespace).
		WithLabels(labels).
		WithOwnerReferences(controllerOwnerRef(dep)).
		WithSpec(appsv1ac.DeploymentSpec().
			WithReplicas(replicas).
			// No retained ReplicaSets: `kubectl rollout undo` could resurrect a pod
			// template that references an already-garbage-collected snapshot; operator
			// rollback is a spec edit, which rebuilds desired state instead.
			WithRevisionHistoryLimit(0).
			// Explicit deadline sized to the startup-probe ceiling: the 600s API
			// default would stamp every healthy dataset swap ProgressDeadlineExceeded.
			WithProgressDeadlineSeconds(servingProgressDeadlineSeconds).
			WithSelector(metav1ac.LabelSelector().WithMatchLabels(labels)).
			WithStrategy(appsv1ac.DeploymentStrategy().
				WithType(appsv1.RollingUpdateDeploymentStrategyType).
				// Surge cost is one transient extra restored disk; never trade away
				// availability. Also caps concurrent snapshot restores per rollout —
				// cloud providers rate-limit restores per snapshot per zone.
				WithRollingUpdate(appsv1ac.RollingUpdateDeployment().
					WithMaxSurge(intstr.FromInt32(1)).
					WithMaxUnavailable(intstr.FromInt32(0)))).
			WithTemplate(corev1ac.PodTemplateSpec().
				WithLabels(labels).
				WithSpec(podSpec))), nil
}
