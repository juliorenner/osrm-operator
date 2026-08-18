package dataset

import (
	"regexp"
	"strings"
	"testing"
)

func TestGetTargetDatasetName(t *testing.T) {
	dep := newDeployment()

	name := GetTargetDatasetName(dep)
	if again := GetTargetDatasetName(dep); again != name {
		t.Errorf("name not deterministic: %q vs %q", name, again)
	}
	if !strings.HasPrefix(name, dep.Name+"-") {
		t.Errorf("name %q should be prefixed with the deployment name", name)
	}

	other := newDeployment()
	other.Spec.Dataset.BackendVersion = "v6.1.0"
	if GetTargetDatasetName(other) == name {
		t.Error("a different backendVersion must hash to a different dataset name")
	}

	long := newDeployment()
	long.Name = strings.Repeat("very-long-deployment-name-", 3)
	long.Spec.Dataset.Region = "north-america/us/california"
	got := GetTargetDatasetName(long)
	if len(got) > 53 {
		t.Errorf("name %q is %d chars, want <= 53", got, len(got))
	}
	if ok, _ := regexp.MatchString(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`, got); !ok {
		t.Errorf("name %q is not a valid DNS label", got)
	}
}

func TestGetTargetDatasetNameTrimsTrailingHyphen(t *testing.T) {
	// A name whose truncation point lands exactly after a hyphen must not
	// produce "--" in the result.
	dep := newDeployment()
	// maxPrefix is 42 (53 - 10 - 1); build a name whose 42nd char is a hyphen.
	dep.Name = strings.Repeat("a", 41) + "-suffix"
	got := GetTargetDatasetName(dep)
	if strings.Contains(got, "--") {
		t.Errorf("name %q must not contain a double hyphen", got)
	}
	if len(got) > 53 {
		t.Errorf("name %q is %d chars, want <= 53", got, len(got))
	}
}
