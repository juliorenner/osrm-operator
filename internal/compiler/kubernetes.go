package compiler

import (
	"context"
	"fmt"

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
	// uncached reads straight from the API server (the manager's APIReader).
	// listJobPods must not go through the cached client: pods are not watched by
	// this controller, so a cached List would lazily start a cluster-wide pod
	// informer whose watch the deliberately narrow pods RBAC (list only) forbids,
	// leaving the reflector in a permanent retry loop. The read is a rare one-shot
	// diagnostic on Job failure, exactly what a direct read is for.
	uncached client.Reader
	scheme   *runtime.Scheme
}

func newK8sHandler(c client.Client, uncached client.Reader, s *runtime.Scheme) *k8sHandler {
	return &k8sHandler{c, uncached, s}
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

	return job, true, nil
}

// listJobPods lists the pods the compile Job created, matched by the job-name
// label the Job controller stamps on every pod it owns.
func (k *k8sHandler) listJobPods(ctx context.Context, job *batchv1.Job) ([]corev1.Pod, error) {
	pods := &corev1.PodList{}
	err := k.uncached.List(ctx, pods,
		client.InNamespace(job.Namespace),
		client.MatchingLabels{batchv1.JobNameLabel: job.Name})
	if err != nil {
		return nil, err
	}
	return pods.Items, nil
}

// deleteJobPods deletes the pods it is given. A pod already gone is not an error:
// the caller re-lists on a later pass, so a concurrent delete is just a no-op.
func (k *k8sHandler) deleteJobPods(ctx context.Context, pods []corev1.Pod) error {
	for i := range pods {
		// Delete the object that was ownership-checked, not whatever holds its name by
		// the time the request lands: a UID precondition makes the API server reject the
		// delete if the pod was replaced in between.
		precondition := client.Preconditions{UID: &pods[i].UID}
		if err := k.client.Delete(ctx, &pods[i], precondition); err != nil &&
			!apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			return fmt.Errorf("deleting compile pod %s: %w", pods[i].Name, err)
		}
	}
	return nil
}

// createCompileJob builds and creates the compile Job for the dataset.
func (k *k8sHandler) createCompileJob(ctx context.Context, ds *v1alpha1.OSRMDataset) error {
	job, err := BuildCompileJob(ds, k.scheme)
	if err != nil {
		return err
	}
	return k.client.Create(ctx, job)
}

// BuildCompileJob constructs (without creating) the compile Job for the dataset. The Job
// mounts the build PVC at /data: a download initContainer stages the verified .pbf, then
// the main container runs osrm-extract and the algorithm's preprocessing. Both run
// non-root; the OSRMDataset owns the Job via a controller reference. Exported so the
// manifest renderer (hack/render) can emit the generated Job for static scanning.
func BuildCompileJob(ds *v1alpha1.OSRMDataset, scheme *runtime.Scheme) (*batchv1.Job, error) {
	// Both containers mount the build PVC at /data. They run with a read-only root
	// filesystem and write only there; if a future/larger extract needs scratch space,
	// add an emptyDir at /tmp then.
	volumeMounts := []corev1.VolumeMount{{Name: buildVolumeName, MountPath: dataMountPath}}
	jobCfg := buildJobConfig(ds)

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
			PodFailurePolicy:        compilePodFailurePolicy(jobCfg.Resources),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						// Keep the autoscaler from evicting a multi-hour compile.
						safeToEvictAnnotation: "false",
					},
				},
				Spec: corev1.PodSpec{
					RestartPolicy:   corev1.RestartPolicyNever,
					SecurityContext: podSecurityContext(),
					// Optional scheduling copied verbatim from the dataset's
					// job block: nil stays nil, so an unset pair never appears
					// in the created Job's pod template.
					NodeSelector:   jobCfg.NodeSelector,
					Tolerations:    jobCfg.Tolerations,
					Volumes:        []corev1.Volume{buildVolume(ds)},
					InitContainers: []corev1.Container{downloadContainer(ds, volumeMounts)},
					Containers:     []corev1.Container{compileContainer(ds, jobCfg.Resources, volumeMounts)},
				},
			},
		},
	}

	if err := controllerutil.SetControllerReference(ds, job, scheme); err != nil {
		return nil, err
	}

	return job, nil
}

