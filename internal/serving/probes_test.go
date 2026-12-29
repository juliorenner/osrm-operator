package serving

import (
	"fmt"
	"os"
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"
)

// Each probe keeps its own default for every field the spec leaves unset, so setting
// one field never moves the other two. Readiness and liveness default to the values
// they had before the fields existed; startup keeps its period and answer timeout,
// with a 15-minute window.
func TestProbeTiming(t *testing.T) {
	for _, tc := range []struct {
		name                                 string
		probes                               osrmv1alpha1.ServingProbesSpec
		wantStartup, wantReadiness, wantLive probeTiming
	}{
		{
			name:          "nothing set keeps every default",
			wantStartup:   probeTiming{periodSeconds: 2, timeoutSeconds: 1, failureThreshold: 450},
			wantReadiness: probeTiming{periodSeconds: 10, timeoutSeconds: 2, failureThreshold: 3},
			wantLive:      probeTiming{periodSeconds: 10, timeoutSeconds: 5, failureThreshold: 30},
		},
		{
			name: "empty probe objects keep every default",
			probes: osrmv1alpha1.ServingProbesSpec{Startup: &osrmv1alpha1.ServingProbeSpec{},
				Readiness: &osrmv1alpha1.ServingProbeSpec{}, Liveness: &osrmv1alpha1.ServingProbeSpec{}},
			wantStartup:   probeTiming{periodSeconds: 2, timeoutSeconds: 1, failureThreshold: 450},
			wantReadiness: probeTiming{periodSeconds: 10, timeoutSeconds: 2, failureThreshold: 3},
			wantLive:      probeTiming{periodSeconds: 10, timeoutSeconds: 5, failureThreshold: 30},
		},
		{
			name: "one field per probe keeps the other two defaults",
			probes: osrmv1alpha1.ServingProbesSpec{
				Startup:   &osrmv1alpha1.ServingProbeSpec{FailureThreshold: ptr.To[int32](1200)},
				Readiness: &osrmv1alpha1.ServingProbeSpec{PeriodSeconds: ptr.To[int32](5)},
				Liveness:  &osrmv1alpha1.ServingProbeSpec{TimeoutSeconds: ptr.To[int32](10)},
			},
			wantStartup:   probeTiming{periodSeconds: 2, timeoutSeconds: 1, failureThreshold: 1200},
			wantReadiness: probeTiming{periodSeconds: 5, timeoutSeconds: 2, failureThreshold: 3},
			wantLive:      probeTiming{periodSeconds: 10, timeoutSeconds: 10, failureThreshold: 30},
		},
		{
			name: "every field set",
			probes: osrmv1alpha1.ServingProbesSpec{
				Startup: &osrmv1alpha1.ServingProbeSpec{PeriodSeconds: ptr.To[int32](5),
					TimeoutSeconds: ptr.To[int32](3), FailureThreshold: ptr.To[int32](720)},
			},
			wantStartup:   probeTiming{periodSeconds: 5, timeoutSeconds: 3, failureThreshold: 720},
			wantReadiness: probeTiming{periodSeconds: 10, timeoutSeconds: 2, failureThreshold: 3},
			wantLive:      probeTiming{periodSeconds: 10, timeoutSeconds: 5, failureThreshold: 30},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := startupProbeTiming(tc.probes); got != tc.wantStartup {
				t.Errorf("startup = %+v, want %+v", got, tc.wantStartup)
			}
			if got := readinessProbeTiming(tc.probes); got != tc.wantReadiness {
				t.Errorf("readiness = %+v, want %+v", got, tc.wantReadiness)
			}
			if got := livenessProbeTiming(tc.probes); got != tc.wantLive {
				t.Errorf("liveness = %+v, want %+v", got, tc.wantLive)
			}
		})
	}
}

// The admission rule that bounds the startup checks repeats the startup defaults,
// because a CEL rule cannot read them. The generated rule must equal, whole, the one
// built from the defaults the operator applies, so a change to either side alone
// fails here.
func TestStartupWindowRuleRepeatsTheDefaults(t *testing.T) {
	d := defaultStartupProbeTiming
	want := fmt.Sprintf("[has(self.periodSeconds) ? self.periodSeconds : %d, "+
		"has(self.timeoutSeconds) ? self.timeoutSeconds : %d].max() * "+
		"(has(self.failureThreshold) ? self.failureThreshold : %d) <= 86400",
		d.periodSeconds, d.timeoutSeconds, d.failureThreshold)

	if got := startupRuleOfGeneratedCRD(t); got != want {
		t.Errorf("startup rule in the CRD =\n  %s\nwant\n  %s", got, want)
	}
}

// startupRuleOfGeneratedCRD returns the one validation rule on
// spec.serving.probes.startup in the generated OSRMDeployment CRD.
func startupRuleOfGeneratedCRD(t *testing.T) string {
	t.Helper()
	startup := servingSchemaOfGeneratedCRD(t, "probes", "startup")
	if len(startup.Validations) != 1 {
		t.Fatalf("spec.serving.probes.startup has %d rules, want 1", len(startup.Validations))
	}
	return startup.Validations[0].Rule
}

// servingSchemaOfGeneratedCRD returns the schema at spec.serving.<path> in the
// generated OSRMDeployment CRD.
func servingSchemaOfGeneratedCRD(t *testing.T, path ...string) schemaNode {
	t.Helper()
	raw, err := os.ReadFile("../../config/crd/bases/osrm.juliorenner_osrmdeployments.yaml")
	if err != nil {
		t.Fatalf("reading the generated CRD: %v", err)
	}
	var crd struct {
		Spec struct {
			Versions []struct {
				Schema struct {
					OpenAPIV3Schema schemaNode `json:"openAPIV3Schema"`
				} `json:"schema"`
			} `json:"versions"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatalf("parsing the generated CRD: %v", err)
	}
	if len(crd.Spec.Versions) != 1 {
		t.Fatalf("CRD has %d versions, want 1", len(crd.Spec.Versions))
	}
	node := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["serving"]
	for _, field := range path {
		node = node.Properties[field]
	}
	return node
}

// schemaNode is the part of an OpenAPI schema the rule lookup walks.
type schemaNode struct {
	Properties  map[string]schemaNode `json:"properties"`
	Items       *schemaNode           `json:"items"`
	Validations []struct {
		Rule string `json:"rule"`
	} `json:"x-kubernetes-validations"`
}
