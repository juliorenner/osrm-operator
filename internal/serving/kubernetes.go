package serving

import (
	"context"

	"github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/compiler"
	"github.com/juliorenner/osrm-operator/internal/snapshot"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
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

func (k *k8sHandler) getDeployment(ctx context.Context, key client.ObjectKey) (*appsv1.Deployment, bool, error) {
	deploy := &appsv1.Deployment{}
	err := k.client.Get(ctx, key, deploy)

	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}

	return deploy, true, nil
}

// createDeployment builds and creates the serving Deployment.
func (k *k8sHandler) createDeployment(ctx context.Context, dep *v1alpha1.OSRMDeployment,
	ds *v1alpha1.OSRMDataset) (*appsv1.Deployment, error) {
	deploy, err := BuildServingDeployment(dep, ds, k.scheme)
	if err != nil {
		return nil, err
	}
	if err := k.client.Create(ctx, deploy); err != nil {
		return nil, err
	}
	return deploy, nil
}

// updateDeployment reconciles the live Deployment toward the desired spec via
// server-side apply under the operator's field manager — serving resources are
// long-lived and ARE reconciled toward the spec, the explicit carve-out from
// ADR-0008's write-once rule for build artifacts. SSA asserts only the fields the
// operator sets, so API-server defaulting never produces a spurious diff: a no-op
// apply leaves the Deployment's generation unchanged. (A plain Update re-sent the
// whole spec, differed from the defaulted stored object every time, bumped the
// generation on each reconcile, and re-triggered the Owns watch in a hot loop.)
func (k *k8sHandler) updateDeployment(ctx context.Context,
	dep *v1alpha1.OSRMDeployment, ds *v1alpha1.OSRMDataset) (*appsv1.Deployment, error) {
	desired, err := BuildServingDeployment(dep, ds, k.scheme)
	if err != nil {
		return nil, err
	}
	// Apply configurations require the GVK on the object.
	desired.TypeMeta = metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"}
	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(desired)
	if err != nil {
		return nil, err
	}
	// An apply configuration must carry only the fields the operator asserts:
	// strip the builder's zero-valued status/creationTimestamp so SSA does not
	// claim ownership of (or fight over) fields the operator never sets.
	unstructured.RemoveNestedField(obj, "status")
	unstructured.RemoveNestedField(obj, "metadata", "creationTimestamp")
	unstructured.RemoveNestedField(obj, "spec", "template", "metadata", "creationTimestamp")
	applied := &unstructured.Unstructured{Object: obj}
	if err := k.client.Apply(ctx, client.ApplyConfigurationFromUnstructured(applied),
		client.FieldOwner(fieldManager), client.ForceOwnership); err != nil {
		return nil, err
	}
	// Apply decodes the API server's response — including status and the current
	// generation — back into the passed object, so the caller derives phase from
	// the server's view without a second read.
	updated := &appsv1.Deployment{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(applied.Object, updated); err != nil {
		return nil, err
	}
	return updated, nil
}

func (k *k8sHandler) getService(ctx context.Context, key client.ObjectKey) (*corev1.Service, bool, error) {
	svc := &corev1.Service{}
	err := k.client.Get(ctx, key, svc)

	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}

	return svc, true, nil
}

// createService builds and creates the serving Service.
func (k *k8sHandler) createService(ctx context.Context, dep *v1alpha1.OSRMDeployment) (*corev1.Service, error) {
	svc, err := BuildServingService(dep, k.scheme)
	if err != nil {
		return nil, err
	}
	if err := k.client.Create(ctx, svc); err != nil {
		return nil, err
	}
	return svc, nil
}

