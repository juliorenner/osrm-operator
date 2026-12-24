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

// Package dataset owns the OSRMDeployment→OSRMDataset provisioning domain: getting or
// creating the deployment's target dataset under its deterministic hash name (ADR-0002
// handler shape; ADR-0008 get-then-create, never update).
package dataset

import (
	"context"
	"errors"
	"fmt"
	"slices"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/storage"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type DatasetHandler struct {
	k8s     *k8sHandler
	storage *storage.StorageHandler
}

func New(c client.Client, s *runtime.Scheme) *DatasetHandler {
	return &DatasetHandler{newK8sHandler(c, s), storage.New(c, s)}
}

// listOwned finds this OSRMDeployment's datasets by label, then re-checks each with
// IsControlledBy. A label can be faked by any client, so only that check may make
// a dataset eligible for serving or garbage collection (ADR-0008).
func (h *DatasetHandler) listOwned(ctx context.Context,
	dep *osrmv1alpha1.OSRMDeployment) ([]osrmv1alpha1.OSRMDataset, error) {
	list, err := h.k8s.listDatasets(ctx, dep.Namespace, osrmv1alpha1.DeploymentLabels(dep.Name))
	if err != nil {
		return nil, fmt.Errorf("listing datasets labeled for OSRMDeployment %q: %w", dep.Name, err)
	}

	owned := make([]osrmv1alpha1.OSRMDataset, 0, len(list.Items))
	for _, ds := range list.Items {
		if metav1.IsControlledBy(&ds, dep) {
			owned = append(owned, ds)
		}
	}
	return owned, nil
}

// deleteOwned removes one dataset this OSRMDeployment owns. The IsControlledBy check
// guards a caller that passes a dataset it did not get from listOwned, which already
// filters by that same check; what closes the verify-then-delete race is the UID
// precondition, so a dataset recreated under the same name cannot be deleted by
// mistake. An already-gone dataset counts as success, so retries are safe. The
// compile Job and VolumeSnapshot cascade with it through owner references (ADR-0009).
func (h *DatasetHandler) deleteOwned(ctx context.Context, dep *osrmv1alpha1.OSRMDeployment,
	ds *osrmv1alpha1.OSRMDataset) error {
	if !metav1.IsControlledBy(ds, dep) {
		return fmt.Errorf("refusing to delete dataset %q: not controlled by OSRMDeployment %q",
			ds.Name, dep.Name)
	}
	if err := h.k8s.deleteDataset(ctx, ds); err != nil {
		return fmt.Errorf("deleting dataset %q: %w", ds.Name, err)
	}
	return nil
}

// TargetPhase is the state of the OSRMDeployment's target dataset, derived by
// Reconcile the way compiler.JobPhase is derived from a Job. The first three phases
// mean no dataset of ours exists to serve; the last three describe the one that does.
type TargetPhase string

const (
	// TargetStorageClassNotFound: the referenced StorageClass does not exist. Nothing
	// is created — a dataset that cannot be served is not worth a multi-hour build.
	TargetStorageClassNotFound TargetPhase = "StorageClassNotFound"
	// TargetStorageClassMisconfigured: the StorageClass exists but does not bind
	// WaitForFirstConsumer, which per-pod snapshot restores need. Nothing is created.
	TargetStorageClassMisconfigured TargetPhase = "StorageClassMisconfigured"
	// TargetConflict: a dataset already exists under the target's name and is not
	// controlled by this OSRMDeployment. It is never adopted (ADR-0008).
	TargetConflict TargetPhase = "Conflict"
	// TargetBuilding: the target exists (created now or earlier) and is not built yet.
	TargetBuilding TargetPhase = "Building"
	// TargetFailed: the target's build failed terminally (ADR-0003: recovery is a spec
	// edit that mints a new dataset).
	TargetFailed TargetPhase = "Failed"
	// TargetReady: the target is built and can be served.
	TargetReady TargetPhase = "Ready"
)

