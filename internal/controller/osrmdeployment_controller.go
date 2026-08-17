/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/serving"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// OSRMDeploymentReconciler reconciles a OSRMDeployment object
type OSRMDeploymentReconciler struct {
	client.Client
	Scheme         *runtime.Scheme
	ServingHandler *serving.ServingHandler
	Recorder       events.EventRecorder
}

type OSRMDeploymentConditionReason string

const (
	DeployReasonDatasetNotReady           OSRMDeploymentConditionReason = "DatasetNotReady"
	DeployReasonDatasetFailed             OSRMDeploymentConditionReason = "DatasetFailed"
	DeployReasonDatasetConflict           OSRMDeploymentConditionReason = "DatasetConflict"
	DeployReasonStorageClassNotFound      OSRMDeploymentConditionReason = "StorageClassNotFound"
	DeployReasonStorageClassMisconfigured OSRMDeploymentConditionReason = "StorageClassMisconfigured"
	DeployReasonSnapshotAPIMissing        OSRMDeploymentConditionReason = "SnapshotAPIMissing"
	DeployReasonSnapshotClassNotFound     OSRMDeploymentConditionReason = "SnapshotClassNotFound"
	DeployReasonDeploymentConflict        OSRMDeploymentConditionReason = "DeploymentConflict"
	DeployReasonServiceConflict           OSRMDeploymentConditionReason = "ServiceConflict"
	DeployReasonDeploying                 OSRMDeploymentConditionReason = "Deploying"
	DeployReasonReady                     OSRMDeploymentConditionReason = "Ready"
)

type OSRMDeploymentEvent string

const (
	EventDatasetConflict           OSRMDeploymentEvent = "DatasetConflict"
	EventDatasetFailed             OSRMDeploymentEvent = "DatasetFailed"
	EventDeploymentConflict        OSRMDeploymentEvent = "DeploymentConflict"
	EventServiceConflict           OSRMDeploymentEvent = "ServiceConflict"
	EventStorageClassNotFound      OSRMDeploymentEvent = "StorageClassNotFound"
	EventStorageClassMisconfigured OSRMDeploymentEvent = "StorageClassMisconfigured"
	EventSnapshotAPIMissing        OSRMDeploymentEvent = "SnapshotAPIMissing"
	EventSnapshotClassNotFound     OSRMDeploymentEvent = "SnapshotClassNotFound"
)

const (
	// datasetNameHashLen and maxDatasetNameLen implement KTD4 / proposal 0003
	// §Deterministic hash-based dataset naming: a 10-hex-char identity hash, and a
	// 53-char ceiling because the dataset name feeds a label value and the
	// "<name>-compile" Job name, whose binding limit is 63.
	datasetNameHashLen = 10
	maxDatasetNameLen  = 53

	// defaultSnapshotClassAnnotation marks the cluster's default VolumeSnapshotClass,
	// used when spec.storage.snapshotClassName is unset.
	defaultSnapshotClassAnnotation = "snapshot.storage.kubernetes.io/is-default-class"
)

// errDatasetConflict means an OSRMDataset already exists at the deterministic target
// name but is not owned by this OSRMDeployment — the operator won't adopt a resource
// it doesn't control (KTD4, mirrors ADR-0008's verify-before-adopt rule).
var errDatasetConflict = errors.New("dataset exists but is not owned by OSRMDeployment")

