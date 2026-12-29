// Command render emits the Kubernetes objects the controller generates at runtime (the
// compile Job, the build PVC, the VolumeSnapshot, and the serving Deployment, Service,
// HorizontalPodAutoscaler and PodDisruptionBudget) as YAML into a directory, so they
// can be statically scanned by kube-linter. These
// resources never exist as manifests on disk — they're built in Go — so this renderer
// is how the security scan "sees" them.
//
// Usage: go run ./hack/render [outputDir]   (default: dist/generated)
package main

import (
	"fmt"
	"os"
	"path/filepath"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/compiler"
	"github.com/juliorenner/osrm-operator/internal/serving"
	"github.com/juliorenner/osrm-operator/internal/snapshot"
	"github.com/juliorenner/osrm-operator/internal/storage"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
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
		return fmt.Errorf("registering the API types: %w", err)
	}

	ds := sampleDataset()
	dep := sampleDeployment(ds)

	manifests, err := buildManifests(ds, dep, scheme)
	if err != nil {
		return err
	}
	return writeManifests(outDir, manifests)
}

// sampleDataset is a representative dataset: pinned backendVersion (the compile image
// tag) so the scan reflects recommended usage rather than the `latest` default, a
// scheduling pair so the rendered Job carries the fields the scan should see, and the
// non-default algorithm so the scan sees the MLD branch of the compile script.
func sampleDataset() *osrmv1alpha1.OSRMDataset {
	return &osrmv1alpha1.OSRMDataset{
		ObjectMeta: metav1.ObjectMeta{Name: "sample", Namespace: "default", UID: "00000000-0000-0000-0000-000000000000"},
		Spec: osrmv1alpha1.OSRMDatasetSpec{
			Region:         "europe/monaco",
			Profile:        "car",
			SourceDate:     "260802",
			BackendVersion: "v6.0.0",
			Algorithm:      osrmv1alpha1.AlgorithmMLD,
			Job: &osrmv1alpha1.BuildJobSpec{
				NodeSelector: map[string]string{"node-pool": "osrm-build"},
				Tolerations: []corev1.Toleration{{
					Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "osrm-build",
					Effect: corev1.TaintEffectNoSchedule,
				}},
				// Continent-plausible compile resources, so the rendered Job's compile
				// container carries requests and limits for the scan.
				Resources: &osrmv1alpha1.ComputeResources{
					Requests: &osrmv1alpha1.ComputeQuantities{
						CPU:    ptr.To(resource.MustParse("2")),
						Memory: ptr.To(resource.MustParse("8Gi")),
					},
					Limits: &osrmv1alpha1.ComputeQuantities{
						CPU:    ptr.To(resource.MustParse("4")),
						Memory: ptr.To(resource.MustParse("16Gi")),
					},
				},
			},
			Storage: osrmv1alpha1.StorageSpec{
				StorageClassName: "csi-hostpath-sc",
				Size:             resource.MustParse("2Gi"),
			},
		},
	}
}

