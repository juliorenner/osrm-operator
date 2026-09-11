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

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/storage"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type Handler struct {
	k8s     *k8sHandler
	storage *storage.StorageHandler
}

func New(c client.Client, s *runtime.Scheme) *Handler {
	return &Handler{newK8sHandler(c, s), storage.New(c, s)}
}

// ListOwned returns the OSRMDatasets this OSRMDeployment controller-owns: selected by
// the deployment label its creations are stamped with (see BuildTargetDataset), then
// verified with IsControlledBy — a label alone is client-forgeable and must never make
// a foreign dataset eligible for serving or garbage collection (ADR-0008's
// verify-before-adopt rule).
func (h *Handler) ListOwned(ctx context.Context,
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

// Delete removes an owned OSRMDataset — the garbage-collection primitive for
// superseded dataset generations. Control is re-verified immediately before the
// delete: a label alone is client-forgeable, and a dataset this OSRMDeployment does
// not control must never be deleted no matter how it is labeled. The delete itself
// is UID-preconditioned, so a same-named dataset recreated after that verification
// can never be deleted in its place. Idempotent: an already-deleted (or recreated)
// dataset is success, so reconcile retries are safe. The dataset's compile Job and
// VolumeSnapshot cascade with it via owner references — no finalizers (ADR-0009).
func (h *Handler) Delete(ctx context.Context, dep *osrmv1alpha1.OSRMDeployment,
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
	// TargetStorageClassNotWFFC: the StorageClass exists but does not bind
	// WaitForFirstConsumer, which per-pod snapshot restores need. Nothing is created.
	TargetStorageClassNotWFFC TargetPhase = "StorageClassNotWFFC"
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
	// Ready is the dataset's own Ready condition, so a caller can relay its reason
	// and message; nil until the dataset controller first writes it.
	Ready *metav1.Condition
}

// Servable returns the target when it can be served this pass, and nil otherwise.
func (o TargetOutcome) Servable() *osrmv1alpha1.OSRMDataset {
	if o.Phase == TargetReady {
		return o.Dataset
	}
	return nil
}

// Reconcile drives the OSRMDeployment's target dataset: the serving storage
// prerequisite first, then get-or-create under the deterministic name, then the
// build phase. Get-or-create is idempotent by construction; a same-named dataset this
// deployment does not own is a conflict, never an adoption. The prerequisite is
// checked here, before anything is created, so a dataset that could never be served
// is never built; the check itself lives with the storage package (ADR-0002).
func (h *Handler) Reconcile(ctx context.Context, dep *osrmv1alpha1.OSRMDeployment) (TargetOutcome, error) {
	scName := dep.Spec.Storage.StorageClassName
	err := h.storage.CheckServingStorageClass(ctx, scName)
	switch {
	case errors.Is(err, storage.ErrStorageClassNotFound):
		return TargetOutcome{Phase: TargetStorageClassNotFound}, nil
	case errors.Is(err, storage.ErrStorageClassNotWFFC):
		return TargetOutcome{Phase: TargetStorageClassNotWFFC}, nil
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
	phase, ready := BuildPhaseOf(ds)
	out := TargetOutcome{Phase: TargetBuilding, Dataset: ds, Ready: ready}
	switch phase {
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
	// Building means the compile pipeline is still running: neither built nor
	// terminally failed.
	Building BuildPhase = "Building"
	// BuildSucceeded means Ready=True: the dataset's VolumeSnapshot is durable and
	// the dataset can be served.
	BuildSucceeded BuildPhase = "Succeeded"
	// BuildFailed means Finished=True without Ready: a terminal failure the dataset
	// controller will not retry. Recovery is a new dataset identity (ADR-0003).
	BuildFailed BuildPhase = "Failed"
)

// BuildPhaseOf classifies ds by its conditions. It also returns the dataset's Ready
// condition (nil until the dataset controller first writes it) so a caller can relay
// the dataset's own reason and message instead of inventing one.
func BuildPhaseOf(ds *osrmv1alpha1.OSRMDataset) (BuildPhase, *metav1.Condition) {
	ready := meta.FindStatusCondition(ds.Status.Conditions, string(osrmv1alpha1.ConditionReady))
	switch {
	case ready != nil && ready.Status == metav1.ConditionTrue:
		return BuildSucceeded, ready
	case meta.IsStatusConditionTrue(ds.Status.Conditions, string(osrmv1alpha1.ConditionFinished)):
		return BuildFailed, ready
	default:
		return Building, ready
	}
}

// SupersededDatasets selects the owned datasets an OSRMDeployment no longer needs.
// The target is never selected. Beyond that, two rules:
//
//  1. An unfinished dataset that is not the target is a superseded build. Its compile
//     Job is burning compute for a dataset nobody will serve, and it has never had
//     serving pods — the pod template only repoints to a dataset once it is built —
//     so it is always safe to delete. This keeps at most one dataset in flight per
//     deployment, and fires on the pass where the target moved.
//  2. Everything else is selected only once targetServed: the caller observed a
//     complete rollout of the target, so every replica runs the current template and
//     no pod can still restore from another dataset. Until then the served dataset, a
//     failed swap's target, and a terminal tombstone the user may want to inspect all
//     stay put.
//
// Terminally failed datasets are deliberately not caught by rule 1: their Job is
// already dead, so there is no compute to reclaim, and the recovery path asks the
// user to look at them.
func SupersededDatasets(owned []osrmv1alpha1.OSRMDataset, targetName string,
	targetServed bool) []*osrmv1alpha1.OSRMDataset {
	var superseded []*osrmv1alpha1.OSRMDataset
	for i := range owned {
		ds := &owned[i]
		if ds.Name == targetName {
			continue
		}
		finished := meta.IsStatusConditionTrue(ds.Status.Conditions, string(osrmv1alpha1.ConditionFinished))
		if finished && !targetServed {
			continue
		}
		superseded = append(superseded, ds)
	}
	return superseded
}

// CollectGarbage lists the datasets this OSRMDeployment owns, deletes the ones
// SupersededDatasets selects and returns them, stopping at the first failure so the
// caller can back off and retry — the datasets deleted before the failure are still
// returned. Each delete cascades the dataset's compile Job and VolumeSnapshot through
// owner references (ADR-0009). Like the other domain handlers it does not log; the
// controller narrates.
func (h *Handler) CollectGarbage(ctx context.Context, dep *osrmv1alpha1.OSRMDeployment,
	targetServed bool) (deleted []*osrmv1alpha1.OSRMDataset, err error) {
	owned, err := h.ListOwned(ctx, dep)
	if err != nil {
		return nil, err
	}
	for _, ds := range SupersededDatasets(owned, GetTargetDatasetName(dep), targetServed) {
		if err := h.Delete(ctx, dep, ds); err != nil {
			return deleted, fmt.Errorf("garbage-collecting dataset %q: %w", ds.Name, err)
		}
		deleted = append(deleted, ds)
	}
	return deleted, nil
}