// +kubebuilder:rbac:groups=osrm.juliorenner,resources=osrmdeployments,verbs=get;list;watch
// +kubebuilder:rbac:groups=osrm.juliorenner,resources=osrmdeployments/status,verbs=get;update;patch
// osrmdeployments/finalizers (update) is required even though we run no finalizer logic:
// SetControllerReference stamps children with blockOwnerDeletion=true, and the
// OwnerReferencesPermissionEnforcement admission plugin rejects creating such children unless
// the controller can update the owner's finalizers subresource. See ADR-0006.
// +kubebuilder:rbac:groups=osrm.juliorenner,resources=osrmdeployments/finalizers,verbs=update
// +kubebuilder:rbac:groups=osrm.juliorenner,resources=osrmdatasets,verbs=get;list;watch;create
// +kubebuilder:rbac:groups=osrm.juliorenner,resources=osrmdatasets/status,verbs=get
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;patch
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create
// +kubebuilder:rbac:groups=storage.k8s.io,resources=storageclasses,verbs=get;list;watch
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshotclasses,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile drives an OSRMDeployment toward serving its dataset: validate the storage
// prerequisites (KTD5), ensure the target OSRMDataset exists under its deterministic
// name (KTD4), then — once the dataset is built — reconcile the serving Deployment and
// Service and derive Ready from the Deployment's availability. Unlike the one-shot
// OSRMDataset there is no terminal short-circuit: the OSRMDeployment is long-lived and
// keeps reconciling for as long as it exists (KTD3; proposal 0003 scopes ADR-0001's
// Finished convention to one-shot resources).
func (r *OSRMDeploymentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, retErr error) {
	logger := logf.FromContext(ctx)

	logger.Info("Reconciling OSRMDeployment")

	dep := &osrmv1alpha1.OSRMDeployment{}
	if err := r.Get(ctx, req.NamespacedName, dep); err != nil {
		if apierrors.IsNotFound(err) {
			logger.Info("OSRMDeployment resource not found, ignoring since object must be deleted")
			return ctrl.Result{}, nil
		}

		logger.Error(err, "Failed to get OSRMDeployment", "resource", req.NamespacedName)
		return ctrl.Result{}, err
	}

	statusBase := client.MergeFrom(dep.DeepCopy())
	dep.Status.ObservedGeneration = dep.Generation
	defer func() {
		if err := r.Status().Patch(ctx, dep, statusBase); err != nil {
			logger.Error(err, "Failed to patch OSRMDeployment status")
			if retErr == nil {
				retErr = err
			}
		}
	}()

	// Step 1 — storage prerequisites (KTD5): the referenced StorageClass must exist
	// and bind WaitForFirstConsumer, and a VolumeSnapshotClass must resolve. Each
	// failure is terminal-until-corrected: set the named condition and poll.
	failed, err := r.checkStoragePrereqs(ctx, dep)
	if err != nil {
		return ctrl.Result{}, err
	}
	if failed {
		return ctrl.Result{RequeueAfter: terminalRequeueAfter}, nil
	}

	// Step 2 — ensure the target OSRMDataset exists under its deterministic hash name
	// (KTD4): get-or-create is idempotent by construction, and a same-named dataset
	// this deployment doesn't own is a conflict, never an adoption.
	ds, err := r.ensureDataset(ctx, dep)
	if err != nil {
		if errors.Is(err, errDatasetConflict) {
			r.failTerminal(dep, DeployReasonDatasetConflict, EventDatasetConflict, err.Error())
			return ctrl.Result{RequeueAfter: terminalRequeueAfter}, nil
		}
		return ctrl.Result{}, err
	}

	// A dataset that Finished without becoming Ready failed terminally (e.g.
	// SourceNotFound on a typo'd or expired pinned date). Surface the dataset's own
	// reason; recovery is a spec edit that advances the identity tuple (KTD4).
	if meta.IsStatusConditionTrue(ds.Status.Conditions, string(ConditionFinished)) &&
		!meta.IsStatusConditionTrue(ds.Status.Conditions, string(ConditionReady)) {
		msg := fmt.Sprintf("Dataset %q failed terminally", ds.Name)
		if cond := meta.FindStatusCondition(ds.Status.Conditions, string(ConditionReady)); cond != nil {
			msg = fmt.Sprintf("Dataset %q failed terminally: %s: %s", ds.Name, cond.Reason, cond.Message)
		}
		r.failTerminal(dep, DeployReasonDatasetFailed, EventDatasetFailed, msg)
		return ctrl.Result{RequeueAfter: terminalRequeueAfter}, nil
	}

	if !meta.IsStatusConditionTrue(ds.Status.Conditions, string(ConditionReady)) {
		r.setReady(dep, metav1.ConditionFalse, DeployReasonDatasetNotReady,
			fmt.Sprintf("Waiting for dataset %q to be built", ds.Name))
		// No requeue: the Owns(OSRMDataset) watch wakes us when the dataset changes.
		return ctrl.Result{}, nil
	}

	// Step 3 — the dataset is built and its snapshot durable: reconcile the serving
	// Deployment and Service toward the spec.
	phase, err := r.ServingHandler.Reconcile(ctx, dep, ds)
	if err != nil {
		switch {
		case errors.Is(err, serving.ErrDeploymentConflict):
			r.failTerminal(dep, DeployReasonDeploymentConflict, EventDeploymentConflict, err.Error())
			return ctrl.Result{RequeueAfter: terminalRequeueAfter}, nil
		case errors.Is(err, serving.ErrServiceConflict):
			r.failTerminal(dep, DeployReasonServiceConflict, EventServiceConflict, err.Error())
			return ctrl.Result{RequeueAfter: terminalRequeueAfter}, nil
		}
		return ctrl.Result{}, fmt.Errorf("syncing serving resources: %w", err)
	}

	// Step 4 — derive readiness from the serving Deployment's availability and record
	// what is effectively served (which can lag spec.dataset while a new build runs).
	if phase == serving.ServingReady {
		// The served* triple updates atomically only when serving actually switches,
		// so it never mixes the new dataset's name with the old dataset's metadata
		// during a retarget's build window (proposal 0003).
		dep.Status.ServedDataset = ds.Name
		dep.Status.ServedSourceDate = ds.Spec.SourceDate
		dep.Status.ServedBackendVersion = ds.Spec.BackendVersion
		dep.Status.ServiceName = serving.GetServiceName(dep)
		r.setReady(dep, metav1.ConditionTrue, DeployReasonReady,
			fmt.Sprintf("Serving dataset %q", ds.Name))
		return ctrl.Result{}, nil
	}

	r.setReady(dep, metav1.ConditionFalse, DeployReasonDeploying,
		"Waiting for the serving Deployment to become available")
	// No requeue: the Owns(Deployment) watch wakes us on rollout progress.
	return ctrl.Result{}, nil
}

