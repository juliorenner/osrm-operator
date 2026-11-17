package serving

import (
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// enableAutoscaling sets the autoscaling block plus the CPU request that admission
// requires beside it, so every fixture is a shape a real cluster would accept.
func enableAutoscaling(dep *osrmv1alpha1.OSRMDeployment, minReplicas, maxReplicas int32) {
	dep.Spec.Serving.Autoscaling = &osrmv1alpha1.AutoscalingSpec{
		MinReplicas: minReplicas,
		MaxReplicas: maxReplicas,
	}
	dep.Spec.Serving.Resources = &osrmv1alpha1.ComputeResources{
		Requests: &osrmv1alpha1.ComputeQuantities{CPU: ptr.To(resource.MustParse("2"))},
	}
}

// buildAutoscaler renders the HorizontalPodAutoscaler apply configuration as a typed
// object so assertions navigate plain fields, mirroring buildDeployment.
func buildAutoscaler(t *testing.T, dep *osrmv1alpha1.OSRMDeployment) *autoscalingv2.HorizontalPodAutoscaler {
	t.Helper()
	obj, err := fromApply[autoscalingv2.HorizontalPodAutoscaler](BuildServingAutoscaler(dep))
	if err != nil {
		t.Fatalf("converting autoscaler apply configuration: %v", err)
	}
	return obj
}

// cpuMetric returns the autoscaler's single Resource metric, failing the test when the
// payload does not carry exactly one.
func cpuMetric(t *testing.T, hpa *autoscalingv2.HorizontalPodAutoscaler) autoscalingv2.MetricSpec {
	t.Helper()
	if len(hpa.Spec.Metrics) != 1 {
		t.Fatalf("metrics = %d, want exactly 1", len(hpa.Spec.Metrics))
	}
	return hpa.Spec.Metrics[0]
}

// P3 (payload half): the autoscaler drives the OSRMDeployment through its scale
// subresource, never the serving Deployment — which shares the same name, so a
// name-only assertion would pass under either target.
func TestBuildServingAutoscalerTargetsTheCustomResource(t *testing.T) {
	dep := newDeployment()
	enableAutoscaling(dep, 2, 10)

	ref := buildAutoscaler(t, dep).Spec.ScaleTargetRef

	if ref.APIVersion != osrmv1alpha1.GroupVersion.String() {
		t.Errorf("scaleTargetRef.apiVersion = %q, want %q",
			ref.APIVersion, osrmv1alpha1.GroupVersion.String())
	}
	if ref.Kind != ownerKind {
		t.Errorf("scaleTargetRef.kind = %q, want %q — targeting the serving "+
			"Deployment would contend with the operator's own apply", ref.Kind, ownerKind)
	}
	if ref.Name != dep.Name {
		t.Errorf("scaleTargetRef.name = %q, want %q", ref.Name, dep.Name)
	}
}

// The bounds and the metric come from the spec: one Resource metric on CPU, as a
// utilisation percentage of the container's request.
func TestBuildServingAutoscalerBoundsAndCPUMetric(t *testing.T) {
	dep := newDeployment()
	enableAutoscaling(dep, 2, 10)
	dep.Spec.Serving.Autoscaling.TargetCPUUtilizationPercentage = ptr.To(int32(75))

	hpa := buildAutoscaler(t, dep)

	if got := ptr.Deref(hpa.Spec.MinReplicas, 0); got != 2 {
		t.Errorf("minReplicas = %d, want 2", got)
	}
	if hpa.Spec.MaxReplicas != 10 {
		t.Errorf("maxReplicas = %d, want 10", hpa.Spec.MaxReplicas)
	}

	metric := cpuMetric(t, hpa)
	if metric.Type != autoscalingv2.ResourceMetricSourceType {
		t.Errorf("metric type = %q, want Resource", metric.Type)
	}
	if metric.Resource == nil {
		t.Fatal("metric carries no resource source")
	}
	if metric.Resource.Name != corev1.ResourceCPU {
		t.Errorf("metric resource = %q, want cpu — memory is a step function of the dataset, not of load",
			metric.Resource.Name)
	}
	if metric.Resource.Target.Type != autoscalingv2.UtilizationMetricType {
		t.Errorf("target type = %q, want Utilization", metric.Resource.Target.Type)
	}
	if got := ptr.Deref(metric.Resource.Target.AverageUtilization, 0); got != 75 {
		t.Errorf("averageUtilization = %d, want 75", got)
	}
}

// The CRD defaults the CPU target to 60, but a pure builder cannot rely on
// API-server defaulting, so an unset target still has to render one.
func TestBuildServingAutoscalerDefaultsTheCPUTarget(t *testing.T) {
	dep := newDeployment()
	enableAutoscaling(dep, 2, 10)

	metric := cpuMetric(t, buildAutoscaler(t, dep))

	if got := ptr.Deref(metric.Resource.Target.AverageUtilization, 0); got != 60 {
		t.Errorf("averageUtilization = %d, want the default 60", got)
	}
}

// Q7: the behavior block is the operator's own and not user-settable, so its numbers
// are pinned here rather than derived from anything in the spec. One pod per 600s in
// both directions; the 1800s scale-down window is what keeps the count from flipping.
func TestBuildServingAutoscalerBehavior(t *testing.T) {
	dep := newDeployment()
	enableAutoscaling(dep, 2, 10)

	behavior := buildAutoscaler(t, dep).Spec.Behavior
	if behavior == nil {
		t.Fatal("autoscaler carries no behavior: Kubernetes' own defaults double the pod count")
	}

	for _, tc := range []struct {
		direction     string
		rules         *autoscalingv2.HPAScalingRules
		wantWindow    int32
		wantPods      int32
		wantPeriodSec int32
	}{
		{"scaleUp", behavior.ScaleUp, 120, 1, 600},
		{"scaleDown", behavior.ScaleDown, 1800, 1, 600},
	} {
		t.Run(tc.direction, func(t *testing.T) {
			if tc.rules == nil {
				t.Fatalf("%s carries no rules", tc.direction)
			}
			if got := ptr.Deref(tc.rules.StabilizationWindowSeconds, -1); got != tc.wantWindow {
				t.Errorf("%s.stabilizationWindowSeconds = %d, want %d", tc.direction, got, tc.wantWindow)
			}
			if len(tc.rules.Policies) != 1 {
				t.Fatalf("%s policies = %d, want exactly 1", tc.direction, len(tc.rules.Policies))
			}
			policy := tc.rules.Policies[0]
			if policy.Type != autoscalingv2.PodsScalingPolicy {
				t.Errorf("%s policy type = %q, want Pods — a Percent policy scales by a "+
					"multiple of the current count", tc.direction, policy.Type)
			}
			if policy.Value != tc.wantPods {
				t.Errorf("%s policy value = %d, want %d", tc.direction, policy.Value, tc.wantPods)
			}
			if policy.PeriodSeconds != tc.wantPeriodSec {
				t.Errorf("%s policy periodSeconds = %d, want %d", tc.direction, policy.PeriodSeconds, tc.wantPeriodSec)
			}
		})
	}
}

// The autoscaler is owned like every other serving resource: the OSRMDeployment's
// name, its labels, and the controller owner reference garbage collection and the
// ownership guard both key on.
func TestBuildServingAutoscalerIdentity(t *testing.T) {
	dep := newDeployment()
	enableAutoscaling(dep, 2, 10)

	hpa := buildAutoscaler(t, dep)

	if hpa.Name != GetAutoscalerName(dep) || hpa.Namespace != dep.Namespace {
		t.Errorf("autoscaler = %s/%s, want %s/%s",
			hpa.Namespace, hpa.Name, dep.Namespace, GetAutoscalerName(dep))
	}
	if !metav1.IsControlledBy(hpa, dep) {
		t.Error("autoscaler should be controller-owned by the OSRMDeployment")
	}
	for key, want := range osrmv1alpha1.DeploymentLabels(dep.Name) {
		if got := hpa.Labels[key]; got != want {
			t.Errorf("label %q = %q, want %q", key, got, want)
		}
	}
}

// GetAutoscalerName is the one source of the generated name, the way GetServingName
// and GetServiceName are: the conflict guard, the delete, and the tests must all
// name the same object.
func TestGetAutoscalerName(t *testing.T) {
	dep := newDeployment()
	if got := GetAutoscalerName(dep); got != dep.Name {
		t.Errorf("GetAutoscalerName = %q, want %q", got, dep.Name)
	}
}
