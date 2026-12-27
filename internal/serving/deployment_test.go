package serving

import (
	"encoding/json"
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/utils/ptr"
)

func TestBuildServingDeploymentReplicasAndStrategy(t *testing.T) {
	tests := []struct {
		name     string
		replicas *int32
		want     int32
	}{
		{"nil defaults to one", nil, 1},
		{"explicit value plumbed", ptr.To(int32(3)), 3},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dep := newDeployment()
			dep.Spec.Serving.Replicas = tt.replicas

			obj := buildDeployment(t, dep, newBuiltDataset())

			if obj.Spec.Replicas == nil || *obj.Spec.Replicas != tt.want {
				t.Errorf("replicas = %v, want %d", obj.Spec.Replicas, tt.want)
			}

			// Surge cost is one extra restored disk; never trade away availability.
			ru := obj.Spec.Strategy.RollingUpdate
			if obj.Spec.Strategy.Type != appsv1.RollingUpdateDeploymentStrategyType || ru == nil {
				t.Fatalf("strategy = %+v, want RollingUpdate", obj.Spec.Strategy)
			}
			if ru.MaxSurge == nil || ru.MaxSurge.IntValue() != 1 {
				t.Errorf("maxSurge = %v, want 1", ru.MaxSurge)
			}
			if ru.MaxUnavailable == nil || ru.MaxUnavailable.IntValue() != 0 {
				t.Errorf("maxUnavailable = %v, want 0", ru.MaxUnavailable)
			}
		})
	}
}

// Rollout mechanics for dataset swaps: revisionHistoryLimit 0 removes the
// kubectl-rollout-undo path, which could resurrect a pod template pointing at an
// already-garbage-collected snapshot (operator rollback is a spec edit that rebuilds
// desired state, so retained ReplicaSets serve no purpose). The progress deadline must
// be explicit and follow the startup probe — the 600s API default is below even the
// 15-minute default window, so every healthy swap would be stamped
// ProgressDeadlineExceeded. A non-default startup threshold proves the spec's probes,
// not the defaults, reach the deadline.
func TestBuildServingDeploymentRolloutMechanics(t *testing.T) {
	dep := newDeployment()
	dep.Spec.Serving.Probes.Startup = &osrmv1alpha1.ServingProbeSpec{FailureThreshold: ptr.To[int32](900)}
	obj := buildDeployment(t, dep, newBuiltDataset())

	if obj.Spec.RevisionHistoryLimit == nil || *obj.Spec.RevisionHistoryLimit != 0 {
		t.Errorf("revisionHistoryLimit = %v, want 0", obj.Spec.RevisionHistoryLimit)
	}
	want := servingProgressDeadlineSeconds(dep.Spec.Serving.Probes)
	if obj.Spec.ProgressDeadlineSeconds == nil || *obj.Spec.ProgressDeadlineSeconds != want {
		t.Errorf("progressDeadlineSeconds = %d, want %d", ptr.Deref(obj.Spec.ProgressDeadlineSeconds, -1), want)
	}
}

// The deadline is the longest the startup checks can run plus the 5-minute margin.
// Refused checks are period apart; a check that hangs lasts its timeout, so the longer
// of the two counts. Readiness and liveness never move it. A threshold of 1200 at the
// default period gives back the 2700 s deadline from before the probe fields existed.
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
		{name: "a timeout longer than the default period counts instead",
			probes: osrmv1alpha1.ServingProbesSpec{
				Startup: &osrmv1alpha1.ServingProbeSpec{TimeoutSeconds: ptr.To[int32](5)}},
			want: 2550},
		{name: "period and timeout both set, the timeout longer",
			probes: osrmv1alpha1.ServingProbesSpec{
				Startup: &osrmv1alpha1.ServingProbeSpec{PeriodSeconds: ptr.To[int32](5),
					TimeoutSeconds: ptr.To[int32](10), FailureThreshold: ptr.To[int32](100)}},
			want: 1300},
		{name: "readiness and liveness do not move it",
			probes: osrmv1alpha1.ServingProbesSpec{
				Readiness: &osrmv1alpha1.ServingProbeSpec{PeriodSeconds: ptr.To[int32](300)},
				Liveness:  &osrmv1alpha1.ServingProbeSpec{FailureThreshold: ptr.To[int32](43200)}},
			want: 1200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := servingProgressDeadlineSeconds(tc.probes); got != tc.want {
				t.Errorf("servingProgressDeadlineSeconds = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestBuildServingDeploymentSelectorMatchesPodLabels(t *testing.T) {
	dep := newDeployment()
	obj := buildDeployment(t, dep, newBuiltDataset())

	if obj.Name != GetServingName(dep) || obj.Namespace != dep.Namespace {
		t.Errorf("name/namespace = %s/%s, want %s/%s", obj.Namespace, obj.Name, dep.Namespace, GetServingName(dep))
	}
	podLabels := obj.Spec.Template.Labels
	if len(podLabels) == 0 {
		t.Fatal("pod template must carry labels")
	}
	for k, v := range obj.Spec.Selector.MatchLabels {
		if podLabels[k] != v {
			t.Errorf("selector %s=%s not present on pod template labels %v", k, v, podLabels)
		}
	}
}

// An apply configuration must carry only the fields the operator asserts. The ac
// types guarantee this structurally — every field is optional, so zero-valued
// status/creationTimestamp can never leak into the payload the way they did from a
// fully-populated typed struct.
func TestBuildServingDeploymentPayloadShape(t *testing.T) {
	raw := deploymentPayload(t, newDeployment(), newBuiltDataset())

	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("unmarshaling payload: %v", err)
	}

	if _, ok := payload["status"]; ok {
		t.Error("apply payload must not carry a status key")
	}

	var findKey func(v any, key string) bool
	findKey = func(v any, key string) bool {
		switch val := v.(type) {
		case map[string]any:
			if _, ok := val[key]; ok {
				return true
			}
			for _, nested := range val {
				if findKey(nested, key) {
					return true
				}
			}
		case []any:
			for _, item := range val {
				if findKey(item, key) {
					return true
				}
			}
		}
		return false
	}
	if findKey(payload, "creationTimestamp") {
		t.Error("apply payload must not carry any creationTimestamp key")
	}
}