// checkStoragePrereqs validates the storage prerequisites every serving pod depends on
// (KTD5). On a failed prerequisite it records the named Ready=False condition plus a
// warning event and returns true — the caller polls with terminalRequeueAfter until
// the operator's user corrects the cluster.
func (r *OSRMDeploymentReconciler) checkStoragePrereqs(ctx context.Context,
	dep *osrmv1alpha1.OSRMDeployment) (bool, error) {
	sc := &storagev1.StorageClass{}
	if err := r.Get(ctx, client.ObjectKey{Name: dep.Spec.Storage.StorageClassName}, sc); err != nil {
		if apierrors.IsNotFound(err) {
			r.failTerminal(dep, DeployReasonStorageClassNotFound, EventStorageClassNotFound,
				fmt.Sprintf("StorageClass %q not found", dep.Spec.Storage.StorageClassName))
			return true, nil
		}
		return false, fmt.Errorf("retrieving storage class: %w", err)
	}

	// Snapshot-per-pod restores the dataset volume where each pod lands, so the class
	// must delay binding until the pod is scheduled; Immediate binding can provision
	// the restored disk in a zone the pod can never reach.
	if sc.VolumeBindingMode == nil || *sc.VolumeBindingMode != storagev1.VolumeBindingWaitForFirstConsumer {
		r.failTerminal(dep, DeployReasonStorageClassMisconfigured, EventStorageClassMisconfigured,
			fmt.Sprintf("StorageClass %q must set volumeBindingMode: WaitForFirstConsumer for per-pod snapshot restores",
				dep.Spec.Storage.StorageClassName))
		return true, nil
	}

	return r.checkSnapshotClass(ctx, dep)
}

