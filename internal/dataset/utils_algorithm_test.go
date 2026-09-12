package dataset

import (
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
)

// The default algorithm must contribute nothing to the dataset identity: a
// deployment that never set the field, and one that set it to "ch", both keep
// the byte-identical name the pre-algorithm code produced. The expected name is
// the same pinned literal TestGetTargetDatasetNameStableWithoutScheduling
// guards — never recompute it from the code under test.
func TestGetTargetDatasetNameStableOnDefaultAlgorithm(t *testing.T) {
	const want = "croatia-routing-796e214268"
	for _, algorithm := range []string{"", osrmv1alpha1.AlgorithmCH} {
		dep := stableNameDeployment()
		dep.Spec.Dataset.Algorithm = algorithm
		if got := GetTargetDatasetName(dep); got != want {
			t.Errorf("algorithm %q: GetTargetDatasetName = %q, want the pre-algorithm literal %q",
				algorithm, got, want)
		}
	}
}

// MLD data is a different artifact, so it must mint a different (and stable) name.
func TestGetTargetDatasetNameChangesOnMLD(t *testing.T) {
	ch := newDeployment()
	mld := newDeployment()
	mld.Spec.Dataset.Algorithm = osrmv1alpha1.AlgorithmMLD

	if GetTargetDatasetName(mld) == GetTargetDatasetName(ch) {
		t.Error("algorithm mld must mint a different dataset name than ch")
	}
	again := newDeployment()
	again.Spec.Dataset.Algorithm = osrmv1alpha1.AlgorithmMLD
	if GetTargetDatasetName(mld) != GetTargetDatasetName(again) {
		t.Error("equal mld content must mint the same dataset name")
	}
}

// The algorithm must land on the minted dataset: that copy is what the compile
// Job and the serving command read.
func TestBuildTargetDatasetCopiesAlgorithm(t *testing.T) {
	dep := newDeployment()
	dep.Spec.Dataset.Algorithm = osrmv1alpha1.AlgorithmMLD

	ds, err := BuildTargetDataset(dep, GetTargetDatasetName(dep), buildScheme(t))
	if err != nil {
		t.Fatalf("BuildTargetDataset: %v", err)
	}
	if ds.Spec.Algorithm != osrmv1alpha1.AlgorithmMLD {
		t.Errorf("algorithm = %q, want %q", ds.Spec.Algorithm, osrmv1alpha1.AlgorithmMLD)
	}
}
