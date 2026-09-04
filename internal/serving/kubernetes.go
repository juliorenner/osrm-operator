package serving

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/compiler"
	"github.com/juliorenner/osrm-operator/internal/snapshot"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/intstr"
	appsv1ac "k8s.io/client-go/applyconfigurations/apps/v1"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	metav1ac "k8s.io/client-go/applyconfigurations/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type k8sHandler struct {
	client client.Client
	// uncached reads straight from the API server (the manager's APIReader). Release
	// decisions that gate snapshot garbage collection must never trust the informer
	// cache: a stale cached Deployment can still report a previous rollout complete
	// while the cluster is mid-swap.
	uncached client.Reader
}

func newK8sHandler(c client.Client, uncached client.Reader) *k8sHandler {
	return &k8sHandler{client: c, uncached: uncached}
}

func (k *k8sHandler) getDeployment(ctx context.Context, key client.ObjectKey) (*appsv1.Deployment, bool, error) {
	return getDeploymentFrom(ctx, k.client, key)
}

func (k *k8sHandler) getDeploymentUncached(ctx context.Context,
	key client.ObjectKey) (*appsv1.Deployment, bool, error) {
	return getDeploymentFrom(ctx, k.uncached, key)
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

// applyDeployment reconciles the serving Deployment toward the desired spec via
// server-side apply under the operator's field manager, creating it if absent —
// serving resources are long-lived and ARE reconciled toward the spec, the explicit
// carve-out from ADR-0008's write-once rule for build artifacts (ADR-0011). SSA
// asserts only the fields the operator sets, so API-server defaulting never produces
// a spurious diff: a no-op apply leaves the Deployment's generation unchanged. (A
// plain Update re-sent the whole spec, differed from the defaulted stored object
// every time, bumped the generation on each reconcile, and re-triggered the Owns
// watch in a hot loop.)
//
// force conveys the caller's ownership verdict: true only when the pre-apply guard
// verified an object this OSRMDeployment controls (reclaim drifted or legacy-manager
// fields), false when the guard saw no object — so a foreign object created between
// the cached read and the apply surfaces as an apply conflict instead of being
// silently adopted (ADR-0011).
func (k *k8sHandler) applyDeployment(ctx context.Context,
	osrmDeployment *v1alpha1.OSRMDeployment, ds *v1alpha1.OSRMDataset, force bool) (*appsv1.Deployment, error) {
	desired := BuildServingDeployment(osrmDeployment, ds)
	// Apply mutates desired in place: the API server's response — the merged
	// spec with server-side defaults, current metadata (generation,
	// resourceVersion, managedFields), and live status — is decoded back into
	// it, so the caller derives phase from the server's view without a second
	// read.
	if err := k.client.Apply(ctx, desired, applyOpts(force)...); err != nil {
		return nil, err
	}
	return fromApply[appsv1.Deployment](desired)
}

// applyOpts builds the server-side-apply options for the operator's field manager,
// adding ForceOwnership only when the caller verified ownership of an existing
// object first.
func applyOpts(force bool) []client.ApplyOption {
	opts := []client.ApplyOption{client.FieldOwner(fieldManager)}
	if force {
		opts = append(opts, client.ForceOwnership)
	}
	return opts
}

// fromApply converts an apply configuration to its typed counterpart at a single
// chokepoint: apply-configuration types marshal to the same JSON shape as the API
// types, so a JSON round-trip is a faithful conversion.
func fromApply[T any](ac any) (*T, error) {
	raw, err := json.Marshal(ac)
	if err != nil {
		return nil, err
	}
	obj := new(T)
	if err := json.Unmarshal(raw, obj); err != nil {
		return nil, err
	}
	return obj, nil
}

// toApply is fromApply's inverse — typed API object (or collection) to apply
// configuration — through the same JSON round-trip, for the same reason: both type
// families marshal to the same JSON shape, so the round-trip is a faithful
// conversion. API-type fields all marshal omitempty, so only fields actually set on
// the typed object survive into the apply configuration.
func toApply[T any](obj any) (*T, error) {
	raw, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	ac := new(T)
	if err := json.Unmarshal(raw, ac); err != nil {
		return nil, err
	}
	return ac, nil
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

// applyService reconciles the serving Service toward the desired spec via server-side
// apply under the operator's field manager, creating it if absent — drift on the
// fields the operator asserts is corrected on every reconcile (ADR-0011). force has
// the same ownership-verdict semantics as applyDeployment.
func (k *k8sHandler) applyService(ctx context.Context, osrmDeployment *v1alpha1.OSRMDeployment, force bool) error {
	return k.client.Apply(ctx, BuildServingService(osrmDeployment), applyOpts(force)...)
}

// BuildServingDeployment constructs the apply configuration for the OSRMDeployment's
// serving Deployment, controller-owned by it. Every field in the configuration is
// asserted by the operator — anything not set here is left to other field managers.
// Every pod restores its own copy of the compiled dataset from the built OSRMDataset's
// VolumeSnapshot through a generic ephemeral volume (snapshot-per-pod), and runs
// osrm-routed with the engine version the dataset was BUILT with — never the
// deployment's desired build version — because compiled OSRM data only loads with the
// engine that produced it (R23). Exported so the manifest renderer (hack/render) can
// emit the generated Deployment for static scanning.
func BuildServingDeployment(osrmDeployment *v1alpha1.OSRMDeployment,
	ds *v1alpha1.OSRMDataset) *appsv1ac.DeploymentApplyConfiguration {
	labels := v1alpha1.DeploymentLabels(osrmDeployment.Name)

	replicas := ptr.Deref(osrmDeployment.Spec.Serving.Replicas, defaultReplicas)

	return appsv1ac.Deployment(GetServingName(osrmDeployment), osrmDeployment.Namespace).
		WithLabels(labels).
		WithOwnerReferences(controllerOwnerRef(osrmDeployment)).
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
				WithSpec(servingPodSpec(osrmDeployment, ds, labels))))
}