// checkSnapshotClass resolves the VolumeSnapshotClass the serving volumes restore
// through: the named class when spec.storage.snapshotClassName is set, otherwise the
// cluster default (the is-default-class annotation).
func (r *OSRMDeploymentReconciler) checkSnapshotClass(ctx context.Context,
	dep *osrmv1alpha1.OSRMDeployment) (bool, error) {
	snapshotAPIMissingMsg := "The snapshot.storage.k8s.io API is not installed; install the " +
		"external-snapshotter CRDs and controller"

	if name := dep.Spec.Storage.SnapshotClassName; name != nil {
		err := r.Get(ctx, client.ObjectKey{Name: *name}, &snapshotv1.VolumeSnapshotClass{})
		switch {
		case err == nil:
			return false, nil
		case apierrors.IsNotFound(err):
			r.failTerminal(dep, DeployReasonSnapshotClassNotFound, EventSnapshotClassNotFound,
				fmt.Sprintf("VolumeSnapshotClass %q not found", *name))
			return true, nil
		case meta.IsNoMatchError(err):
			r.failTerminal(dep, DeployReasonSnapshotAPIMissing, EventSnapshotAPIMissing, snapshotAPIMissingMsg)
			return true, nil
		default:
			return false, fmt.Errorf("retrieving volume snapshot class: %w", err)
		}
	}

	classes := &snapshotv1.VolumeSnapshotClassList{}
	if err := r.List(ctx, classes); err != nil {
		if meta.IsNoMatchError(err) {
			r.failTerminal(dep, DeployReasonSnapshotAPIMissing, EventSnapshotAPIMissing, snapshotAPIMissingMsg)
			return true, nil
		}
		return false, fmt.Errorf("listing volume snapshot classes: %w", err)
	}
	for i := range classes.Items {
		if classes.Items[i].Annotations[defaultSnapshotClassAnnotation] == "true" {
			return false, nil
		}
	}

	r.failTerminal(dep, DeployReasonSnapshotClassNotFound, EventSnapshotClassNotFound,
		"No default VolumeSnapshotClass found; set spec.storage.snapshotClassName or annotate one with "+
			defaultSnapshotClassAnnotation)
	return true, nil
}

// ensureDataset gets or creates the OSRMDeployment's target OSRMDataset under its
// deterministic name (KTD4). A same-named dataset not controlled by this deployment
// yields errDatasetConflict — never adoption.
func (r *OSRMDeploymentReconciler) ensureDataset(ctx context.Context,
	dep *osrmv1alpha1.OSRMDeployment) (*osrmv1alpha1.OSRMDataset, error) {
	name := GetTargetDatasetName(dep)

	ds := &osrmv1alpha1.OSRMDataset{}
	err := r.Get(ctx, client.ObjectKey{Name: name, Namespace: dep.Namespace}, ds)
	if err == nil {
		if !metav1.IsControlledBy(ds, dep) {
			return nil, fmt.Errorf("%w: %s", errDatasetConflict, name)
		}
		return ds, nil
	}
	if !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("retrieving dataset: %w", err)
	}

	ds, err = r.buildTargetDataset(dep, name)
	if err != nil {
		return nil, fmt.Errorf("building dataset: %w", err)
	}
	// AlreadyExists is the deterministic-name race collapsing into a no-op: another
	// reconcile created the same dataset first; the next pass reads it.
	if err := r.Create(ctx, ds); err != nil && !apierrors.IsAlreadyExists(err) {
		return nil, fmt.Errorf("creating dataset: %w", err)
	}
	return ds, nil
}

