package serving

import (
	"context"
	"fmt"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/compiler"
	"github.com/juliorenner/osrm-operator/internal/snapshot"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	appsv1ac "k8s.io/client-go/applyconfigurations/apps/v1"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	metav1ac "k8s.io/client-go/applyconfigurations/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type k8sHandler struct {
	client client.Client
}

func newK8sHandler(c client.Client) *k8sHandler {
	return &k8sHandler{client: c}
}

func (k *k8sHandler) getDeployment(ctx context.Context, key client.ObjectKey) (*appsv1.Deployment, bool, error) {
	return getDeploymentFrom(ctx, k.client, key)
}

func getDeploymentFrom(ctx context.Context, r client.Reader,
	key client.ObjectKey) (*appsv1.Deployment, bool, error) {
	deploy := &appsv1.Deployment{}
	err := r.Get(ctx, key, deploy)

	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}

	return deploy, true, nil
}

// applyDeployment reconciles the serving Deployment toward the desired spec, creating
// it if absent. owned is the caller's ownership verdict: only an object verified as
// ours may have its fields taken over (ADR-0011).
func (k *k8sHandler) applyDeployment(ctx context.Context,
	dep *osrmv1alpha1.OSRMDeployment, ds *osrmv1alpha1.OSRMDataset, owned bool) (*appsv1.Deployment, error) {
	desired, err := BuildServingDeployment(dep, ds)
	if err != nil {
		return nil, err
	}
	// Apply decodes the server's merged view back into desired, so the caller
	// derives phase from live metadata and status without a second read.
	if err := k.client.Apply(ctx, desired, applyOpts(owned)...); err != nil {
		return nil, err
	}
	return fromApply[appsv1.Deployment](desired)
}

// getIfExists reads the object at key into obj and reports whether it is there, a
// missing object being the absence it is and not an error. One reader for the optional
// serving objects, so the steps that reconcile them cannot drift apart on what
// "exists" means.
func (k *k8sHandler) getIfExists(ctx context.Context, key client.ObjectKey, obj client.Object) (bool, error) {
	err := k.client.Get(ctx, key, obj)

	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}

	return true, nil
}

// applyOwned reconciles an optional serving object toward the desired payload via
// server-side apply under the operator's field manager, creating it if absent, so a
// hand edit to the fields the operator asserts is corrected on the next pass
// (ADR-0011). owned has the same ownership-verdict semantics as in applyDeployment.
func (k *k8sHandler) applyOwned(ctx context.Context, kind string,
	desired runtime.ApplyConfiguration, owned bool) error {
	if err := k.client.Apply(ctx, desired, applyOpts(owned)...); err != nil {
		return fmt.Errorf("applying %s: %w", kind, err)
	}
	return nil
}

// deleteVerified removes an object the operator no longer wants, preconditioned on the
// UID of the object whose ownership the caller verified. That closes the
// verify-then-delete race: the ownership check ran against the object read at the top
// of the step, and an object created under that name afterwards carries a different
// UID, so the API server refuses the delete with Conflict instead of letting the
// operator remove an object it never owned. Conflict and NotFound both mean the
// verified object is already gone, which is the state the caller wanted, so both count
// as success and the step stays idempotent across retries (the dataset delete idiom).
func (k *k8sHandler) deleteVerified(ctx context.Context, kind string, obj client.Object) error {
	uid := obj.GetUID()
	err := k.client.Delete(ctx, obj, client.Preconditions{UID: &uid})
	if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("deleting %s %q: %w", kind, obj.GetName(), err)
	}
	return nil
}

// applyOpts builds the server-side-apply options for the operator's field manager,
// adding ForceOwnership only over an object the caller verified as ours.
func applyOpts(owned bool) []client.ApplyOption {
	opts := []client.ApplyOption{client.FieldOwner(fieldManager)}
	if owned {
		opts = append(opts, client.ForceOwnership)
	}
	return opts
}

