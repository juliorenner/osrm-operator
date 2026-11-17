package serving

import (
	"bytes"
	"fmt"
	"reflect"
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// zoneTopologyKey is the topology key the user-declared fixtures spread over,
	// chosen to differ from the operator's own host-level default so a test can tell
	// the two apart.
	zoneTopologyKey = "topology.kubernetes.io/zone"

	// testPriorityClass is the PriorityClass name the priority tests set and clear.
	testPriorityClass = "routing-critical"
)

// userLabelSelector is the selector the user-declared fixtures match on, deliberately
// not the label the operator stamps, so a failure message shows which side a term
// came from.
func userLabelSelector() *metav1.LabelSelector {
	return &metav1.LabelSelector{MatchLabels: map[string]string{"routing-pool": "zone-spread"}}
}

// userPodAntiAffinity is a representative user-declared preferred anti-affinity: a
// zone-level rule, so it is distinguishable from the operator's host-level default.
func userPodAntiAffinity() *corev1.PodAntiAffinity {
	return &corev1.PodAntiAffinity{
		PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{
			Weight: 50,
			PodAffinityTerm: corev1.PodAffinityTerm{
				TopologyKey:   zoneTopologyKey,
				LabelSelector: userLabelSelector(),
			},
		}},
	}
}

// requiredPodAntiAffinity is a hard user-declared anti-affinity — the rule the
// operator must never weaken into a preferred one.
func requiredPodAntiAffinity() *corev1.PodAntiAffinity {
	return &corev1.PodAntiAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
			TopologyKey:   zoneTopologyKey,
			LabelSelector: userLabelSelector(),
		}},
	}
}

// userNodeAffinity is a representative user-declared node affinity, used to prove the
// anti-affinity default is injected per section rather than per block.
func userNodeAffinity() *corev1.NodeAffinity {
	return &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{{
				MatchExpressions: []corev1.NodeSelectorRequirement{{
					Key: "node-pool", Operator: corev1.NodeSelectorOpIn, Values: []string{"osrm-serve"},
				}},
			}},
		},
	}
}

// wantDefaultPodAntiAffinity is the operator's default rule as a typed value: one
// preferred term, weight 100, host topology key, selecting only this deployment's
// serving pods.
func wantDefaultPodAntiAffinity(deploymentName string) *corev1.PodAntiAffinity {
	return &corev1.PodAntiAffinity{
		PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{
			Weight: 100,
			PodAffinityTerm: corev1.PodAffinityTerm{
				TopologyKey: corev1.LabelHostname,
				LabelSelector: &metav1.LabelSelector{
					MatchLabels: osrmv1alpha1.DeploymentLabels(deploymentName),
				},
			},
		}},
	}
}

// servingAffinityOf renders servingAffinity's apply configuration as a typed Affinity
// so assertions navigate plain fields.
func servingAffinityOf(t *testing.T, a *corev1.Affinity, labels map[string]string) *corev1.Affinity {
	t.Helper()
	ac, err := servingAffinity(a, labels)
	if err != nil {
		t.Fatalf("building serving affinity: %v", err)
	}
	out, err := fromApply[corev1.Affinity](ac)
	if err != nil {
		t.Fatalf("converting affinity apply configuration: %v", err)
	}
	return out
}

// The decision table for spec.serving.affinity: the operator adds its soft host
// anti-affinity only when the user declared no podAntiAffinity section of their own,
// and never touches the sections the user did declare.
func TestServingAffinity(t *testing.T) {
	const deploymentName = "croatia-routing"
	labels := osrmv1alpha1.DeploymentLabels(deploymentName)

	tests := []struct {
		name     string
		affinity *corev1.Affinity
		want     *corev1.Affinity
	}{
		{
			// Q1
			name:     "unset affinity gets the default anti-affinity alone",
			affinity: nil,
			want:     &corev1.Affinity{PodAntiAffinity: wantDefaultPodAntiAffinity(deploymentName)},
		},
		{
			// Q2 — the injection is per section: declaring nodeAffinity alone must
			// not cost the anti-affinity default.
			name:     "node affinity only keeps the default anti-affinity",
			affinity: &corev1.Affinity{NodeAffinity: userNodeAffinity()},
			want: &corev1.Affinity{
				NodeAffinity:    userNodeAffinity(),
				PodAntiAffinity: wantDefaultPodAntiAffinity(deploymentName),
			},
		},
		{
			// Q3
			name:     "declared pod anti-affinity is used as given",
			affinity: &corev1.Affinity{PodAntiAffinity: userPodAntiAffinity()},
			want:     &corev1.Affinity{PodAntiAffinity: userPodAntiAffinity()},
		},
		{
			// Q4 — a hard rule must survive verbatim: not downgraded to a preferred
			// term, and not merged with the default.
			name:     "required pod anti-affinity is never downgraded or merged",
			affinity: &corev1.Affinity{PodAntiAffinity: requiredPodAntiAffinity()},
			want:     &corev1.Affinity{PodAntiAffinity: requiredPodAntiAffinity()},
		},
		{
			// An explicitly empty section means "I want none", so the default is
			// suppressed — the declaration is what counts, not its content.
			name:     "declared-but-empty pod anti-affinity suppresses the default",
			affinity: &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{}},
			want:     &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{}},
		},
		{
			// A declared podAffinity is not a declared podAntiAffinity.
			name:     "pod affinity only keeps the default anti-affinity",
			affinity: &corev1.Affinity{PodAffinity: &corev1.PodAffinity{}},
			want: &corev1.Affinity{
				PodAffinity:     &corev1.PodAffinity{},
				PodAntiAffinity: wantDefaultPodAntiAffinity(deploymentName),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := servingAffinityOf(t, tt.affinity, labels)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("servingAffinity() =\n%+v\nwant\n%+v", got, tt.want)
			}
		})
	}
}

