package serving

import (
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

// The pod template always carries an affinity: there is at least the operator's own
// default anti-affinity, so unlike the other optional scheduling fields it is never
// omitted from the payload.
func TestBuildServingDeploymentAffinity(t *testing.T) {
	t.Run("default affinity lands on the pod template", func(t *testing.T) {
		dep := newDeployment()

		got := buildDeployment(t, dep, newBuiltDataset()).Spec.Template.Spec.Affinity
		want := &corev1.Affinity{PodAntiAffinity: wantDefaultPodAntiAffinity(dep.Name)}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("affinity =\n%+v\nwant\n%+v", got, want)
		}
	})

	t.Run("declared affinity lands on the pod template", func(t *testing.T) {
		dep := newDeployment()
		dep.Spec.Serving.Affinity = &corev1.Affinity{PodAntiAffinity: userPodAntiAffinity()}

		got := buildDeployment(t, dep, newBuiltDataset()).Spec.Template.Spec.Affinity
		want := &corev1.Affinity{PodAntiAffinity: userPodAntiAffinity()}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("affinity =\n%+v\nwant\n%+v", got, want)
		}
	})
}