// buildVolume is the pod volume backed by the dataset's build PVC.
func buildVolume(ds *v1alpha1.OSRMDataset) corev1.Volume {
	return corev1.Volume{
		Name: buildVolumeName,
		VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
				ClaimName: storage.GetBuildStorageName(ds.Name),
			},
		},
	}
}

// downloadContainer stages the verified .pbf on the build volume before the compile
// container starts.
func downloadContainer(ds *v1alpha1.OSRMDataset, volumeMounts []corev1.VolumeMount) corev1.Container {
	return corev1.Container{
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
	}
}

// compileContainer runs the OSRM preprocessing on the staged .pbf.
func compileContainer(ds *v1alpha1.OSRMDataset, resources *v1alpha1.ComputeResources,
	volumeMounts []corev1.VolumeMount) corev1.Container {
	return corev1.Container{
		Name:            compileContainerName,
		Image:           GetOSRMImage(ds.Spec.BackendVersion),
		Command:         []string{shellInterpreter, "-c", buildCompileScript()},
		SecurityContext: containerSecurityContext(),
		Env: []corev1.EnvVar{
			{Name: envRegion, Value: ds.Spec.Region},
			{Name: envProfile, Value: ds.Spec.Profile},
			{Name: envSourceDate, Value: ds.Spec.SourceDate},
			{Name: envAlgorithm, Value: ds.Spec.AlgorithmOrDefault()},
		},
		Resources:    compileResourceRequirements(resources),
		VolumeMounts: volumeMounts,
	}
}

// compilePodFailurePolicy separates the compile Job's permanent failures (fail fast,
// no doomed retries) from transient ones (fall through to backoffLimit). Rules match
// first-wins, so order is load-bearing (see the per-rule comments).
func compilePodFailurePolicy(resources *v1alpha1.ComputeResources) *batchv1.PodFailurePolicy {
	rules := []batchv1.PodFailurePolicyRule{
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
			// against backoffLimit. Must stay ahead of the OOM rule
			// below: an evicted pod also exits 137, and rules match
			// first-wins, so eviction keeps not counting.
			Action: batchv1.PodFailurePolicyActionIgnore,
			OnPodConditions: []batchv1.PodFailurePolicyOnPodConditionsPattern{
				{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue},
			},
		},
	}

	// An OOM kill against the spec's own memory limit is permanent — the
	// immutable spec (so the rule is stable for the Job's life) reimposes the
	// same limit on every retry — so fail fast instead of burning backoffLimit.
	// Without a user limit the rule is omitted: a node-pressure kernel OOM
	// (which stamps no DisruptionTarget condition) is environmental and
	// transient, and a backoffLimit retry can succeed on a quieter node.
	if hasMemoryLimit(resources) {
		rules = append(rules, batchv1.PodFailurePolicyRule{
			Action: batchv1.PodFailurePolicyActionFailJob,
			OnExitCodes: &batchv1.PodFailurePolicyOnExitCodesRequirement{
				ContainerName: ptr.To(compileContainerName),
				Operator:      batchv1.PodFailurePolicyOnExitCodesOpIn,
				Values:        []int32{oomKilledExitCode},
			},
		})
	}

	return &batchv1.PodFailurePolicy{Rules: rules}
}

// buildJobConfig returns the dataset's optional spec.job block by value, an
// empty block when unset, so callers read its fields without per-site nil
// guards.
func buildJobConfig(ds *v1alpha1.OSRMDataset) v1alpha1.BuildJobSpec {
	if ds.Spec.Job == nil {
		return v1alpha1.BuildJobSpec{}
	}
	return *ds.Spec.Job
}

// hasMemoryLimit reports whether the dataset's resources block sets a memory limit.
func hasMemoryLimit(resources *v1alpha1.ComputeResources) bool {
	return resources != nil && resources.Limits != nil && resources.Limits.Memory != nil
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
// envelope: see downloadCPURequest for why it is fixed.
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
