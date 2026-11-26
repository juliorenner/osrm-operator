package serving

import (
	"encoding/json"
	"testing"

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
// be explicit and clear the startup-probe ceiling — the 600s API default is far below
// the ~30-minute startup window, so every healthy swap would be stamped
// ProgressDeadlineExceeded.
func TestBuildServingDeploymentRolloutMechanics(t *testing.T) {
	obj := buildDeployment(t, newDeployment(), newBuiltDataset())

	if obj.Spec.RevisionHistoryLimit == nil || *obj.Spec.RevisionHistoryLimit != 0 {
		t.Errorf("revisionHistoryLimit = %v, want 0", obj.Spec.RevisionHistoryLimit)
	}

	// Ceiling spelled with the same literals the probe test pins (10s * 180), so a
	// probe change that silently outgrows the deadline fails here.
	const startupCeilingSeconds = int32(10 * 180)
	if servingProgressDeadlineSeconds < startupCeilingSeconds {
		t.Errorf("servingProgressDeadlineSeconds = %d, want >= startup-probe ceiling %d",
			servingProgressDeadlineSeconds, startupCeilingSeconds)
	}
	if obj.Spec.ProgressDeadlineSeconds == nil {
		t.Fatal("progressDeadlineSeconds must be set explicitly (the 600s default is below the startup window)")
	}
	if *obj.Spec.ProgressDeadlineSeconds != servingProgressDeadlineSeconds {
		t.Errorf("progressDeadlineSeconds = %d, want %d",
			*obj.Spec.ProgressDeadlineSeconds, servingProgressDeadlineSeconds)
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
