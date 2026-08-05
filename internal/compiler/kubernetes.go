package compiler

import (
	"context"

	"github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/storage"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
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

// CreateCompileJob builds and creates the compile Job for the dataset. The Job
// mounts the build PVC at /data and runs the download + osrm-extract +
// osrm-contract script. The OSRMDataset owns the Job via a controller reference.
func (k *k8sHandler) createCompileJob(ctx context.Context, ds *v1alpha1.OSRMDataset) (*batchv1.Job, error) {
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      GetCompileJobName(ds.Name),
			Namespace: ds.Namespace,
			Labels: map[string]string{
				"osrm.juliorenner/dataset": ds.Name,
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:            new(compileBackoffLimit),
			TTLSecondsAfterFinished: new(compileTTLSeconds),
			ActiveDeadlineSeconds:   new(compileActiveDeadlineSeconds),
			PodFailurePolicy: &batchv1.PodFailurePolicy{
				Rules: []batchv1.PodFailurePolicyRule{
					{
						// A definitive HTTP 404 on the download (the dated extract
						// does not exist) never succeeds on retry — fail fast and
						// terminally. Other download errors (5xx, network) use a
						// different exit code and fall through to backoffLimit.
						Action: batchv1.PodFailurePolicyActionFailJob,
						OnExitCodes: &batchv1.PodFailurePolicyOnExitCodesRequirement{
							ContainerName: new(compileContainerName),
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
					RestartPolicy: corev1.RestartPolicyNever,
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
					Containers: []corev1.Container{
						{
							Name:    compileContainerName,
							Image:   GetOSRMImage(ds.Spec.BackendVersion),
							Command: []string{"/bin/bash", "-c", buildCompileScript()},
							Env: []corev1.EnvVar{
								{Name: envRegion, Value: ds.Spec.Region},
								{Name: envProfile, Value: ds.Spec.Profile},
								{Name: envSourceDate, Value: ds.Spec.SourceDate},
							},
							VolumeMounts: []corev1.VolumeMount{
								{Name: buildVolumeName, MountPath: dataMountPath},
							},
						},
					},
				},
			},
		},
	}

	if err := controllerutil.SetControllerReference(ds, job, k.scheme); err != nil {
		return nil, err
	}

	if err := k.client.Create(ctx, job); err != nil {
		return nil, err
	}
	return job, nil
}