// fromApply converts an apply configuration to its typed counterpart:
// apply-configuration types marshal to the same JSON shape as the API types, so a
// JSON round-trip is a faithful conversion.
func fromApply[T any](ac any) (*T, error) {
	return jsonRoundTrip[T](ac)
}

// getOwnedDataset fetches the OSRMDataset called name, returning nil when the name is
// empty, the dataset does not exist, or it is not controlled by dep — a dataset this
// OSRMDeployment does not own is never served or swapped to.
func (k *k8sHandler) getOwnedDataset(ctx context.Context, dep *osrmv1alpha1.OSRMDeployment,
	name string) (*osrmv1alpha1.OSRMDataset, error) {
	if name == "" {
		return nil, nil
	}
	ds := &osrmv1alpha1.OSRMDataset{}
	err := k.client.Get(ctx, client.ObjectKey{Name: name, Namespace: dep.Namespace}, ds)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !metav1.IsControlledBy(ds, dep) {
		return nil, nil
	}
	return ds, nil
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

// applyService reconciles the serving Service toward the desired spec, creating it if
// absent, so drift on the fields the operator asserts is corrected on every reconcile
// (ADR-0011). owned has the same meaning as in applyDeployment.
func (k *k8sHandler) applyService(ctx context.Context, dep *osrmv1alpha1.OSRMDeployment, owned bool) error {
	return k.client.Apply(ctx, BuildServingService(dep), applyOpts(owned)...)
}

// BuildServingDeployment constructs the apply configuration for the OSRMDeployment's
// serving Deployment, controller-owned by it. Every field in the configuration is
// asserted by the operator — anything not set here is left to other field managers.
// Every pod restores its own copy of the compiled dataset from the built OSRMDataset's
// VolumeSnapshot through a generic ephemeral volume (snapshot-per-pod), and runs
// osrm-routed with the engine version the dataset was BUILT with — never the
// deployment's desired build version — because compiled OSRM data only loads with the
// engine that produced it. Exported so the manifest renderer (hack/render) can
// emit the generated Deployment for static scanning.
//
// It returns an error because the pod spec's affinity is converted by JSON
// round-trip: a conversion failure must reach the caller rather than leave the
// affinity silently out of an otherwise valid payload.
func BuildServingDeployment(dep *osrmv1alpha1.OSRMDeployment,
	ds *osrmv1alpha1.OSRMDataset) (*appsv1ac.DeploymentApplyConfiguration, error) {
	labels := osrmv1alpha1.DeploymentLabels(dep.Name)

	podSpec, err := servingPodSpec(dep, ds, labels)
	if err != nil {
		return nil, err
	}

	replicas := ptr.Deref(dep.Spec.Serving.Replicas, defaultReplicas)

	return appsv1ac.Deployment(GetServingName(dep), dep.Namespace).
		WithLabels(labels).
		WithOwnerReferences(controllerOwnerRef(dep)).
		WithSpec(appsv1ac.DeploymentSpec().
			WithReplicas(replicas).
			// No retained ReplicaSets: `kubectl rollout undo` could resurrect a pod
			// template that references an already-garbage-collected snapshot; operator
			// rollback is a spec edit, which rebuilds desired state instead.
			WithRevisionHistoryLimit(0).
			// Explicit deadline sized to the startup-probe ceiling: the 600s API
			// default would stamp every healthy dataset swap ProgressDeadlineExceeded.
			WithProgressDeadlineSeconds(servingProgressDeadlineSeconds).
			WithSelector(metav1ac.LabelSelector().WithMatchLabels(labels)).
			WithStrategy(appsv1ac.DeploymentStrategy().
				WithType(appsv1.RollingUpdateDeploymentStrategyType).
				// Surge cost is one transient extra restored disk; never trade away
				// availability. Also caps concurrent snapshot restores per rollout —
				// cloud providers rate-limit restores per snapshot per zone.
				WithRollingUpdate(appsv1ac.RollingUpdateDeployment().
					WithMaxSurge(intstr.FromInt32(1)).
					WithMaxUnavailable(intstr.FromInt32(0)))).
			WithTemplate(corev1ac.PodTemplateSpec().
				WithLabels(labels).
				WithSpec(podSpec))), nil
}

// servingPodSpec builds the serving pod spec. The optional spec.serving fields below
// are emitted only when set: an asserted-but-empty field would still be
// operator-owned in the SSA payload, whereas omitting it lets a cleared field
// actually drop off the live object. Affinity is the exception, always asserted,
// because there is always at least the operator's default anti-affinity (see
// servingAffinity).
func servingPodSpec(dep *osrmv1alpha1.OSRMDeployment, ds *osrmv1alpha1.OSRMDataset,
	labels map[string]string) (*corev1ac.PodSpecApplyConfiguration, error) {
	serving := dep.Spec.Serving

	affinity, err := servingAffinity(serving.Affinity, labels)
	if err != nil {
		return nil, fmt.Errorf("building serving affinity: %w", err)
	}

	container := servingContainer(ds, serving)
	if requirements := resourceRequirementsApplyConfiguration(serving.Resources); requirements != nil {
		container.WithResources(requirements)
	}

	spec := corev1ac.PodSpec().
		WithSecurityContext(podSecurityContext()).
		WithTerminationGracePeriodSeconds(servingTerminationGracePeriodSeconds).
		WithAffinity(affinity).
		WithVolumes(datasetVolume(dep, ds, labels)).
		WithContainers(container)

	if len(serving.NodeSelector) > 0 {
		spec.WithNodeSelector(serving.NodeSelector)
	}
	if len(serving.Tolerations) > 0 {
		spec.WithTolerations(tolerationApplyConfigurations(serving.Tolerations)...)
	}
	if serving.PriorityClassName != "" {
		spec.WithPriorityClassName(serving.PriorityClassName)
	}
	return spec, nil
}

// resourceRequirementsApplyConfiguration converts the optional serving resources
// block to its apply-configuration counterpart, field by field like
// tolerationApplyConfigurations. Only set leaves appear in the lists, and a block
// asserting nothing converts to nil so the caller emits no resources field at all.
func resourceRequirementsApplyConfiguration(
	resources *osrmv1alpha1.ComputeResources) *corev1ac.ResourceRequirementsApplyConfiguration {
	if resources == nil {
		return nil
	}
	requests := resources.Requests.ResourceList()
	limits := resources.Limits.ResourceList()
	if requests == nil && limits == nil {
		return nil
	}

	requirements := corev1ac.ResourceRequirements()
	if requests != nil {
		requirements.WithRequests(requests)
	}
	if limits != nil {
		requirements.WithLimits(limits)
	}
	return requirements
}

// tolerationApplyConfigurations converts API tolerations to their
// apply-configuration counterparts field by field. Unset scalar fields are copied
// as-is: pod tolerations treat an empty key, operator, value, or effect as their
// documented defaults, and the tolerations list is atomic under server-side apply,
// so the operator owns the whole list regardless of which item fields are set.
func tolerationApplyConfigurations(tolerations []corev1.Toleration) []*corev1ac.TolerationApplyConfiguration {
	out := make([]*corev1ac.TolerationApplyConfiguration, 0, len(tolerations))
	for _, t := range tolerations {
		ac := corev1ac.Toleration().
			WithKey(t.Key).
			WithOperator(t.Operator).
			WithValue(t.Value).
			WithEffect(t.Effect)
		if t.TolerationSeconds != nil {
			ac = ac.WithTolerationSeconds(*t.TolerationSeconds)
		}
		out = append(out, ac)
	}
	return out
}

// datasetVolume is the generic ephemeral volume every serving pod restores its own
// dataset copy from (snapshot-per-pod): a per-pod PVC provisioned from the built
// OSRMDataset's VolumeSnapshot, sized and classed by the OSRMDeployment's storage
// spec.
func datasetVolume(dep *osrmv1alpha1.OSRMDeployment, ds *osrmv1alpha1.OSRMDataset,
	labels map[string]string) *corev1ac.VolumeApplyConfiguration {
	return corev1ac.Volume().
		WithName(dataVolumeName).
		WithEphemeral(corev1ac.EphemeralVolumeSource().
			WithVolumeClaimTemplate(corev1ac.PersistentVolumeClaimTemplate().
				WithLabels(labels).
				WithSpec(corev1ac.PersistentVolumeClaimSpec().
					WithAccessModes(corev1.ReadWriteOnce).
					WithStorageClassName(dep.Spec.Storage.StorageClassName).
					// Must be >= the snapshot's restoreSize; the snapshot is
					// cut from the build PVC sized by this same field.
					WithResources(corev1ac.VolumeResourceRequirements().
						WithRequests(corev1.ResourceList{
							corev1.ResourceStorage: dep.Spec.Storage.Size,
						})).
					WithDataSource(corev1ac.TypedLocalObjectReference().
						WithAPIGroup(snapshotAPIGroup).
						WithKind(volumeSnapshotKind).
						WithName(snapshot.GetSnapshotName(ds.Name))))))
}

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

// servingContainer runs osrm-routed against the restored dataset, with the engine
// version the dataset was built with and the read-only data mount.
func servingContainer(ds *osrmv1alpha1.OSRMDataset, serving osrmv1alpha1.ServingSpec) *corev1ac.ContainerApplyConfiguration {
	return corev1ac.Container().
		WithName(servingContainerName).
		WithImage(compiler.GetOSRMImage(ds.Spec.BackendVersion)).
		WithCommand(servingCommand(ds, serving)...).
		WithPorts(corev1ac.ContainerPort().
			WithContainerPort(servingPort).
			WithName(servingPortName)).
		WithSecurityContext(containerSecurityContext()).
		WithLifecycle(corev1ac.Lifecycle().
			WithPreStop(corev1ac.LifecycleHandler().
				WithSleep(corev1ac.SleepAction().WithSeconds(preStopSleepSeconds)))).
		WithVolumeMounts(corev1ac.VolumeMount().
			WithName(dataVolumeName).
			WithMountPath(dataMountPath).
			WithReadOnly(true)).
		// See startupProbePeriodSeconds for why the startup window is this wide.
		WithStartupProbe(probe(startupProbePeriodSeconds, startupProbeFailureThreshold)).
		WithLivenessProbe(probe(probePeriodSeconds, probeFailureThreshold)).
		WithReadinessProbe(probe(probePeriodSeconds, probeFailureThreshold))
}

// servingCommand is the osrm-routed command line. The algorithm comes from the
// DATASET, never from spec.dataset.algorithm: compiled data holds exactly one
// algorithm's files, and osrm-routed aborts at startup on a mismatch, so during a
// swap the old pods must keep the old dataset's flag while the new ones get the new
// (the same desired-vs-effective rule as the image tag). The load mode comes from
// spec.serving.loadMode: --mmap maps the data files instead of loading them into
// process memory. The user's extraArgs go first, before the operator's own flags:
// osrm-routed's parser takes the token after a flag with an implicit value as that
// flag's value (the --mmap=true spelling exists for this reason), so a user flag
// placed right before the dataset path could swallow it, while one placed before
// "--algorithm" cannot. A command edit is the only thing these fields move in the
// pod template, so they roll in place.
func servingCommand(ds *osrmv1alpha1.OSRMDataset, serving osrmv1alpha1.ServingSpec) []string {
	datasetPath := dataMountPath + "/" +
		compiler.DatasetBasename(ds.Spec.Region, ds.Spec.SourceDate) + osrmFileExtension

	command := append([]string{servingBinary}, serving.ExtraArgs...)
	command = append(command, algorithmFlag, ds.Spec.AlgorithmOrDefault())
	if serving.LoadMode == osrmv1alpha1.LoadModeMmap {
		command = append(command, mmapFlag)
	}
	return append(command, datasetPath)
}

// BuildServingService constructs the apply configuration for the ClusterIP Service in
// front of the serving pods (stable port 80 -> osrm-routed's 5000), controller-owned
// by the OSRMDeployment. Exported so the manifest renderer (hack/render) can emit the
// generated Service for static scanning.
func BuildServingService(dep *osrmv1alpha1.OSRMDeployment) *corev1ac.ServiceApplyConfiguration {
	labels := osrmv1alpha1.DeploymentLabels(dep.Name)

	return corev1ac.Service(GetServiceName(dep), dep.Namespace).
		WithLabels(labels).
		WithOwnerReferences(controllerOwnerRef(dep)).
		WithSpec(corev1ac.ServiceSpec().
			WithType(corev1.ServiceTypeClusterIP).
			WithSelector(labels).
			WithPorts(corev1ac.ServicePort().
				WithName(servingPortName).
				WithPort(servicePort).
				WithTargetPort(intstr.FromInt32(servingPort))))
}

// controllerOwnerRef is the controller owner reference every serving builder stamps on
// its resource: controller=true is what metav1.IsControlledBy and the manager's
// Owns() watches key on, and blockOwnerDeletion=true keeps the owner around until its
// children are gone, so deleting the OSRMDeployment garbage-collects the serving
// resources (ADR-0009).
func controllerOwnerRef(dep *osrmv1alpha1.OSRMDeployment) *metav1ac.OwnerReferenceApplyConfiguration {
	return metav1ac.OwnerReference().
		WithAPIVersion(osrmv1alpha1.GroupVersion.String()).
		WithKind(osrmDeploymentKind).
		WithName(dep.Name).
		WithUID(dep.UID).
		WithController(true).
		WithBlockOwnerDeletion(true)
}

// probe returns an HTTP probe against osrm-routed's health endpoint: a trivial
// nearest query that only answers once the dataset is loaded.
func probe(periodSeconds, failureThreshold int32) *corev1ac.ProbeApplyConfiguration {
	return corev1ac.Probe().
		WithHTTPGet(corev1ac.HTTPGetAction().
			WithPath(healthzPath).
			WithPort(intstr.FromInt32(servingPort))).
		WithPeriodSeconds(periodSeconds).
		WithFailureThreshold(failureThreshold)
}

// podSecurityContext runs the serving pods as a fixed non-root identity (the
// osrm-backend image declares no USER, so runAsNonRoot alone would be rejected by the
// kubelet) and sets fsGroup so the restored dataset volume is group-readable,
// mirroring the compile Job (ADR-0005).
func podSecurityContext() *corev1ac.PodSecurityContextApplyConfiguration {
	return corev1ac.PodSecurityContext().
		WithRunAsNonRoot(true).
		WithRunAsUser(servingRunAsUser).
		WithRunAsGroup(servingRunAsGroup).
		WithFSGroup(servingRunAsGroup).
		WithSeccompProfile(corev1ac.SeccompProfile().
			WithType(corev1.SeccompProfileTypeRuntimeDefault))
}

// containerSecurityContext hardens the serving container: drop all Linux
// capabilities, block privilege escalation, and run with a read-only root filesystem.
// osrm-routed serves entirely from the read-only dataset mount and writes nothing at
// runtime — verified by running it with no writable volume at all. If a future image
// ever needs scratch space, its pod fails the startup probe and the rollout stalls
// without dropping availability (maxUnavailable=0).
func containerSecurityContext() *corev1ac.SecurityContextApplyConfiguration {
	return corev1ac.SecurityContext().
		WithAllowPrivilegeEscalation(false).
		WithReadOnlyRootFilesystem(true).
		WithCapabilities(corev1ac.Capabilities().WithDrop("ALL"))
}
