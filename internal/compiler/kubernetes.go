package compiler

import (
	"context"

	"github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/storage"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

type k8sHandler struct {
	client client.Client
	scheme *runtime.Scheme
}

func newK8sHandler(c client.Client, s *runtime.Scheme) *k8sHandler {
	return &k8sHandler{c, s}
}

func (k *k8sHandler) getJob(ctx context.Context, key client.ObjectKey) (*batchv1.Job, bool, error) {
	job := &batchv1.Job{}
	err := k.client.Get(ctx, key, job)

	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}

	return job, true, err
}

// createCompileJob builds and creates the compile Job for the dataset.
func (k *k8sHandler) createCompileJob(ctx context.Context, ds *v1alpha1.OSRMDataset) (*batchv1.Job, error) {
	job, err := BuildCompileJob(ds, k.scheme)
	if err != nil {
		return nil, err
	}
	if err := k.client.Create(ctx, job); err != nil {
		return nil, err
	}
	return job, nil
}

// BuildCompileJob constructs (without creating) the compile Job for the dataset. The Job
// mounts the build PVC at /data: a download initContainer stages the verified .pbf, then
// the main container runs osrm-extract + osrm-contract. Both run non-root; the OSRMDataset
// owns the Job via a controller reference. Exported so the manifest renderer (hack/render)
// can emit the generated Job for static scanning.
func BuildCompileJob(ds *v1alpha1.OSRMDataset, scheme *runtime.Scheme) (*batchv1.Job, error) {
	// Both containers mount the build PVC at /data. They run with a read-only root
	// filesystem and write only there; if a future/larger extract needs scratch space,
	// add an emptyDir at /tmp then.
	volumeMounts := []corev1.VolumeMount{{Name: buildVolumeName, MountPath: dataMountPath}}

	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      GetCompileJobName(ds.Name),
			Namespace: ds.Namespace,
			Labels:    v1alpha1.DatasetLabels(ds.Name),
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:            ptr.To(compileBackoffLimit),
			TTLSecondsAfterFinished: ptr.To(compileTTLSeconds),
			ActiveDeadlineSeconds:   ptr.To(compileActiveDeadlineSeconds),
			PodFailurePolicy: &batchv1.PodFailurePolicy{
				Rules: []batchv1.PodFailurePolicyRule{
					{
						// A definitive HTTP 404 on the download (the dated extract
						// does not exist) never succeeds on retry — fail fast and
						// terminally. Other download errors (5xx, network) use a
						// different exit code and fall through to backoffLimit. The
						// download runs in the initContainer, so match on its name.
						Action: batchv1.PodFailurePolicyActionFailJob,
						OnExitCodes: &batchv1.PodFailurePolicyOnExitCodesRequirement{
							ContainerName: ptr.To(downloadContainerName),
							Operator:      batchv1.PodFailurePolicyOnExitCodesOpIn,
							Values:        []int32{sourceNotFoundExitCode},
						},
					},
					{
						// Involuntary disruption (preemption, drain, node
						// pressure) is not the compile's fault — don't count it
						// against backoffLimit.
						Action: batchv1.PodFailurePolicyActionIgnore,
						OnPodConditions: []batchv1.PodFailurePolicyOnPodConditionsPattern{
							{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue},
						},
					},
				},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						// Keep the autoscaler from evicting a multi-hour compile.
						"cluster-autoscaler.kubernetes.io/safe-to-evict": "false",
					},
				},
				Spec: corev1.PodSpec{
					RestartPolicy:   corev1.RestartPolicyNever,
					SecurityContext: podSecurityContext(),
					// Optional scheduling copied verbatim from the dataset spec:
					// nil stays nil, so an unset pair never appears in the
					// created Job's pod template.
					NodeSelector: ds.Spec.NodeSelector,
					Tolerations:  ds.Spec.Tolerations,
					Volumes: []corev1.Volume{
						{
							Name: buildVolumeName,
							VolumeSource: corev1.VolumeSource{
								PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
									ClaimName: storage.GetBuildStorageName(ds.Name),
								},
							},
						},
					},
					InitContainers: []corev1.Container{
						{
							Name:            downloadContainerName,
							Image:           curlImage,
							Command:         []string{shellInterpreter, "-c", buildDownloadScript()},
							SecurityContext: containerSecurityContext(),
							Env: []corev1.EnvVar{
								{Name: envRegion, Value: ds.Spec.Region},
								{Name: envSourceDate, Value: ds.Spec.SourceDate},
							},
							Resources:    downloadResourceRequirements(),
							VolumeMounts: volumeMounts,
						},
					},
					Containers: []corev1.Container{
						{
							Name:            compileContainerName,
							Image:           GetOSRMImage(ds.Spec.BackendVersion),
							Command:         []string{shellInterpreter, "-c", buildCompileScript()},
							SecurityContext: containerSecurityContext(),
							Env: []corev1.EnvVar{
								{Name: envRegion, Value: ds.Spec.Region},
								{Name: envProfile, Value: ds.Spec.Profile},
								{Name: envSourceDate, Value: ds.Spec.SourceDate},
							},
							Resources:    compileResourceRequirements(ds.Spec.Resources),
							VolumeMounts: volumeMounts,
						},
					},
				},
			},
		},
	}

	if err := controllerutil.SetControllerReference(ds, job, scheme); err != nil {
		return nil, err
	}

	return job, nil
}

// compileResourceRequirements converts the dataset's optional resources block to the
// compile container's requirements. Only set leaves appear in the maps — an unset
// leaf must stay absent, not become a zero quantity that would cap the container at
// nothing — and a nil block yields the zero value, leaving the container unbounded.
func compileResourceRequirements(resources *v1alpha1.ComputeResources) corev1.ResourceRequirements {
	if resources == nil {
		return corev1.ResourceRequirements{}
	}
	return corev1.ResourceRequirements{
		Requests: resources.Requests.ResourceList(),
		Limits:   resources.Limits.ResourceList(),
	}
}

// downloadResourceRequirements returns the download initContainer's fixed compute
// envelope. Always set, never the dataset's user values: curl's footprint is
// workload-independent, and static per-container checks require a CPU request and
// a memory limit on every container (see the constants' comment in utils.go).
func downloadResourceRequirements() corev1.ResourceRequirements {
	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse(downloadCPURequest),
			corev1.ResourceMemory: resource.MustParse(downloadMemoryRequest),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse(downloadCPULimit),
			corev1.ResourceMemory: resource.MustParse(downloadMemoryLimit),
		},
	}
}

// podSecurityContext runs the compile Job's pods as a fixed non-root identity and sets
// fsGroup so the shared build PVC is group-writable by both the download initContainer
// and the compile container.
func podSecurityContext() *corev1.PodSecurityContext {
	return &corev1.PodSecurityContext{
		RunAsNonRoot:   ptr.To(true),
		RunAsUser:      ptr.To(compileRunAsUser),
		RunAsGroup:     ptr.To(compileRunAsGroup),
		FSGroup:        ptr.To(compileRunAsGroup),
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
}

// containerSecurityContext hardens the compile Job's containers: drop all Linux
// capabilities, block privilege escalation, and run with a read-only root filesystem
// (writes go to the /data PVC).
func containerSecurityContext() *corev1.SecurityContext {
	return &corev1.SecurityContext{
		AllowPrivilegeEscalation: ptr.To(false),
		ReadOnlyRootFilesystem:   ptr.To(true),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
}
