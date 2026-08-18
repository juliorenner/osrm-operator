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
	"errors"
	"fmt"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/dataset"
	"github.com/juliorenner/osrm-operator/internal/serving"
	"github.com/juliorenner/osrm-operator/internal/snapshot"
	"github.com/juliorenner/osrm-operator/internal/storage"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// OSRMDeploymentReconciler reconciles a OSRMDeployment object
type OSRMDeploymentReconciler struct {
	client.Client
	Scheme          *runtime.Scheme
	StorageHandler  *storage.StorageHandler
	SnapshotHandler *snapshot.SnapshotHandler
	DatasetHandler  *dataset.Handler
	ServingHandler  *serving.ServingHandler
	Recorder        events.EventRecorder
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

// snapshotAPIMissingMsg is the condition message for a cluster without the
// external-snapshotter CRDs.
const snapshotAPIMissingMsg = "The snapshot.storage.k8s.io API is not installed; install the " +
	"external-snapshotter CRDs and controller"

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
	ds, err := r.DatasetHandler.Reconcile(ctx, dep)
	if err != nil {
		if errors.Is(err, dataset.ErrDatasetConflict) {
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
// the operator's user corrects the cluster. The checks live with their owning domain
// packages (ADR-0002); this controller only maps sentinels to condition reasons and
// messages (ADR-0001 single chokepoint).
func (r *OSRMDeploymentReconciler) checkStoragePrereqs(ctx context.Context,
	dep *osrmv1alpha1.OSRMDeployment) (bool, error) {
	scName := dep.Spec.Storage.StorageClassName
	if err := r.StorageHandler.CheckServingStorageClass(ctx, scName); err != nil {
		switch {
		case errors.Is(err, storage.ErrStorageClassNotFound):
			r.failTerminal(dep, DeployReasonStorageClassNotFound, EventStorageClassNotFound,
				fmt.Sprintf("StorageClass %q not found", scName))
			return true, nil
		case errors.Is(err, storage.ErrStorageClassNotWFFC):
			// Snapshot-per-pod restores the dataset volume where each pod lands, so the
			// class must delay binding until the pod is scheduled; Immediate binding can
			// provision the restored disk in a zone the pod can never reach.
			r.failTerminal(dep, DeployReasonStorageClassMisconfigured, EventStorageClassMisconfigured,
				fmt.Sprintf("StorageClass %q must set volumeBindingMode: WaitForFirstConsumer for per-pod snapshot restores",
					scName))
			return true, nil
		}
		return false, err
	}

	return r.checkSnapshotClass(ctx, dep)
}

// checkSnapshotClass resolves the VolumeSnapshotClass the serving volumes restore
// through: the named class when spec.storage.snapshotClassName is set, otherwise the
// cluster default (the is-default-class annotation).
func (r *OSRMDeploymentReconciler) checkSnapshotClass(ctx context.Context,
	dep *osrmv1alpha1.OSRMDeployment) (bool, error) {
	err := r.SnapshotHandler.CheckSnapshotPrereqs(ctx, dep.Spec.Storage)
	switch {
	case err == nil:
		return false, nil
	case errors.Is(err, snapshot.ErrSnapshotAPIMissing):
		r.failTerminal(dep, DeployReasonSnapshotAPIMissing, EventSnapshotAPIMissing, snapshotAPIMissingMsg)
		return true, nil
	case errors.Is(err, snapshot.ErrSnapshotClassNotFound):
		msg := "No default VolumeSnapshotClass found; set spec.storage.snapshotClassName or annotate one with " +
			snapshot.DefaultSnapshotClassAnnotation
		if name := dep.Spec.Storage.SnapshotClassName; name != nil {
			msg = fmt.Sprintf("VolumeSnapshotClass %q not found", *name)
		}
		r.failTerminal(dep, DeployReasonSnapshotClassNotFound, EventSnapshotClassNotFound, msg)
		return true, nil
	}
	return false, err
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