// servingPodSpec builds the serving pod spec. The spec.serving scheduling pair is
// emitted only when set: an asserted-but-empty collection would still be an
// operator-owned field in the SSA payload, whereas omitting it lets a cleared pair
// actually drop off the live object and unpin the pods.
func servingPodSpec(osrmDeployment *v1alpha1.OSRMDeployment, ds *v1alpha1.OSRMDataset,
	labels map[string]string) *corev1ac.PodSpecApplyConfiguration {
	spec := corev1ac.PodSpec().
		WithSecurityContext(podSecurityContext()).
		WithVolumes(datasetVolume(osrmDeployment, ds, labels)).
		WithContainers(servingContainer(ds))

	serving := osrmDeployment.Spec.Serving
	if len(serving.NodeSelector) > 0 {
		spec.WithNodeSelector(serving.NodeSelector)
	}
	if len(serving.Tolerations) > 0 {
		spec.WithTolerations(tolerationApplyConfigurations(serving.Tolerations)...)
	}
	return spec
}

// tolerationApplyConfigurations converts API tolerations to their
// apply-configuration counterparts via toApply: every corev1.Toleration field
// marshals omitempty (including the tolerationSeconds pointer), so the round-trip
// carries only the fields the user wrote and the SSA payload never asserts an unset
// field's empty value as operator-owned.
func tolerationApplyConfigurations(tolerations []corev1.Toleration) []*corev1ac.TolerationApplyConfiguration {
	out, err := toApply[[]*corev1ac.TolerationApplyConfiguration](tolerations)
	if err != nil {
		// Unreachable: a corev1.Toleration always marshals, and its JSON always
		// fits the apply-configuration shape. Panicking here keeps the pure
		// Build* chain free of error plumbing for a statically impossible
		// failure.
		panic(fmt.Errorf("converting tolerations to apply configurations: %w", err))
	}
	return *out
}

