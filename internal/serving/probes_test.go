package serving

import (
	"fmt"
	"math"
	"os"
	"strings"
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"k8s.io/utils/ptr"
)

// Each probe keeps its own default for every field the spec leaves unset, so setting
// one field never moves the other two. Readiness and liveness default to the values
// they had before the fields existed; startup keeps its period and answer timeout,
// with a 15-minute window.
func TestProbeTimings(t *testing.T) {
	for _, tc := range []struct {
		name                                 string
		probes                               osrmv1alpha1.ServingProbesSpec
		wantStartup, wantReadiness, wantLive probeTimings
	}{
		{
			name:          "nothing set keeps every default",
			wantStartup:   probeTimings{periodSeconds: 2, timeoutSeconds: 1, failureThreshold: 450},
			wantReadiness: probeTimings{periodSeconds: 10, timeoutSeconds: 2, failureThreshold: 3},
			wantLive:      probeTimings{periodSeconds: 10, timeoutSeconds: 5, failureThreshold: 30},
		},
		{
			name: "empty probe objects keep every default",
			probes: osrmv1alpha1.ServingProbesSpec{Startup: &osrmv1alpha1.ServingProbeSpec{},
				Readiness: &osrmv1alpha1.ServingProbeSpec{}, Liveness: &osrmv1alpha1.ServingProbeSpec{}},
			wantStartup:   probeTimings{periodSeconds: 2, timeoutSeconds: 1, failureThreshold: 450},
			wantReadiness: probeTimings{periodSeconds: 10, timeoutSeconds: 2, failureThreshold: 3},
			wantLive:      probeTimings{periodSeconds: 10, timeoutSeconds: 5, failureThreshold: 30},
		},
		{
			name: "one field per probe keeps the other two defaults",
			probes: osrmv1alpha1.ServingProbesSpec{
				Startup:   &osrmv1alpha1.ServingProbeSpec{FailureThreshold: ptr.To[int32](1200)},
				Readiness: &osrmv1alpha1.ServingProbeSpec{PeriodSeconds: ptr.To[int32](5)},
				Liveness:  &osrmv1alpha1.ServingProbeSpec{TimeoutSeconds: ptr.To[int32](10)},
			},
			wantStartup:   probeTimings{periodSeconds: 2, timeoutSeconds: 1, failureThreshold: 1200},
			wantReadiness: probeTimings{periodSeconds: 5, timeoutSeconds: 2, failureThreshold: 3},
			wantLive:      probeTimings{periodSeconds: 10, timeoutSeconds: 10, failureThreshold: 30},
		},
		{
			name: "every field set",
			probes: osrmv1alpha1.ServingProbesSpec{
				Startup: &osrmv1alpha1.ServingProbeSpec{PeriodSeconds: ptr.To[int32](5),
					TimeoutSeconds: ptr.To[int32](3), FailureThreshold: ptr.To[int32](720)},
			},
			wantStartup:   probeTimings{periodSeconds: 5, timeoutSeconds: 3, failureThreshold: 720},
			wantReadiness: probeTimings{periodSeconds: 10, timeoutSeconds: 2, failureThreshold: 3},
			wantLive:      probeTimings{periodSeconds: 10, timeoutSeconds: 5, failureThreshold: 30},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := startupProbeTimings(tc.probes); got != tc.wantStartup {
				t.Errorf("startup = %+v, want %+v", got, tc.wantStartup)
			}
			if got := readinessProbeTimings(tc.probes); got != tc.wantReadiness {
				t.Errorf("readiness = %+v, want %+v", got, tc.wantReadiness)
			}
			if got := livenessProbeTimings(tc.probes); got != tc.wantLive {
				t.Errorf("liveness = %+v, want %+v", got, tc.wantLive)
			}
		})
	}
}

