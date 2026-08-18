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

package snapshot

import (
	"context"
	"errors"
	"fmt"

	"github.com/juliorenner/osrm-operator/api/v1alpha1"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	"k8s.io/apimachinery/pkg/api/meta"
)

// DefaultSnapshotClassAnnotation marks the cluster's default VolumeSnapshotClass,
// used when spec.storage.snapshotClassName is unset.
const DefaultSnapshotClassAnnotation = "snapshot.storage.kubernetes.io/is-default-class"

// ErrSnapshotAPIMissing means the snapshot.storage.k8s.io API group is not installed
// (no external-snapshotter CRDs); the controllers own the condition text.
var ErrSnapshotAPIMissing = errors.New("snapshot API not installed")

// CheckSnapshotPrereqs verifies the VolumeSnapshotClass the dataset snapshots through
// resolves: the named class when storage.snapshotClassName is set, otherwise the
// cluster default (the DefaultSnapshotClassAnnotation). A cluster without the
// snapshot API at all yields ErrSnapshotAPIMissing.
func (s *SnapshotHandler) CheckSnapshotPrereqs(ctx context.Context, spec v1alpha1.StorageSpec) error {
	if name := spec.SnapshotClassName; name != nil {
		exists, err := s.k8s.snapshotClassExists(ctx, *name)
		switch {
		case err == nil && exists:
			return nil
		case err == nil:
			return ErrSnapshotClassNotFound
		case meta.IsNoMatchError(err):
			return ErrSnapshotAPIMissing
		default:
			return fmt.Errorf("retrieving volume snapshot class: %w", err)
		}
	}

	classes := &snapshotv1.VolumeSnapshotClassList{}
	if err := s.k8s.client.List(ctx, classes); err != nil {
		if meta.IsNoMatchError(err) {
			return ErrSnapshotAPIMissing
		}
		return fmt.Errorf("listing volume snapshot classes: %w", err)
	}
	for i := range classes.Items {
		if classes.Items[i].Annotations[DefaultSnapshotClassAnnotation] == "true" {
			return nil
		}
	}
	return ErrSnapshotClassNotFound
}
