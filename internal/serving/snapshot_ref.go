package serving

import (
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
)

const (
	// snapshotAPIGroup / volumeSnapshotKind identify the VolumeSnapshot dataSource of
	// the serving pods' ephemeral volume. Shared by the builder (datasetVolume) and by
	// ServedSnapshotName so the writer and the reader can never disagree on what a
	// snapshot reference looks like.
	snapshotAPIGroup   = "snapshot.storage.k8s.io"
	volumeSnapshotKind = "VolumeSnapshot"
)

// ServedSnapshotName returns the name of the VolumeSnapshot a serving Deployment's pod
// template currently restores from — the dataset generation the Deployment is rolling
// toward, which snapshot garbage collection must keep. It reads the ephemeral volume's
// dataSource/dataSourceRef kind+name, never the volume's own name: the volume name is a
// fixed mount label, while the data-source reference is what actually binds pods to a
// snapshot (and the API server may mirror dataSource into dataSourceRef). Works on any
// typed Deployment — an SSA apply response or a fetched object alike. ok is false when
// no snapshot-backed volume exists (e.g. a foreign or hand-built Deployment).
func ServedSnapshotName(deploy *appsv1.Deployment) (name string, ok bool) {
	for _, vol := range deploy.Spec.Template.Spec.Volumes {
		if name, ok := snapshotSourceOfVolume(vol); ok {
			return name, true
		}
	}
	return "", false
}

// RestoredDatasetName is the name of the dataset live's pod template restores from,
// or "" when there is no Deployment or no snapshot volume. A VolumeSnapshot carries
// its dataset's name (snapshot.GetSnapshotName), so the snapshot name is the answer.
func RestoredDatasetName(live *appsv1.Deployment) string {
	if live == nil {
		return ""
	}
	name, _ := ServedSnapshotName(live)
	return name
}

// snapshotSourceOfVolume extracts the VolumeSnapshot name a generic ephemeral volume
// restores from, preferring dataSourceRef (the newer field the API server keeps in
// sync) over dataSource (the field the builder writes).
func snapshotSourceOfVolume(vol corev1.Volume) (string, bool) {
	if vol.Ephemeral == nil || vol.Ephemeral.VolumeClaimTemplate == nil {
		return "", false
	}
	claim := vol.Ephemeral.VolumeClaimTemplate.Spec
	if ref := claim.DataSourceRef; ref != nil && isVolumeSnapshotRef(ref.APIGroup, ref.Kind) {
		return ref.Name, true
	}
	if src := claim.DataSource; src != nil && isVolumeSnapshotRef(src.APIGroup, src.Kind) {
		return src.Name, true
	}
	return "", false
}

func isVolumeSnapshotRef(apiGroup *string, kind string) bool {
	return apiGroup != nil && *apiGroup == snapshotAPIGroup && kind == volumeSnapshotKind
}
