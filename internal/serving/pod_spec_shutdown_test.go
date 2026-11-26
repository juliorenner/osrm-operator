package serving

import "testing"

// A serving pod must outlive its endpoint removal: the preStop sleep keeps the
// container up while proxies stop routing to it, and the grace period must leave
// room for the sleep plus osrm-routed's own exit, or the kubelet would SIGKILL
// the pod in the middle of the sleep and defeat it.
func TestBuildServingDeploymentGracefulShutdown(t *testing.T) {
	deploy := buildDeployment(t, newDeployment(), newBuiltDataset())
	c := servingContainerOf(t, deploy)

	if c.Lifecycle == nil || c.Lifecycle.PreStop == nil || c.Lifecycle.PreStop.Sleep == nil {
		t.Fatalf("lifecycle = %+v, want a preStop sleep", c.Lifecycle)
	}
	if got := c.Lifecycle.PreStop.Sleep.Seconds; got != 10 {
		t.Errorf("preStop sleep = %ds, want 10", got)
	}

	grace := deploy.Spec.Template.Spec.TerminationGracePeriodSeconds
	if grace == nil {
		t.Fatal("terminationGracePeriodSeconds not set")
	}
	if *grace != 30 {
		t.Errorf("terminationGracePeriodSeconds = %d, want 30", *grace)
	}
	if *grace <= c.Lifecycle.PreStop.Sleep.Seconds {
		t.Errorf("grace period %ds must exceed the preStop sleep %ds", *grace, c.Lifecycle.PreStop.Sleep.Seconds)
	}
}
