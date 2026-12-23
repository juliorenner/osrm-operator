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

package main

import "sigs.k8s.io/controller-runtime/pkg/cache"

// cacheOptionsForWatchNamespace scopes the manager's cache, and so its watches, to one
// namespace; an empty name keeps the default of every namespace. Cluster-scoped kinds
// (StorageClass, VolumeSnapshotClass) stay cluster-wide either way, which is why the
// Helm chart's namespaced mode keeps a small ClusterRole for them.
func cacheOptionsForWatchNamespace(watchNamespace string) cache.Options {
	if watchNamespace == "" {
		return cache.Options{}
	}
	return cache.Options{DefaultNamespaces: map[string]cache.Config{watchNamespace: {}}}
}
