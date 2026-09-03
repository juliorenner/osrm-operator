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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ErrDatasetConflict means an OSRMDataset already exists at the deterministic target
// name but is not owned by this OSRMDeployment — the operator won't adopt a resource
// it doesn't control (mirrors ADR-0008's verify-before-adopt rule).
var ErrDatasetConflict = errors.New("dataset exists but is not owned by OSRMDeployment")

type Handler struct {
	k8s *k8sHandler
}

func New(c client.Client, s *runtime.Scheme) *Handler {
	return &Handler{newK8sHandler(c, s)}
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

// Reconcile gets or creates the OSRMDeployment's target OSRMDataset under its
// deterministic name: get-or-create is idempotent by construction, and a same-named
// dataset this deployment doesn't own is ErrDatasetConflict — never adoption.
func (h *Handler) Reconcile(ctx context.Context,
	dep *osrmv1alpha1.OSRMDeployment) (*osrmv1alpha1.OSRMDataset, error) {
	name := GetTargetDatasetName(dep)

	ds, exists, err := h.k8s.getDataset(ctx, client.ObjectKey{Name: name, Namespace: dep.Namespace})
	if err != nil {
		return nil, fmt.Errorf("retrieving dataset: %w", err)
	}
	if exists {
		if !metav1.IsControlledBy(ds, dep) {
			return nil, fmt.Errorf("%w: %s", ErrDatasetConflict, name)
		}
		return ds, nil
	}

	ds, err = BuildTargetDataset(dep, name, h.k8s.scheme)
	if err != nil {
		return nil, fmt.Errorf("building dataset: %w", err)
	}
	// AlreadyExists is the deterministic-name race collapsing into a no-op: another
	// reconcile created the same dataset first; the next pass reads it.
	if err := h.k8s.createDataset(ctx, ds); err != nil && !apierrors.IsAlreadyExists(err) {
		return nil, fmt.Errorf("creating dataset: %w", err)
	}
	return ds, nil
}
