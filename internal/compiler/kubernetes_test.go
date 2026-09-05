package compiler

import (
	"reflect"
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"
)

// The dataset's scheduling pair must reach the compile Job's pod spec — that is
// what actually places the build on the intended node pool — and a dataset
// without the pair must leave both fields absent (nil, not empty collections).
func TestBuildCompileJobScheduling(t *testing.T) {
	tests := []struct {
		name         string
		nodeSelector map[string]string
		tolerations  []corev1.Toleration
	}{
		{
			"pair set on the dataset lands on the pod spec",
			map[string]string{"pool": "build"},
			[]corev1.Toleration{{
				Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "build",
				Effect: corev1.TaintEffectNoSchedule, TolerationSeconds: ptr.To(int64(30)),
			}},
		},
		{"no pair leaves both fields nil", nil, nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ds := newOSRMDataset()
			ds.Spec.NodeSelector = tt.nodeSelector
			ds.Spec.Tolerations = tt.tolerations

			job, err := BuildCompileJob(ds, testScheme(t))
			if err != nil {
				t.Fatalf("BuildCompileJob: %v", err)
			}

			pod := job.Spec.Template.Spec
			if !reflect.DeepEqual(pod.NodeSelector, tt.nodeSelector) {
				t.Errorf("nodeSelector = %v, want %v", pod.NodeSelector, tt.nodeSelector)
			}
			if !reflect.DeepEqual(pod.Tolerations, tt.tolerations) {
				t.Errorf("tolerations = %v, want %v", pod.Tolerations, tt.tolerations)
			}
		})
	}
}

// assertResourceList checks that a container ResourceList carries exactly the
// wanted name->quantity entries — an unset leaf must be absent from the map,
// not present as a zero quantity that would cap the container at nothing.
func assertResourceList(t *testing.T, field string, got corev1.ResourceList,
	want map[corev1.ResourceName]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s = %v, want exactly %v", field, got, want)
		return
	}
	for name, wantValue := range want {
		quantity, ok := got[name]
		if !ok || quantity.Cmp(resource.MustParse(wantValue)) != 0 {
			t.Errorf("%s[%s] = %s, want %s", field, name, quantity.String(), wantValue)
		}
	}
}

func compileContainerOf(t *testing.T, ds *osrmv1alpha1.OSRMDataset) *corev1.Container {
	t.Helper()
	job, err := BuildCompileJob(ds, testScheme(t))
	if err != nil {
		t.Fatalf("BuildCompileJob: %v", err)
	}
	containers := job.Spec.Template.Spec.Containers
	if len(containers) != 1 {
		t.Fatalf("containers = %d, want 1", len(containers))
	}
	return &containers[0]
}

func downloadContainerOf(t *testing.T, ds *osrmv1alpha1.OSRMDataset) *corev1.Container {
	t.Helper()
	job, err := BuildCompileJob(ds, testScheme(t))
	if err != nil {
		t.Fatalf("BuildCompileJob: %v", err)
	}
	initContainers := job.Spec.Template.Spec.InitContainers
	if len(initContainers) != 1 {
		t.Fatalf("initContainers = %d, want 1", len(initContainers))
	}
	return &initContainers[0]
}

// datasetResourcesBlock is the representative dataset resources block the compile
// tests pin: both request leaves set but only the memory limit, so an unset leaf
// (limits.cpu) can be proven absent rather than zeroed.
func datasetResourcesBlock() *osrmv1alpha1.ComputeResources {
	return &osrmv1alpha1.ComputeResources{
		Requests: &osrmv1alpha1.ComputeQuantities{
			CPU:    ptr.To(resource.MustParse("2")),
			Memory: ptr.To(resource.MustParse("4Gi")),
		},
		Limits: &osrmv1alpha1.ComputeQuantities{
			Memory: ptr.To(resource.MustParse("8Gi")),
		},
	}
}

// The dataset's resources block must land on the compile container — that is what
// actually sizes the build — carrying exactly the set leaves, and a dataset without
// the block must leave the container unbounded (no requests, no limits).
func TestBuildCompileJobCompileContainerResources(t *testing.T) {
	t.Run("set leaves land verbatim, unset leaves stay absent", func(t *testing.T) {
		ds := newOSRMDataset()
		ds.Spec.Resources = datasetResourcesBlock()

		got := compileContainerOf(t, ds).Resources
		assertResourceList(t, "requests", got.Requests, map[corev1.ResourceName]string{
			corev1.ResourceCPU:    "2",
			corev1.ResourceMemory: "4Gi",
		})
		assertResourceList(t, "limits", got.Limits, map[corev1.ResourceName]string{
			corev1.ResourceMemory: "8Gi",
		})
	})

	t.Run("unset block leaves the compile container unbounded", func(t *testing.T) {
		got := compileContainerOf(t, newOSRMDataset()).Resources
		if len(got.Requests) != 0 || len(got.Limits) != 0 {
			t.Errorf("resources = %+v, want no requests or limits", got)
		}
	})
}

