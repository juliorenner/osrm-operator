// Command render emits the Kubernetes objects the controller generates at runtime (the
// compile Job, the build PVC, and the VolumeSnapshot) as YAML into a directory, so they
// can be statically scanned by kube-linter. These resources never exist as manifests on
// disk — they're built in Go — so this renderer is how the security scan "sees" them.
//
// Usage: go run ./hack/render [outputDir]   (default: dist/generated)
package main

import (
	"fmt"
	"os"
	"path/filepath"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/compiler"
	"github.com/juliorenner/osrm-operator/internal/snapshot"
	"github.com/juliorenner/osrm-operator/internal/storage"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"
)

func main() {
	outDir := "dist/generated"
	if len(os.Args) > 1 {
		outDir = os.Args[1]
	}
	if err := run(outDir); err != nil {
		fmt.Fprintln(os.Stderr, "render:", err)
		os.Exit(1)
	}
}

func run(outDir string) error {
	scheme := runtime.NewScheme()
	if err := osrmv1alpha1.AddToScheme(scheme); err != nil {
		return err
	}

	// A representative dataset: pinned backendVersion (the compile image tag) so the scan
	// reflects recommended usage rather than the `latest` default.
	ds := &osrmv1alpha1.OSRMDataset{
		ObjectMeta: metav1.ObjectMeta{Name: "sample", Namespace: "default", UID: "00000000-0000-0000-0000-000000000000"},
		Spec: osrmv1alpha1.OSRMDatasetSpec{
			Region:         "europe/monaco",
			Profile:        "car",
			SourceDate:     "260802",
			BackendVersion: "v6.0.0",
			Storage: osrmv1alpha1.StorageSpec{
				StorageClassName: "csi-hostpath-sc",
				Size:             resource.MustParse("2Gi"),
			},
		},
	}

	job, err := compiler.BuildCompileJob(ds, scheme)
	if err != nil {
		return fmt.Errorf("build job: %w", err)
	}
	job.APIVersion, job.Kind = "batch/v1", "Job"

	pvc, err := storage.BuildBuildPVC(ds, scheme)
	if err != nil {
		return fmt.Errorf("build pvc: %w", err)
	}
	pvc.APIVersion, pvc.Kind = "v1", "PersistentVolumeClaim"

	snap, err := snapshot.BuildSnapshot(ds, scheme)
	if err != nil {
		return fmt.Errorf("build snapshot: %w", err)
	}
	snap.APIVersion, snap.Kind = "snapshot.storage.k8s.io/v1", "VolumeSnapshot"

	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	for name, obj := range map[string]any{"job.yaml": job, "pvc.yaml": pvc, "snapshot.yaml": snap} {
		b, err := yaml.Marshal(obj)
		if err != nil {
			return fmt.Errorf("marshal %s: %w", name, err)
		}
		if err := os.WriteFile(filepath.Join(outDir, name), b, 0o644); err != nil {
			return err
		}
	}
	fmt.Printf("rendered generated manifests to %s\n", outDir)
	return nil
}