// buildTargetDataset constructs (without creating) the OSRMDataset the deployment
// wants built: spec.dataset mirrored into the dataset's spec, the shared storage
// config copied, controller-owned by the OSRMDeployment.
func (r *OSRMDeploymentReconciler) buildTargetDataset(dep *osrmv1alpha1.OSRMDeployment,
	name string) (*osrmv1alpha1.OSRMDataset, error) {
	ds := &osrmv1alpha1.OSRMDataset{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: dep.Namespace,
			Labels:    osrmv1alpha1.DeploymentLabels(dep.Name),
		},
		Spec: osrmv1alpha1.OSRMDatasetSpec{
			Region:         dep.Spec.Dataset.Region,
			Profile:        dep.Spec.Dataset.Profile,
			SourceDate:     dep.Spec.Dataset.SourceDate,
			BackendVersion: dep.Spec.Dataset.BackendVersion,
			Storage:        dep.Spec.Storage,
		},
	}

	if err := controllerutil.SetControllerReference(dep, ds, r.Scheme); err != nil {
		return nil, err
	}

	return ds, nil
}

// GetTargetDatasetName returns the deterministic name of the OSRMDataset an
// OSRMDeployment builds and serves: "<deploymentName>-<hash>", where the hash is the
// first 10 hex chars of the SHA-256 of the identity tuple
// "region|profile|sourceDate|backendVersion" and the deployment name is truncated so
// the whole name stays within 53 characters (KTD4; proposal 0003 §Deterministic
// hash-based dataset naming). Deterministic naming makes get-or-create idempotent — a
// duplicate create collapses into AlreadyExists instead of a second multi-hour
// compile.
func GetTargetDatasetName(dep *osrmv1alpha1.OSRMDeployment) string {
	d := dep.Spec.Dataset
	sum := sha256.Sum256(fmt.Appendf(nil, "%s|%s|%s|%s", d.Region, d.Profile, d.SourceDate, d.BackendVersion))
	hash := hex.EncodeToString(sum[:])[:datasetNameHashLen]

	name := dep.Name
	if maxPrefix := maxDatasetNameLen - datasetNameHashLen - 1; len(name) > maxPrefix {
		// Trim any trailing hyphens the cut leaves behind so the name never carries "--".
		name = strings.TrimRight(name[:maxPrefix], "-")
	}
	return name + "-" + hash
}

// failTerminal records a terminal-until-corrected failure: Ready=False with the named
// reason plus a warning event. The caller returns terminalRequeueAfter so the state is
// re-checked once the operator's user fixes the cause.
func (r *OSRMDeploymentReconciler) failTerminal(dep *osrmv1alpha1.OSRMDeployment,
	reason OSRMDeploymentConditionReason, event OSRMDeploymentEvent, msg string) {
	r.setReady(dep, metav1.ConditionFalse, reason, msg)
	r.triggerWarningEvent(dep, event, msg)
}

func (r *OSRMDeploymentReconciler) triggerWarningEvent(dep *osrmv1alpha1.OSRMDeployment,
	event OSRMDeploymentEvent, msg string) {
	triggerWarningEvent(r.Recorder, dep, string(event), msg)
}

// setReady is the single writer of the OSRMDeployment's Ready condition. There is no
// Finished condition and no terminal derivation: a long-lived resource's "terminal"
// states persist only until the spec or the cluster changes (KTD3, proposal 0003).
func (r *OSRMDeploymentReconciler) setReady(dep *osrmv1alpha1.OSRMDeployment,
	status metav1.ConditionStatus, reason OSRMDeploymentConditionReason, msg string) {
	meta.SetStatusCondition(&dep.Status.Conditions, metav1.Condition{
		Type:               string(ConditionReady),
		Reason:             string(reason),
		Message:            msg,
		Status:             status,
		ObservedGeneration: dep.Generation,
	})
}

// SetupWithManager sets up the controller with the Manager.
func (r *OSRMDeploymentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&osrmv1alpha1.OSRMDeployment{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Owns(&osrmv1alpha1.OSRMDataset{}).
		Named("osrmdeployment").
		Complete(r)
}
