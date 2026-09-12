package serving

import (
	"slices"
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
)

// The serve command takes --algorithm from the DATASET (the effective value, never
// spec.dataset.algorithm: a swap must keep the old pods on the old dataset's flag)
// and --mmap from spec.serving.loadMode, with unset fields reading as ch and heap.
func TestBuildServingDeploymentCommand(t *testing.T) {
	const datasetPath = "/data/croatia-260711.osrm"
	for _, tc := range []struct {
		name, specAlgorithm, datasetAlgorithm, loadMode string
		extraArgs                                       []string
		want                                            []string
	}{
		{
			name: "defaults render the pre-field command unchanged",
			want: []string{"osrm-routed", "--algorithm", "ch", datasetPath},
		},
		{
			name:             "algorithm follows the dataset, not the spec",
			specAlgorithm:    osrmv1alpha1.AlgorithmCH,
			datasetAlgorithm: osrmv1alpha1.AlgorithmMLD,
			want:             []string{servingBinary, algorithmFlag, "mld", datasetPath},
		},
		{
			name:             "spec ahead of the dataset mid-swap keeps the dataset's algorithm",
			specAlgorithm:    osrmv1alpha1.AlgorithmMLD,
			datasetAlgorithm: osrmv1alpha1.AlgorithmCH,
			want:             []string{servingBinary, algorithmFlag, "ch", datasetPath},
		},
		{
			name:     "mmap appends --mmap=true",
			loadMode: osrmv1alpha1.LoadModeMmap,
			want:     []string{servingBinary, algorithmFlag, "ch", "--mmap=true", datasetPath},
		},
		{
			name:     "heap renders no --mmap=true",
			loadMode: osrmv1alpha1.LoadModeHeap,
			want:     []string{servingBinary, algorithmFlag, "ch", datasetPath},
		},
		{
			name:             "mld and mmap combine",
			datasetAlgorithm: osrmv1alpha1.AlgorithmMLD,
			loadMode:         osrmv1alpha1.LoadModeMmap,
			want:             []string{servingBinary, algorithmFlag, "mld", mmapFlag, datasetPath},
		},
		{
			// extraArgs sit before the operator's flags, never next to the
			// dataset path, so a user flag with an implicit value cannot
			// swallow the path.
			name:      "extraArgs go first, verbatim",
			loadMode:  osrmv1alpha1.LoadModeMmap,
			extraArgs: []string{"--max-table-size", "8000", "--threads", "4"},
			want: []string{servingBinary, "--max-table-size", "8000", "--threads", "4",
				algorithmFlag, "ch", mmapFlag, datasetPath},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dep, ds := newDeployment(), newBuiltDataset()
			dep.Spec.Dataset.Algorithm = tc.specAlgorithm
			dep.Spec.Serving.LoadMode = tc.loadMode
			dep.Spec.Serving.ExtraArgs = tc.extraArgs
			ds.Spec.Algorithm = tc.datasetAlgorithm

			c := servingContainerOf(t, buildDeployment(t, dep, ds))
			if !slices.Equal(c.Command, tc.want) {
				t.Errorf("command = %v, want %v", c.Command, tc.want)
			}
		})
	}
}