// sampleDeployment serves ds with the same pinned versions, so the rendered pod runs
// the engine the dataset was built with.
func sampleDeployment(ds *osrmv1alpha1.OSRMDataset) *osrmv1alpha1.OSRMDeployment {
	return &osrmv1alpha1.OSRMDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "sample", Namespace: "default", UID: "00000000-0000-0000-0000-000000000001"},
		Spec: osrmv1alpha1.OSRMDeploymentSpec{
			Dataset: osrmv1alpha1.DatasetSpec{
				Region:         ds.Spec.Region,
				Profile:        ds.Spec.Profile,
				BackendVersion: ds.Spec.BackendVersion,
				Algorithm:      ds.Spec.Algorithm,
				SourceDate:     ds.Spec.SourceDate,
				Job:            ds.Spec.Job,
			},
			// A serving scheduling pair too, so the rendered Deployment's pod
			// template carries the fields for the scan, and the non-default load
			// mode so the rendered command carries --mmap=true.
			Serving: osrmv1alpha1.ServingSpec{
				Replicas: ptr.To(int32(2)),
				// Autoscaling and a disruption budget, so the renderer emits both
				// optional objects for the scan. The CPU target is left unset to
				// exercise the builder's own default. minAvailable stays below the
				// pod count floor — minReplicas here, not replicas — because a
				// budget that holds every pod blocks node drains for good.
				Autoscaling: &osrmv1alpha1.AutoscalingSpec{
					MinReplicas: 2,
					MaxReplicas: 4,
				},
				DisruptionBudget: &osrmv1alpha1.DisruptionBudgetSpec{
					MinAvailable: ptr.To(intstr.FromInt32(1)),
				},
				// A priority class, so the rendered pod template carries one. No
				// affinity, so the default host anti-affinity renders instead.
				PriorityClassName: "osrm-serving",
				LoadMode:          osrmv1alpha1.LoadModeMmap,
				Args: osrmv1alpha1.ServingArgsSpec{
					MaxTableSize: ptr.To[int32](8000),
					Extra:        []osrmv1alpha1.ServingExtraArg{{Name: "max-matching-size", Value: "1000"}},
				},
				NodeSelector: map[string]string{"node-pool": "osrm-serve"},
				Tolerations: []corev1.Toleration{{
					Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "osrm-serve",
					Effect: corev1.TaintEffectNoSchedule,
				}},
				// Modest serving resources, so the rendered Deployment's pod
				// template carries requests and limits for the scan.
				Resources: &osrmv1alpha1.ComputeResources{
					Requests: &osrmv1alpha1.ComputeQuantities{
						CPU:    ptr.To(resource.MustParse("500m")),
						Memory: ptr.To(resource.MustParse("1Gi")),
					},
					Limits: &osrmv1alpha1.ComputeQuantities{
						CPU:    ptr.To(resource.MustParse("1")),
						Memory: ptr.To(resource.MustParse("4Gi")),
					},
				},
			},
			Storage: ds.Spec.Storage,
		},
	}
}

// buildManifests builds every object the controller generates at runtime, keyed by the
// file it is written to. The build artifacts are typed objects, which carry no
// apiVersion/kind of their own; the serving builders return apply configurations whose
// constructors already set both, and sigs.k8s.io/yaml marshals them alike.
func buildManifests(ds *osrmv1alpha1.OSRMDataset, dep *osrmv1alpha1.OSRMDeployment,
	scheme *runtime.Scheme) (map[string]any, error) {
	job, err := compiler.BuildCompileJob(ds, scheme)
	if err != nil {
		return nil, fmt.Errorf("build job: %w", err)
	}
	job.APIVersion, job.Kind = "batch/v1", "Job"

	pvc, err := storage.BuildBuildPVC(ds, scheme)
	if err != nil {
		return nil, fmt.Errorf("build pvc: %w", err)
	}
	pvc.APIVersion, pvc.Kind = "v1", "PersistentVolumeClaim"

	snap, err := snapshot.BuildSnapshot(ds, scheme)
	if err != nil {
		return nil, fmt.Errorf("build snapshot: %w", err)
	}
	snap.APIVersion, snap.Kind = "snapshot.storage.k8s.io/v1", "VolumeSnapshot"

	deploy, err := serving.BuildServingDeployment(dep, ds)
	if err != nil {
		return nil, fmt.Errorf("build serving deployment: %w", err)
	}

	return map[string]any{
		"job.yaml":        job,
		"pvc.yaml":        pvc,
		"snapshot.yaml":   snap,
		"deployment.yaml": deploy,
		"service.yaml":    serving.BuildServingService(dep),
		"hpa.yaml":        serving.BuildServingAutoscaler(dep),
		"pdb.yaml":        serving.BuildServingDisruptionBudget(dep),
	}, nil
}

// writeManifests writes each manifest as YAML into outDir, creating it if absent.
func writeManifests(outDir string, manifests map[string]any) error {
	if err := os.MkdirAll(outDir, 0o750); err != nil {
		return fmt.Errorf("creating the output directory %s: %w", outDir, err)
	}
	for name, obj := range manifests {
		b, err := yaml.Marshal(obj)
		if err != nil {
			return fmt.Errorf("marshal %s: %w", name, err)
		}
		if err := os.WriteFile(filepath.Join(outDir, name), b, 0o600); err != nil {
			return fmt.Errorf("writing %s: %w", name, err)
		}
	}
	fmt.Printf("rendered generated manifests to %s\n", outDir)
	return nil
}
