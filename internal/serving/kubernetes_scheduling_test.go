package serving

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
)

// servingSchedulingPair is the representative spec.serving scheduling pair the
// scheduling tests pin and clear.
func servingSchedulingPair() (map[string]string, []corev1.Toleration) {
	return map[string]string{"pool": "serve"},
		[]corev1.Toleration{{
			Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "serve",
			Effect: corev1.TaintEffectNoSchedule,
		}}
}

// The spec.serving scheduling pair must ride the SSA payload into the pod
// template when set, and emit nothing at all when unset — an asserted-but-empty
// collection would become an operator-owned field that keeps pods pinned after
// the user clears the pair.
func TestBuildServingDeploymentScheduling(t *testing.T) {
	t.Run("pair set lands on the pod template", func(t *testing.T) {
		dep := newDeployment()
		dep.Spec.Serving.NodeSelector, dep.Spec.Serving.Tolerations = servingSchedulingPair()
		dep.Spec.Serving.Tolerations[0].TolerationSeconds = ptr.To(int64(30))

		pod := buildDeployment(t, dep, newBuiltDataset()).Spec.Template.Spec
		if !reflect.DeepEqual(pod.NodeSelector, dep.Spec.Serving.NodeSelector) {
			t.Errorf("nodeSelector = %v, want %v", pod.NodeSelector, dep.Spec.Serving.NodeSelector)
		}
		if !reflect.DeepEqual(pod.Tolerations, dep.Spec.Serving.Tolerations) {
			t.Errorf("tolerations = %v, want %v", pod.Tolerations, dep.Spec.Serving.Tolerations)
		}
	})

	t.Run("unset pair emits no fields in the payload", func(t *testing.T) {
		raw, err := json.Marshal(BuildServingDeployment(newDeployment(), newBuiltDataset()))
		if err != nil {
			t.Fatalf("marshaling deployment apply configuration: %v", err)
		}
		for _, key := range []string{"nodeSelector", "tolerations"} {
			if bytes.Contains(raw, []byte(`"`+key+`"`)) {
				t.Errorf("payload must not carry %q when the serving pair is unset", key)
			}
		}
	})

	t.Run("nil tolerationSeconds is never asserted", func(t *testing.T) {
		dep := newDeployment()
		// Exists-on-key form. Unset scalar subfields (value, effect) may ride the
		// payload as empty values — pod semantics treat them as their defaults and
		// the tolerations list is atomic under SSA — but an unset tolerationSeconds
		// must stay absent: asserting 0 would mean "evict immediately" instead of
		// "tolerate forever".
		dep.Spec.Serving.Tolerations = []corev1.Toleration{{
			Key: "dedicated", Operator: corev1.TolerationOpExists,
		}}

		raw, err := json.Marshal(BuildServingDeployment(dep, newBuiltDataset()))
		if err != nil {
			t.Fatalf("marshaling deployment apply configuration: %v", err)
		}
		if bytes.Contains(raw, []byte(`"tolerationSeconds"`)) {
			t.Error(`payload must not assert "tolerationSeconds" when it is unset`)
		}
	})
}
