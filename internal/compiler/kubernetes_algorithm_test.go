package compiler

import (
	"strings"
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
)

// The compile container must carry the dataset's algorithm in ALGORITHM, with an
// unset field reading as ch: a dataset created before the field existed was
// contracted for CH.
func TestBuildCompileJobAlgorithmEnv(t *testing.T) {
	for _, tc := range []struct{ algorithm, want string }{
		{"", osrmv1alpha1.AlgorithmCH},
		{osrmv1alpha1.AlgorithmCH, osrmv1alpha1.AlgorithmCH},
		{osrmv1alpha1.AlgorithmMLD, osrmv1alpha1.AlgorithmMLD},
	} {
		ds := newOSRMDataset()
		ds.Spec.Algorithm = tc.algorithm
		if got := envMap(compileContainerOf(t, ds).Env)[envAlgorithm]; got != tc.want {
			t.Errorf("algorithm %q: %s = %q, want %q", tc.algorithm, envAlgorithm, got, tc.want)
		}
	}
}

// One script for every dataset, branching on ALGORITHM: the mld branch partitions
// then customizes, the default branch contracts. Both branches are asserted on
// the same rendered text so a future edit cannot silently drop one.
func TestBuildCompileJobScriptBranchesOnAlgorithm(t *testing.T) {
	script := compileContainerOf(t, newOSRMDataset()).Command[2]

	if !strings.Contains(script, `case "${`+envAlgorithm+`}" in`) {
		t.Errorf("script has no case on %s:\n%s", envAlgorithm, script)
	}
	mldBranch := strings.Index(script, osrmv1alpha1.AlgorithmMLD+")")
	partition := strings.Index(script, "osrm-partition")
	customize := strings.Index(script, "osrm-customize")
	contract := strings.Index(script, "osrm-contract")
	if mldBranch < 0 || partition < mldBranch || customize < partition {
		t.Errorf("mld branch must run osrm-partition then osrm-customize:\n%s", script)
	}
	if contract < customize {
		t.Errorf("osrm-contract must be the default branch, after the mld branch:\n%s", script)
	}
	if extract := strings.Index(script, "osrm-extract"); extract < 0 || extract > mldBranch {
		t.Errorf("osrm-extract must run before the algorithm branch:\n%s", script)
	}
}

// The source extract is dead weight once compiled — osrm-routed never opens it — so
// the script must delete it after the last preprocessing step, or every snapshot
// and per-pod restore carries a file nearly as big as the compiled data.
func TestBuildCompileJobScriptDropsSourceExtract(t *testing.T) {
	script := compileContainerOf(t, newOSRMDataset()).Command[2]

	rm := strings.Index(script, `rm -f "${PBF}" "${PBF}.md5"`)
	if rm < 0 {
		t.Fatalf("script does not delete the source extract:\n%s", script)
	}
	if rm < strings.Index(script, "esac") {
		t.Errorf("the source extract must be deleted only after preprocessing succeeded:\n%s", script)
	}
}
