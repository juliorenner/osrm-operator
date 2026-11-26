package serving

import (
	"bytes"
	"testing"
)

// spec.serving.priorityClassName must ride the SSA payload onto the pod template when
// set, and emit no key at all when unset: an asserted empty string would stay
// operator-owned under server-side apply and pin a cleared field on the live object.
func TestBuildServingDeploymentPriorityClassName(t *testing.T) {
	t.Run("set priorityClassName lands on the pod template", func(t *testing.T) {
		dep := newDeployment()
		dep.Spec.Serving.PriorityClassName = testPriorityClass

		got := buildDeployment(t, dep, newBuiltDataset()).Spec.Template.Spec.PriorityClassName
		if got != testPriorityClass {
			t.Errorf("priorityClassName = %q, want %q", got, testPriorityClass)
		}
	})

	t.Run("unset priorityClassName emits no key in the payload", func(t *testing.T) {
		// A whole-payload scan is honest for this key: no other field of the
		// generated Deployment is named priorityClassName.
		raw := deploymentPayload(t, newDeployment(), newBuiltDataset())
		if bytes.Contains(raw, []byte(`"priorityClassName"`)) {
			t.Error(`payload must not carry "priorityClassName" when it is unset`)
		}
	})
}