// BuildServingDeployment constructs (without creating) the OSRMDeployment's serving
// Deployment, controller-owned by it. Every pod restores its own copy of the compiled
// dataset from the built OSRMDataset's VolumeSnapshot through a generic ephemeral
// volume (snapshot-per-pod), and runs osrm-routed with the engine version the dataset
// was BUILT with — never the deployment's desired build version — because compiled
// OSRM data only loads with the engine that produced it (R23). Exported so the
// manifest renderer (hack/render) can emit the generated Deployment for static
// scanning.
func BuildServingDeployment(dep *v1alpha1.OSRMDeployment, ds *v1alpha1.OSRMDataset,
	scheme *runtime.Scheme) (*appsv1.Deployment, error) {
	labels := v1alpha1.DeploymentLabels(dep.Name)

	replicas := ptr.Deref(dep.Spec.Serving.Replicas, defaultReplicas)

	datasetPath := dataMountPath + "/" + DatasetBasename(ds.Spec.Region, ds.Spec.SourceDate) + ".osrm"

	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      GetServingName(dep),
			Namespace: dep.Namespace,
			Labels:    labels,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(replicas),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Strategy: appsv1.DeploymentStrategy{
				Type: appsv1.RollingUpdateDeploymentStrategyType,
				// Surge cost is one transient extra restored disk; never trade away
				// availability. Also caps concurrent snapshot restores per rollout —
				// cloud providers rate-limit restores per snapshot per zone.
				RollingUpdate: &appsv1.RollingUpdateDeployment{
					MaxSurge:       ptr.To(intstr.FromInt32(1)),
					MaxUnavailable: ptr.To(intstr.FromInt32(0)),
				},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					SecurityContext: podSecurityContext(),
					Volumes: []corev1.Volume{
						{
							Name: dataVolumeName,
							VolumeSource: corev1.VolumeSource{
								Ephemeral: &corev1.EphemeralVolumeSource{
									VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{
										ObjectMeta: metav1.ObjectMeta{Labels: labels},
										Spec: corev1.PersistentVolumeClaimSpec{
											AccessModes: []corev1.PersistentVolumeAccessMode{
												corev1.ReadWriteOnce,
											},
											StorageClassName: &dep.Spec.Storage.StorageClassName,
											// Must be >= the snapshot's restoreSize; the snapshot is
											// cut from the build PVC sized by this same field.
											Resources: corev1.VolumeResourceRequirements{
												Requests: corev1.ResourceList{
													corev1.ResourceStorage: dep.Spec.Storage.Size,
												},
											},
											DataSource: &corev1.TypedLocalObjectReference{
												APIGroup: ptr.To("snapshot.storage.k8s.io"),
												Kind:     "VolumeSnapshot",
												Name:     snapshot.GetSnapshotName(ds.Name),
											},
										},
									},
								},
							},
						},
					},
					Containers: []corev1.Container{
						{
							Name:            servingContainerName,
							Image:           compiler.GetOSRMImage(ds.Spec.BackendVersion),
							Command:         []string{"osrm-routed", "--algorithm", "ch", datasetPath},
							Ports:           []corev1.ContainerPort{{ContainerPort: servingPort, Name: "http"}},
							SecurityContext: containerSecurityContext(),
							VolumeMounts: []corev1.VolumeMount{
								{Name: dataVolumeName, MountPath: dataMountPath, ReadOnly: true},
							},
							// The startup window covers dataset load plus lazy snapshot
							// hydration (~30 min ceiling); liveness and readiness only
							// start once startup has passed.
							StartupProbe:   probe(startupProbePeriodSeconds, startupProbeFailureThreshold),
							LivenessProbe:  probe(probePeriodSeconds, probeFailureThreshold),
							ReadinessProbe: probe(probePeriodSeconds, probeFailureThreshold),
						},
					},
				},
			},
		},
	}

	if err := controllerutil.SetControllerReference(dep, deploy, scheme); err != nil {
		return nil, err
	}

	return deploy, nil
}

// BuildServingService constructs (without creating) the ClusterIP Service in front of
// the serving pods (stable port 80 -> osrm-routed's 5000), controller-owned by the
// OSRMDeployment. Exported so the manifest renderer (hack/render) can emit the
// generated Service for static scanning.
func BuildServingService(dep *v1alpha1.OSRMDeployment, scheme *runtime.Scheme) (*corev1.Service, error) {
	labels := v1alpha1.DeploymentLabels(dep.Name)

	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      GetServiceName(dep),
			Namespace: dep.Namespace,
			Labels:    labels,
		},
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeClusterIP,
			Selector: labels,
			Ports: []corev1.ServicePort{
				{
					Name:       "http",
					Port:       servicePort,
					TargetPort: intstr.FromInt32(servingPort),
				},
			},
		},
	}

	if err := controllerutil.SetControllerReference(dep, svc, scheme); err != nil {
		return nil, err
	}

	return svc, nil
}

// probe returns an HTTP probe against osrm-routed's health endpoint: a trivial
// nearest query that only answers once the dataset is loaded.
func probe(periodSeconds, failureThreshold int32) *corev1.Probe {
	return &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			HTTPGet: &corev1.HTTPGetAction{
				Path: healthzPath,
				Port: intstr.FromInt32(servingPort),
			},
		},
		PeriodSeconds:    periodSeconds,
		FailureThreshold: failureThreshold,
	}
}

// podSecurityContext runs the serving pods as a fixed non-root identity (the
// osrm-backend image declares no USER, so runAsNonRoot alone would be rejected by the
// kubelet) and sets fsGroup so the restored dataset volume is group-readable,
// mirroring the compile Job (ADR-0005).
func podSecurityContext() *corev1.PodSecurityContext {
	return &corev1.PodSecurityContext{
		RunAsNonRoot:   ptr.To(true),
		RunAsUser:      ptr.To(servingRunAsUser),
		RunAsGroup:     ptr.To(servingRunAsGroup),
		FSGroup:        ptr.To(servingRunAsGroup),
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
}

// containerSecurityContext hardens the serving container: drop all Linux
// capabilities, block privilege escalation, and run with a read-only root filesystem.
// osrm-routed serves entirely from the read-only dataset mount and writes nothing at
// runtime — verified by running it with no writable volume at all. If a future image
// ever needs scratch space, its pod fails the startup probe and the rollout stalls
// without dropping availability (maxUnavailable=0).
func containerSecurityContext() *corev1.SecurityContext {
	return &corev1.SecurityContext{
		AllowPrivilegeEscalation: ptr.To(false),
		ReadOnlyRootFilesystem:   ptr.To(true),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
}