// ruleIndex returns the index of the first pod-failure-policy rule matched by
// the predicate, or -1.
func ruleIndex(rules []batchv1.PodFailurePolicyRule,
	match func(batchv1.PodFailurePolicyRule) bool) int {
	for i, rule := range rules {
		if match(rule) {
			return i
		}
	}
	return -1
}

// isCompileOOMRule reports whether a rule is the fail-fast FailJob rule on the
// compile container's OOM exit code (137).
func isCompileOOMRule(rule batchv1.PodFailurePolicyRule) bool {
	return rule.Action == batchv1.PodFailurePolicyActionFailJob &&
		rule.OnExitCodes != nil &&
		rule.OnExitCodes.ContainerName != nil &&
		*rule.OnExitCodes.ContainerName == compileContainerName &&
		len(rule.OnExitCodes.Values) == 1 &&
		rule.OnExitCodes.Values[0] == oomKilledExitCode
}

// The OOM fail-fast rule is conditional on the spec's own memory limit: only an
// OOM kill against the user's limit is permanent, and evicted pods (which also
// exit 137) must keep being ignored by the DisruptionTarget rule listed first.
func TestBuildCompileJobOOMFailFastRule(t *testing.T) {
	t.Run("memory limit set emits the 137 rule after the eviction Ignore rule", func(t *testing.T) {
		ds := newOSRMDataset()
		ds.Spec.Resources = datasetResourcesBlock() // sets limits.memory

		job, err := BuildCompileJob(ds, testScheme(t))
		if err != nil {
			t.Fatalf("BuildCompileJob: %v", err)
		}

		rules := job.Spec.PodFailurePolicy.Rules
		oomIdx := ruleIndex(rules, isCompileOOMRule)
		if oomIdx == -1 {
			t.Fatalf("rules = %+v, want a FailJob rule on compile exit code %d", rules, oomKilledExitCode)
		}
		ignoreIdx := ruleIndex(rules, func(rule batchv1.PodFailurePolicyRule) bool {
			return rule.Action == batchv1.PodFailurePolicyActionIgnore
		})
		if ignoreIdx == -1 || ignoreIdx > oomIdx {
			t.Errorf("Ignore rule at %d, OOM rule at %d: eviction (also exit 137) must match first", ignoreIdx, oomIdx)
		}
	})

	noRuleCases := []struct {
		name      string
		resources *osrmv1alpha1.ComputeResources
	}{
		{"no resources block", nil},
		{"limits without memory", &osrmv1alpha1.ComputeResources{
			Limits: &osrmv1alpha1.ComputeQuantities{CPU: ptr.To(resource.MustParse("2"))},
		}},
	}
	for _, tt := range noRuleCases {
		t.Run(tt.name+" emits no 137 rule", func(t *testing.T) {
			ds := newOSRMDataset()
			ds.Spec.Resources = tt.resources

			job, err := BuildCompileJob(ds, testScheme(t))
			if err != nil {
				t.Fatalf("BuildCompileJob: %v", err)
			}
			if idx := ruleIndex(job.Spec.PodFailurePolicy.Rules, isCompileOOMRule); idx != -1 {
				t.Errorf("found a compile 137 FailJob rule at %d; without a user memory limit an OOM is environmental and must keep retrying", idx)
			}
		})
	}
}

// The download initContainer always carries the fixed constants — never the
// dataset's user-set values: curl's footprint is workload-independent, so a
// multi-GB compile envelope on the downloader would be wrong.
func TestBuildCompileJobDownloadContainerResources(t *testing.T) {
	tests := []struct {
		name      string
		resources *osrmv1alpha1.ComputeResources
	}{
		{"without user resources", nil},
		{"with user resources set", datasetResourcesBlock()},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ds := newOSRMDataset()
			ds.Spec.Resources = tt.resources

			got := downloadContainerOf(t, ds).Resources
			assertResourceList(t, "requests", got.Requests, map[corev1.ResourceName]string{
				corev1.ResourceCPU:    "50m",
				corev1.ResourceMemory: "64Mi",
			})
			assertResourceList(t, "limits", got.Limits, map[corev1.ResourceName]string{
				corev1.ResourceCPU:    "200m",
				corev1.ResourceMemory: "256Mi",
			})
		})
	}
}