// The deadline is the startup window plus the 5-minute margin, and moves with either
// startup field. Readiness and liveness never move it. A threshold of 1200 at the
// default period is the window before the fields existed: it gives back the old
// 2700 s deadline. Values past admission's bounds are capped, not overflowed.
func TestServingProgressDeadlineSeconds(t *testing.T) {
	for _, tc := range []struct {
		name   string
		probes osrmv1alpha1.ServingProbesSpec
		want   int32
	}{
		{name: "default 15-minute window", want: 1200},
		{name: "the window before the fields existed",
			probes: osrmv1alpha1.ServingProbesSpec{
				Startup: &osrmv1alpha1.ServingProbeSpec{FailureThreshold: ptr.To[int32](1200)}},
			want: 2700},
		{name: "a longer period moves it",
			probes: osrmv1alpha1.ServingProbesSpec{
				Startup: &osrmv1alpha1.ServingProbeSpec{PeriodSeconds: ptr.To[int32](4)}},
			want: 2100},
		{name: "the 24-hour admission maximum",
			probes: osrmv1alpha1.ServingProbesSpec{
				Startup: &osrmv1alpha1.ServingProbeSpec{FailureThreshold: ptr.To[int32](43200)}},
			want: 86700},
		{name: "an answer timeout longer than the period counts instead",
			probes: osrmv1alpha1.ServingProbesSpec{
				Startup: &osrmv1alpha1.ServingProbeSpec{TimeoutSeconds: ptr.To[int32](5)}},
			want: 2550},
		{name: "readiness and liveness do not move it",
			probes: osrmv1alpha1.ServingProbesSpec{
				Readiness: &osrmv1alpha1.ServingProbeSpec{PeriodSeconds: ptr.To[int32](300)},
				Liveness:  &osrmv1alpha1.ServingProbeSpec{FailureThreshold: ptr.To[int32](43200)}},
			want: 1200},
		{name: "a product past int32 is capped",
			probes: osrmv1alpha1.ServingProbesSpec{
				Startup: &osrmv1alpha1.ServingProbeSpec{PeriodSeconds: ptr.To[int32](math.MaxInt32),
					FailureThreshold: ptr.To[int32](math.MaxInt32)}},
			want: math.MaxInt32},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := servingProgressDeadlineSeconds(tc.probes); got != tc.want {
				t.Errorf("servingProgressDeadlineSeconds = %d, want %d", got, tc.want)
			}
		})
	}
}

// The resolved values reach the objects the cluster sees: each probe in the pod
// template and the Deployment's progress deadline.
func TestBuildServingDeploymentCarriesTheProbeSettings(t *testing.T) {
	dep := newDeployment()
	dep.Spec.Serving.Probes = osrmv1alpha1.ServingProbesSpec{
		Startup:   &osrmv1alpha1.ServingProbeSpec{FailureThreshold: ptr.To[int32](900)},
		Readiness: &osrmv1alpha1.ServingProbeSpec{TimeoutSeconds: ptr.To[int32](4)},
		Liveness:  &osrmv1alpha1.ServingProbeSpec{PeriodSeconds: ptr.To[int32](20)},
	}
	obj := buildDeployment(t, dep, newBuiltDataset())
	c := servingContainerOf(t, obj)

	for _, tc := range []struct {
		name                       string
		period, timeout, threshold int32
		gotPeriod, gotTimeout, got int32
	}{
		{"startup", 2, 1, 900, c.StartupProbe.PeriodSeconds, c.StartupProbe.TimeoutSeconds,
			c.StartupProbe.FailureThreshold},
		{"readiness", 10, 4, 3, c.ReadinessProbe.PeriodSeconds, c.ReadinessProbe.TimeoutSeconds,
			c.ReadinessProbe.FailureThreshold},
		{"liveness", 20, 5, 30, c.LivenessProbe.PeriodSeconds, c.LivenessProbe.TimeoutSeconds,
			c.LivenessProbe.FailureThreshold},
	} {
		if tc.gotPeriod != tc.period || tc.gotTimeout != tc.timeout || tc.got != tc.threshold {
			t.Errorf("%s probe = period %d, timeout %d, threshold %d; want %d, %d, %d", tc.name,
				tc.gotPeriod, tc.gotTimeout, tc.got, tc.period, tc.timeout, tc.threshold)
		}
	}
	if obj.Spec.ProgressDeadlineSeconds == nil || *obj.Spec.ProgressDeadlineSeconds != 2100 {
		t.Errorf("progressDeadlineSeconds = %v, want 2100", obj.Spec.ProgressDeadlineSeconds)
	}
}

// The admission rule that bounds the startup window repeats the startup defaults,
// because a CEL rule cannot read them. This pins the generated rule to the defaults
// the operator applies, so changing one side alone fails here.
func TestStartupWindowRuleRepeatsTheDefaults(t *testing.T) {
	crd, err := os.ReadFile("../../config/crd/bases/osrm.juliorenner_osrmdeployments.yaml")
	if err != nil {
		t.Fatalf("reading the generated CRD: %v", err)
	}
	rule := strings.Join(strings.Fields(string(crd)), " ")
	d := defaultStartupProbeTimings
	for _, want := range []string{
		fmt.Sprintf("self.startup.periodSeconds : %d)", d.periodSeconds),
		fmt.Sprintf("self.startup.timeoutSeconds : %d)", d.timeoutSeconds),
		fmt.Sprintf("self.startup.failureThreshold : %d)", d.failureThreshold),
	} {
		if !strings.Contains(rule, want) {
			t.Errorf("startup window rule does not default with %q", want)
		}
	}
}