// The pod template always carries an affinity — there is at least the operator's own
// default — while priorityClassName rides the payload only when set, so clearing it
// drops the key from the live pod template instead of pinning an empty string.
func TestBuildServingDeploymentAffinityAndPriorityClassName(t *testing.T) {
	t.Run("default affinity lands on the pod template", func(t *testing.T) {
		dep := newDeployment()

		got := buildDeployment(t, dep, newBuiltDataset()).Spec.Template.Spec.Affinity
		want := &corev1.Affinity{PodAntiAffinity: wantDefaultPodAntiAffinity(dep.Name)}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("affinity =\n%+v\nwant\n%+v", got, want)
		}
	})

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

// The user's affinity never reaches the payload through the operator's own fields, so
// nothing fails to compile and no test fails when the JSON round-trip drops a field —
// this is the test that notices. The fixture is asserted fully populated first, so a
// field upstream adds later starts out zero here and fails the walk.
func TestAffinityApplyConfigurationRoundTripsEveryField(t *testing.T) {
	want := fullyPopulatedAffinity()
	assertFullyPopulated(t, "affinity", reflect.ValueOf(want))

	ac, err := affinityApplyConfiguration(want)
	if err != nil {
		t.Fatalf("converting affinity: %v", err)
	}
	got, err := fromApply[corev1.Affinity](ac)
	if err != nil {
		t.Fatalf("converting affinity apply configuration: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("round-tripped affinity =\n%+v\nwant\n%+v", got, want)
	}
}

// fullyPopulatedAffinity sets every exported field on every nesting level of
// corev1.Affinity, including the ones a hand-written converter typically forgets
// (matchFields, namespaceSelector, matchLabelKeys, mismatchLabelKeys).
func fullyPopulatedAffinity() *corev1.Affinity {
	nodeTerm := corev1.NodeSelectorTerm{
		MatchExpressions: []corev1.NodeSelectorRequirement{{
			Key: "node-pool", Operator: corev1.NodeSelectorOpIn, Values: []string{"osrm-serve"},
		}},
		MatchFields: []corev1.NodeSelectorRequirement{{
			Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{"node-a"},
		}},
	}
	podTerm := corev1.PodAffinityTerm{
		LabelSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{"routing-pool": "host-spread"},
			MatchExpressions: []metav1.LabelSelectorRequirement{{
				Key: "tier", Operator: metav1.LabelSelectorOpIn, Values: []string{"serving"},
			}},
		},
		Namespaces:  []string{"routing"},
		TopologyKey: corev1.LabelHostname,
		NamespaceSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{"kubernetes.io/metadata.name": "routing"},
			MatchExpressions: []metav1.LabelSelectorRequirement{{
				Key: "env", Operator: metav1.LabelSelectorOpIn, Values: []string{"prod"},
			}},
		},
		MatchLabelKeys:    []string{"pod-template-hash"},
		MismatchLabelKeys: []string{"release"},
	}
	weightedPodTerm := corev1.WeightedPodAffinityTerm{Weight: 50, PodAffinityTerm: podTerm}

	return &corev1.Affinity{
		NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{nodeTerm},
			},
			PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{{
				Weight: 10, Preference: nodeTerm,
			}},
		},
		PodAffinity: &corev1.PodAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution:  []corev1.PodAffinityTerm{podTerm},
			PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{weightedPodTerm},
		},
		PodAntiAffinity: &corev1.PodAntiAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution:  []corev1.PodAffinityTerm{podTerm},
			PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{weightedPodTerm},
		},
	}
}

// assertFullyPopulated walks v and reports every exported field left at its zero
// value, naming the path to it. It is what makes the round-trip test notice a field
// upstream adds later: the new field arrives zero in the fixture and fails here,
// instead of passing a round-trip comparison that never looked at it.
func assertFullyPopulated(t *testing.T, path string, v reflect.Value) {
	t.Helper()
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if v.IsNil() {
			t.Errorf("%s is nil; the fixture must populate every field", path)
			return
		}
		assertFullyPopulated(t, path, v.Elem())
	case reflect.Struct:
		for i := range v.NumField() {
			field := v.Type().Field(i)
			if !field.IsExported() {
				continue
			}
			assertFullyPopulated(t, path+"."+field.Name, v.Field(i))
		}
	case reflect.Slice, reflect.Array:
		if v.Len() == 0 {
			t.Errorf("%s is empty; the fixture must populate every field", path)
			return
		}
		for i := range v.Len() {
			assertFullyPopulated(t, fmt.Sprintf("%s[%d]", path, i), v.Index(i))
		}
	case reflect.Map:
		if v.Len() == 0 {
			t.Errorf("%s is empty; the fixture must populate every field", path)
			return
		}
		for _, key := range v.MapKeys() {
			assertFullyPopulated(t, fmt.Sprintf("%s[%v]", path, key), v.MapIndex(key))
		}
	default:
		if v.IsZero() {
			t.Errorf("%s is zero; the fixture must populate every field", path)
		}
	}
}
