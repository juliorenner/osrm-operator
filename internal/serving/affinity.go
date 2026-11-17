package serving

import (
	"encoding/json"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	metav1ac "k8s.io/client-go/applyconfigurations/meta/v1"
)

// servingAffinity decides the affinity the serving pods run with: the blocks the user
// declared, plus the operator's default anti-affinity when they declared no
// podAntiAffinity section of their own. The decision is per section — declaring
// nodeAffinity alone does not cost the default — and a declared section is used
// exactly as given, including a hard requiredDuringScheduling rule, which the
// operator never weakens or merges into a preferred one.
//
// A declared-but-empty section (`podAntiAffinity: {}`) counts as declared: declaring
// it empty is how a user says they want no spreading, so the default stays out.
func servingAffinity(declared *corev1.Affinity,
	labels map[string]string) (*corev1ac.AffinityApplyConfiguration, error) {
	if declared == nil {
		return corev1ac.Affinity().WithPodAntiAffinity(defaultPodAntiAffinity(labels)), nil
	}

	affinity, err := affinityApplyConfiguration(declared)
	if err != nil {
		return nil, err
	}
	if declared.PodAntiAffinity == nil {
		affinity.WithPodAntiAffinity(defaultPodAntiAffinity(labels))
	}
	return affinity, nil
}

// defaultPodAntiAffinity spreads this OSRMDeployment's serving pods across hosts: one
// preferred term selecting exactly its own pods.
//
// Preferred, not required: a hard rule would deadlock every dataset swap, because the
// rollout needs a surge pod to land somewhere while the old pods still hold their
// hosts. Two same-region pods on one host cost twice the memory with nothing shared,
// which is what makes the soft rule worth having at all.
//
// The topology is the HOST, not the zone, deliberately: the operator cannot assume
// the cluster has more than one zone, and a zone-level rule on a single-zone cluster
// expresses nothing. A user who runs multi-zone declares their own podAntiAffinity,
// which replaces this one.
func defaultPodAntiAffinity(labels map[string]string) *corev1ac.PodAntiAffinityApplyConfiguration {
	return corev1ac.PodAntiAffinity().
		WithPreferredDuringSchedulingIgnoredDuringExecution(
			corev1ac.WeightedPodAffinityTerm().
				WithWeight(defaultAntiAffinityWeight).
				WithPodAffinityTerm(corev1ac.PodAffinityTerm().
					WithTopologyKey(defaultAntiAffinityTopologyKey).
					WithLabelSelector(metav1ac.LabelSelector().WithMatchLabels(labels))))
}

// affinityApplyConfiguration converts the user's typed affinity into the apply
// configuration the SSA payload needs. client-go ships no typed-to-apply-configuration
// converter, and unlike this package's hand-written converters, Affinity is deep
// enough (six nesting levels) that a forgotten field would be silently absent from the
// payload rather than fail to compile. So it converts by round-trip, on the premise
// that both types carry identical JSON tags — which the fully populated fixture in
// affinity_test.go is there to guard.
func affinityApplyConfiguration(
	declared *corev1.Affinity) (*corev1ac.AffinityApplyConfiguration, error) {
	return jsonRoundTrip[corev1ac.AffinityApplyConfiguration](declared)
}

// jsonRoundTrip converts between two types that marshal to the same JSON shape, by
// marshaling one and unmarshaling into the other. The single chokepoint for the
// conversions this package makes in both directions: apply configuration to typed
// object (fromApply) and typed object to apply configuration
// (affinityApplyConfiguration).
func jsonRoundTrip[T any](obj any) (*T, error) {
	raw, err := json.Marshal(obj)
	if err != nil {
		return nil, fmt.Errorf("marshaling %T: %w", obj, err)
	}
	out := new(T)
	if err := json.Unmarshal(raw, out); err != nil {
		return nil, fmt.Errorf("unmarshaling into %T: %w", out, err)
	}
	return out, nil
}
