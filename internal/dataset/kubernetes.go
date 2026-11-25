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

package dataset

import (
	"context"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type k8sHandler struct {
	client client.Client
	scheme *runtime.Scheme
}

func newK8sHandler(c client.Client, s *runtime.Scheme) *k8sHandler {
	return &k8sHandler{c, s}
}

func (k *k8sHandler) getDataset(ctx context.Context,
	key client.ObjectKey) (*osrmv1alpha1.OSRMDataset, bool, error) {
	ds := &osrmv1alpha1.OSRMDataset{}
	err := k.client.Get(ctx, key, ds)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return ds, true, nil
}

func (k *k8sHandler) createDataset(ctx context.Context, ds *osrmv1alpha1.OSRMDataset) error {
	return k.client.Create(ctx, ds)
}

// deleteDataset issues the delete preconditioned on ds's UID, which closes the
// verify-then-delete race: control was verified on the object the caller read, and
// a same-named dataset recreated after that read carries a different UID, so the
// API server refuses to delete it (Conflict). Both that Conflict and NotFound mean
// the object we verified no longer exists — nothing to do — so both collapse into
// success, keeping callers idempotent across retries. This is the idiom the serving
// autoscaler and disruption budget follow; the build PVC's delete is a plain delete
// by name with no read and no precondition.
func (k *k8sHandler) deleteDataset(ctx context.Context, ds *osrmv1alpha1.OSRMDataset) error {
	err := k.client.Delete(ctx, ds, client.Preconditions{UID: &ds.UID})
	if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
		return nil
	}
	return err
}

func (k *k8sHandler) listDatasets(ctx context.Context, namespace string,
	labels map[string]string) (*osrmv1alpha1.OSRMDatasetList, error) {
	list := &osrmv1alpha1.OSRMDatasetList{}
	if err := k.client.List(ctx, list, client.InNamespace(namespace), client.MatchingLabels(labels)); err != nil {
		return nil, err
	}
	return list, nil
}
