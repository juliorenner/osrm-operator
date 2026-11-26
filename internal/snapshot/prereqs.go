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

	"github.com/juliorenner/osrm-operator/api/v1alpha1"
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
		return s.k8s.requireSnapshotClass(ctx, *name)
	}
	return s.k8s.requireDefaultSnapshotClass(ctx)
}
