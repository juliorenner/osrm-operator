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

package storage

import (
	"context"
	"errors"

	storagev1 "k8s.io/api/storage/v1"
)

// Prereq sentinels. The controllers own the condition reasons and messages (single
// setReady chokepoint, ADR-0001); handlers only report which prerequisite failed.
// ErrStorageClassNotWFFC maps to the deployment's pre-existing
// StorageClassMisconfigured reason — no new condition vocabulary.
var (
	// ErrStorageClassNotFound means the referenced StorageClass does not exist.
	ErrStorageClassNotFound = errors.New("storage class not found")
	// ErrStorageClassNotWFFC means the StorageClass exists but does not bind
	// WaitForFirstConsumer, which the snapshot-per-pod serving mode requires.
	ErrStorageClassNotWFFC = errors.New("storage class does not bind WaitForFirstConsumer")
)

// CheckBuildStorageClass verifies the build-time prerequisite the dataset's build PVC
// depends on: the referenced StorageClass exists. Any binding mode builds fine — WFFC
// is a requirement of the snapshot-per-pod *serving* mode, not of the dataset, so a
// standalone dataset on an Immediate class stays valid (proposal 0003).
func (s *StorageHandler) CheckBuildStorageClass(ctx context.Context, name string) error {
	_, err := s.k8s.getStorageClass(ctx, name)
	return err
}

// CheckServingStorageClass verifies the serving-mode prerequisites of snapshot-per-pod:
// the referenced StorageClass exists AND binds WaitForFirstConsumer. Snapshot-per-pod
// restores the dataset volume where each pod lands, so the class must delay binding
// until the pod is scheduled; Immediate binding can provision the restored disk in a
// zone the pod can never reach.
func (s *StorageHandler) CheckServingStorageClass(ctx context.Context, name string) error {
	sc, err := s.k8s.getStorageClass(ctx, name)
	if err != nil {
		return err
	}
	if sc.VolumeBindingMode == nil || *sc.VolumeBindingMode != storagev1.VolumeBindingWaitForFirstConsumer {
		return ErrStorageClassNotWFFC
	}
	return nil
}