// datasetVolume is the generic ephemeral volume every serving pod restores its own
// dataset copy from (snapshot-per-pod): a per-pod PVC provisioned from the built
// OSRMDataset's VolumeSnapshot, sized and classed by the OSRMDeployment's storage
// spec.
func datasetVolume(osrmDeployment *v1alpha1.OSRMDeployment, ds *v1alpha1.OSRMDataset,
	labels map[string]string) *corev1ac.VolumeApplyConfiguration {
	return corev1ac.Volume().
		WithName(dataVolumeName).
		WithEphemeral(corev1ac.EphemeralVolumeSource().
			WithVolumeClaimTemplate(corev1ac.PersistentVolumeClaimTemplate().
				WithLabels(labels).
				WithSpec(corev1ac.PersistentVolumeClaimSpec().
					WithAccessModes(corev1.ReadWriteOnce).
					WithStorageClassName(osrmDeployment.Spec.Storage.StorageClassName).
					// Must be >= the snapshot's restoreSize; the snapshot is
					// cut from the build PVC sized by this same field.
					WithResources(corev1ac.VolumeResourceRequirements().
						WithRequests(corev1.ResourceList{
							corev1.ResourceStorage: osrmDeployment.Spec.Storage.Size,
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
func servingContainer(ds *v1alpha1.OSRMDataset) *corev1ac.ContainerApplyConfiguration {
	datasetPath := dataMountPath + "/" + DatasetBasename(ds.Spec.Region, ds.Spec.SourceDate) + ".osrm"

	return corev1ac.Container().
		WithName(servingContainerName).
		WithImage(compiler.GetOSRMImage(ds.Spec.BackendVersion)).
		WithCommand("osrm-routed", "--algorithm", "ch", datasetPath).
		WithPorts(corev1ac.ContainerPort().
			WithContainerPort(servingPort).
			WithName("http")).
		WithSecurityContext(containerSecurityContext()).
		WithVolumeMounts(corev1ac.VolumeMount().
			WithName(dataVolumeName).
			WithMountPath(dataMountPath).
			WithReadOnly(true)).
		// The startup window covers dataset load plus lazy snapshot
		// hydration (~30 min ceiling); liveness and readiness only
		// start once startup has passed.
		WithStartupProbe(probe(startupProbePeriodSeconds, startupProbeFailureThreshold)).
		WithLivenessProbe(probe(probePeriodSeconds, probeFailureThreshold)).
		WithReadinessProbe(probe(probePeriodSeconds, probeFailureThreshold))
}

// BuildServingService constructs the apply configuration for the ClusterIP Service in
// front of the serving pods (stable port 80 -> osrm-routed's 5000), controller-owned
// by the OSRMDeployment. Exported so the manifest renderer (hack/render) can emit the
// generated Service for static scanning.
func BuildServingService(osrmDeployment *v1alpha1.OSRMDeployment) *corev1ac.ServiceApplyConfiguration {
	labels := v1alpha1.DeploymentLabels(osrmDeployment.Name)

	return corev1ac.Service(GetServiceName(osrmDeployment), osrmDeployment.Namespace).
		WithLabels(labels).
		WithOwnerReferences(controllerOwnerRef(osrmDeployment)).
		WithSpec(corev1ac.ServiceSpec().
			WithType(corev1.ServiceTypeClusterIP).
			WithSelector(labels).
			WithPorts(corev1ac.ServicePort().
				WithName("http").
				WithPort(servicePort).
				WithTargetPort(intstr.FromInt32(servingPort))))
}

// controllerOwnerRef is the controller owner reference both serving builders stamp on
// their resources: controller=true is what metav1.IsControlledBy and the manager's
// Owns() watches key on, and blockOwnerDeletion=true keeps the owner around until its
// children are gone, so deleting the OSRMDeployment garbage-collects the serving
// resources (ADR-0009).
func controllerOwnerRef(osrmDeployment *v1alpha1.OSRMDeployment) *metav1ac.OwnerReferenceApplyConfiguration {
	return metav1ac.OwnerReference().
		WithAPIVersion(v1alpha1.GroupVersion.String()).
		WithKind("OSRMDeployment").
		WithName(osrmDeployment.Name).
		WithUID(osrmDeployment.UID).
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
