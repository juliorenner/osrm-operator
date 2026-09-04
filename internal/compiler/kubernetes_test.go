package compiler

import (
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
)

// The dataset's scheduling pair must reach the compile Job's pod spec — that is
// what actually places the build on the intended node pool — and a dataset
// without the pair must leave both fields absent (nil, not empty collections).
func TestBuildCompileJobScheduling(t *testing.T) {
	tests := []struct {
		name         string
		nodeSelector map[string]string
		tolerations  []corev1.Toleration
	}{
		{
			"pair set on the dataset lands on the pod spec",
			map[string]string{"pool": "build"},
			[]corev1.Toleration{{
				Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "build",
				Effect: corev1.TaintEffectNoSchedule, TolerationSeconds: ptr.To(int64(30)),
			}},
		},
		{"no pair leaves both fields nil", nil, nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ds := newOSRMDataset()
			ds.Spec.NodeSelector = tt.nodeSelector
			ds.Spec.Tolerations = tt.tolerations

			job, err := BuildCompileJob(ds, testScheme(t))
			if err != nil {
				t.Fatalf("BuildCompileJob: %v", err)
			}

			pod := job.Spec.Template.Spec
			if !reflect.DeepEqual(pod.NodeSelector, tt.nodeSelector) {
				t.Errorf("nodeSelector = %v, want %v", pod.NodeSelector, tt.nodeSelector)
			}
			if !reflect.DeepEqual(pod.Tolerations, tt.tolerations) {
				t.Errorf("tolerations = %v, want %v", pod.Tolerations, tt.tolerations)
			}
		})
	}
}
