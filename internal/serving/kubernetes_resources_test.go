package serving

import (
	"encoding/json"
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"
)

// servingResourcesBlock is the representative spec.serving.resources block the
// resources tests pin and clear: both request leaves set but only the memory
// limit, so an unset leaf (limits.cpu) can be proven absent rather than zeroed.
func servingResourcesBlock() *osrmv1alpha1.ComputeResources {
	return &osrmv1alpha1.ComputeResources{
		Requests: &osrmv1alpha1.ComputeQuantities{
			CPU:    ptr.To(resource.MustParse("500m")),
			Memory: ptr.To(resource.MustParse("1Gi")),
		},
		Limits: &osrmv1alpha1.ComputeQuantities{
			Memory: ptr.To(resource.MustParse("2Gi")),
		},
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

// servingContainerJSON returns the serving container's raw JSON object from the
// marshaled Deployment apply configuration. Absence assertions must be scoped to
// the container: the ephemeral volume's claim template legitimately carries its
// own "resources" key (requests.storage), so a whole-payload scan would lie.
func servingContainerJSON(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var payload struct {
		Spec struct {
			Template struct {
				Spec struct {
					Containers []map[string]any `json:"containers"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("unmarshaling deployment payload: %v", err)
	}
	containers := payload.Spec.Template.Spec.Containers
	if len(containers) != 1 {
		t.Fatalf("containers = %d, want 1", len(containers))
	}
	return containers[0]
}

// spec.serving.resources must ride the SSA payload onto the serving container when
// set — with exactly the set leaves — and emit no "resources" key at all when it
// asserts nothing: an asserted-but-empty field would stay operator-owned under
// server-side apply and keep a cleared block pinned on the live object.
func TestBuildServingDeploymentResources(t *testing.T) {
	t.Run("set leaves land verbatim, unset leaves stay absent", func(t *testing.T) {
		dep := newDeployment()
		dep.Spec.Serving.Resources = servingResourcesBlock()

		got := servingContainerOf(t, buildDeployment(t, dep, newBuiltDataset())).Resources
		assertResourceList(t, "requests", got.Requests, map[corev1.ResourceName]string{
			corev1.ResourceCPU:    "500m",
			corev1.ResourceMemory: "1Gi",
		})
		assertResourceList(t, "limits", got.Limits, map[corev1.ResourceName]string{
			corev1.ResourceMemory: "2Gi",
		})
	})

	t.Run("unset block emits no resources key in the payload", func(t *testing.T) {
		raw, err := json.Marshal(BuildServingDeployment(newDeployment(), newBuiltDataset()))
		if err != nil {
			t.Fatalf("marshaling deployment apply configuration: %v", err)
		}
		if _, ok := servingContainerJSON(t, raw)["resources"]; ok {
			t.Error(`payload must not carry a container "resources" key when the block is unset`)
		}
	})

	t.Run("block with no leaves emits no resources key in the payload", func(t *testing.T) {
		dep := newDeployment()
		dep.Spec.Serving.Resources = &osrmv1alpha1.ComputeResources{}

		raw, err := json.Marshal(BuildServingDeployment(dep, newBuiltDataset()))
		if err != nil {
			t.Fatalf("marshaling deployment apply configuration: %v", err)
		}
		if _, ok := servingContainerJSON(t, raw)["resources"]; ok {
			t.Error(`payload must not carry a container "resources" key when the block asserts nothing`)
		}
	})
}