// TargetOutcome is what Reconcile reports about the target dataset.
type TargetOutcome struct {
	Phase TargetPhase
	// Dataset is the target when it exists and is ours (Building, Failed, Ready);
	// nil for the other phases.
	Dataset *osrmv1alpha1.OSRMDataset
	// ReadyCondition is the dataset's own Ready condition, so a caller can relay its
	// reason and message; nil until the dataset controller first writes it.
	ReadyCondition *metav1.Condition
}

// Servable returns the target when it can be served this pass, and nil otherwise.
func (o TargetOutcome) Servable() *osrmv1alpha1.OSRMDataset {
	if o.Phase == TargetReady {
		return o.Dataset
	}
	return nil
}

// Reconcile checks the serving StorageClass before creating anything, so a dataset
// that could never be served is never built (the check itself lives in the storage
// package, ADR-0002). Then it gets or creates the target dataset under its
// deterministic name. A same-named dataset we do not own is a conflict, never an
// adoption.
func (h *DatasetHandler) Reconcile(ctx context.Context, dep *osrmv1alpha1.OSRMDeployment) (TargetOutcome, error) {
	if EffectiveSourceDate(dep) == "" {
		return TargetOutcome{}, fmt.Errorf("dataset for %q: no effective source date", dep.Name)
	}
	scName := dep.Spec.Storage.StorageClassName
	err := h.storage.CheckServingStorageClass(ctx, scName)
	switch {
	case errors.Is(err, storage.ErrStorageClassNotFound):
		return TargetOutcome{Phase: TargetStorageClassNotFound}, nil
	case errors.Is(err, storage.ErrStorageClassNotWFFC):
		return TargetOutcome{Phase: TargetStorageClassMisconfigured}, nil
	case err != nil:
		return TargetOutcome{}, fmt.Errorf("checking storage class %q: %w", scName, err)
	}

	name := GetTargetDatasetName(dep)
	ds, exists, err := h.k8s.getDataset(ctx, client.ObjectKey{Name: name, Namespace: dep.Namespace})
	if err != nil {
		return TargetOutcome{}, fmt.Errorf("retrieving dataset: %w", err)
	}
	if exists {
		if !metav1.IsControlledBy(ds, dep) {
			return TargetOutcome{Phase: TargetConflict}, nil
		}
		return targetOutcomeOf(ds), nil
	}

	ds, err = BuildTargetDataset(dep, name, h.k8s.scheme)
	if err != nil {
		return TargetOutcome{}, fmt.Errorf("building dataset: %w", err)
	}
	// AlreadyExists is the deterministic-name race collapsing into a no-op: another
	// reconcile created the same dataset first; the next pass reads it.
	if err := h.k8s.createDataset(ctx, ds); err != nil && !apierrors.IsAlreadyExists(err) {
		return TargetOutcome{}, fmt.Errorf("creating dataset: %w", err)
	}
	return TargetOutcome{Phase: TargetBuilding, Dataset: ds}, nil
}

// targetOutcomeOf classifies an existing, owned target by its build phase.
func targetOutcomeOf(ds *osrmv1alpha1.OSRMDataset) TargetOutcome {
	ready := meta.FindStatusCondition(ds.Status.Conditions, string(osrmv1alpha1.ConditionReady))
	out := TargetOutcome{Phase: TargetBuilding, Dataset: ds, ReadyCondition: ready}
	switch BuildPhaseOf(ds) {
	case BuildSucceeded:
		out.Phase = TargetReady
	case BuildFailed:
		out.Phase = TargetFailed
	}
	return out
}

// BuildPhase is the state of an OSRMDataset's build, derived from the dataset's own
// conditions the way the compiler package derives JobPhase from a Job's.
type BuildPhase string

const (
	// BuildRunning means the compile pipeline is still running: neither built nor
	// terminally failed.
	BuildRunning BuildPhase = "Building"
	// BuildSucceeded means Ready=True: the dataset's VolumeSnapshot is durable and
	// the dataset can be served.
	BuildSucceeded BuildPhase = "Succeeded"
	// BuildFailed means Finished=True without Ready: a terminal failure the dataset
	// controller will not retry. Recovery is a new dataset identity (ADR-0003).
	BuildFailed BuildPhase = "Failed"
)

