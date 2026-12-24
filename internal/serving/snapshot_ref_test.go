package serving

import (
	"testing"

	"github.com/juliorenner/osrm-operator/internal/snapshot"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
)

// The snapshot a Deployment's pod template restores from is read off the ephemeral
// volume's dataSource/dataSourceRef kind+name — never the volume's own name, which is a
// fixed mount label. Snapshot garbage collection keys its keep-set on this value.
func TestServedSnapshotName(t *testing.T) {
	dep, ds := newDeployment(), newBuiltDataset()
	wantSnapshot := snapshot.GetSnapshotName(ds.Name)

	claimOf := func(t *testing.T, obj *appsv1.Deployment) *corev1.PersistentVolumeClaimSpec {
		t.Helper()
		vols := obj.Spec.Template.Spec.Volumes
		if len(vols) != 1 || vols[0].Ephemeral == nil || vols[0].Ephemeral.VolumeClaimTemplate == nil {
			t.Fatalf("expected exactly one ephemeral volume, got %v", vols)
		}
		return &vols[0].Ephemeral.VolumeClaimTemplate.Spec
	}

	t.Run("reads dataSource from the built payload", func(t *testing.T) {
		name, ok := ServedSnapshotName(buildDeployment(t, dep, ds))
		if !ok || name != wantSnapshot {
			t.Errorf("ServedSnapshotName = (%q, %t), want (%q, true)", name, ok, wantSnapshot)
		}
	})

	t.Run("reads dataSourceRef when the API server mirrored the source", func(t *testing.T) {
		obj := buildDeployment(t, dep, ds)
		claim := claimOf(t, obj)
		claim.DataSourceRef = &corev1.TypedObjectReference{
			APIGroup: claim.DataSource.APIGroup,
			Kind:     claim.DataSource.Kind,
			Name:     claim.DataSource.Name,
		}
		claim.DataSource = nil

		name, ok := ServedSnapshotName(obj)
		if !ok || name != wantSnapshot {
			t.Errorf("ServedSnapshotName = (%q, %t), want (%q, true)", name, ok, wantSnapshot)
		}
	})

	t.Run("ignores a non-snapshot data source", func(t *testing.T) {
		obj := buildDeployment(t, dep, ds)
		claim := claimOf(t, obj)
		claim.DataSource.APIGroup = nil
		claim.DataSource.Kind = "PersistentVolumeClaim"

		if name, ok := ServedSnapshotName(obj); ok || name != "" {
			t.Errorf("ServedSnapshotName = (%q, %t), want (\"\", false)", name, ok)
		}
	})

	t.Run("no ephemeral volume at all", func(t *testing.T) {
		bare := &appsv1.Deployment{Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{Volumes: []corev1.Volume{{
				// A volume whose NAME looks like a snapshot must not match: only
				// the data-source reference binds pods to a snapshot.
				Name:         wantSnapshot,
				VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
			}}},
		}}}
		if name, ok := ServedSnapshotName(bare); ok || name != "" {
			t.Errorf("ServedSnapshotName = (%q, %t), want (\"\", false)", name, ok)
		}
	})
}

func TestRestoredDatasetName(t *testing.T) {
	ds := newBuiltDataset()
	tests := []struct {
		name string
		live *appsv1.Deployment
		want string
	}{
		{"the dataset the template restores from", buildDeployment(t, newDeployment(), ds), ds.Name},
		{"no snapshot volume", &appsv1.Deployment{}, ""},
		{"no Deployment", nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := RestoredDatasetName(tt.live); got != tt.want {
				t.Errorf("RestoredDatasetName = %q, want %q", got, tt.want)
			}
		})
	}
}