// BuildPhaseOf classifies ds by its conditions.
func BuildPhaseOf(ds *osrmv1alpha1.OSRMDataset) BuildPhase {
	switch {
	case meta.IsStatusConditionTrue(ds.Status.Conditions, string(osrmv1alpha1.ConditionReady)):
		return BuildSucceeded
	case meta.IsStatusConditionTrue(ds.Status.Conditions, string(osrmv1alpha1.ConditionFinished)):
		return BuildFailed
	default:
		return BuildRunning
	}
}

// SupersededDatasets selects the owned datasets an OSRMDeployment no longer needs.
// The target, the datasets in use (the served one and the one the live pod template
// restores from) and the datasets kept in history are never selected. Beyond that,
// two rules:
//
//  1. A dataset that is not built and not the target goes on any pass. An unfinished
//     one is a superseded build: its compile Job is burning compute for a dataset
//     nobody will serve, and it has never had serving pods, because the pod template
//     only repoints to a dataset once it is built. A failed one is a tombstone that
//     would otherwise pile up, one per failed scheduled upgrade; the failed target
//     itself stays until the target moves on, so the user can inspect it.
//  2. A built dataset is selected only once othersReleased: no pod can still
//     restore from it. The caller observed a complete rollout of the target, so
//     every replica runs the current template, or a serving Deployment at 0
//     replicas, whose template's dataset is in use. Until then
//     a failed swap's target and a target the spec moved off stay put.
func SupersededDatasets(owned []osrmv1alpha1.OSRMDataset, targetName string, inUse []string,
	othersReleased bool, kept []osrmv1alpha1.PreviousDataset) []*osrmv1alpha1.OSRMDataset {
	var superseded []*osrmv1alpha1.OSRMDataset
	for i := range owned {
		ds := &owned[i]
		if ds.Name == targetName || slices.Contains(inUse, ds.Name) || inHistory(kept, ds.Name) {
			continue
		}
		if BuildPhaseOf(ds) == BuildSucceeded && !othersReleased {
			continue
		}
		superseded = append(superseded, ds)
	}
	return superseded
}

// GarbageOutcome is what CollectGarbage did: the datasets it deleted, and the history
// it kept, which is what status.history should say, even when a delete failed.
type GarbageOutcome struct {
	Deleted []*osrmv1alpha1.OSRMDataset
	History []osrmv1alpha1.PreviousDataset
}

// CollectGarbage lists the datasets this OSRMDeployment owns, keeps the ones its
// history still holds (KeptHistory), the served one and restoring (the one the live
// pod template restores from), deletes the ones SupersededDatasets selects and
// returns them, stopping at the first failure so the caller can back off and retry —
// the datasets deleted before the failure are still returned. When the list itself
// fails nothing is known, so the history returned is the one status already holds.
// Each delete cascades the dataset's compile Job and VolumeSnapshot through owner
// references (ADR-0009). Like the other domain handlers it does not log; the
// controller narrates.
func (h *DatasetHandler) CollectGarbage(ctx context.Context, dep *osrmv1alpha1.OSRMDeployment,
	restoring string, othersReleased bool) (GarbageOutcome, error) {
	owned, err := h.listOwned(ctx, dep)
	if err != nil {
		return GarbageOutcome{History: dep.Status.History}, err
	}
	outcome := GarbageOutcome{History: KeptHistory(dep.Status.History, owned, dep.Spec.History.LimitOrDefault())}
	inUse := []string{dep.Status.Served.Dataset, restoring}
	for _, ds := range SupersededDatasets(owned, GetTargetDatasetName(dep), inUse, othersReleased, outcome.History) {
		if err := h.deleteOwned(ctx, dep, ds); err != nil {
			return outcome, fmt.Errorf("garbage-collecting dataset %q: %w", ds.Name, err)
		}
		outcome.Deleted = append(outcome.Deleted, ds)
	}
	return outcome, nil
}
