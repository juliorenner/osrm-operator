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
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	// datasetNameHashLen and maxDatasetNameLen implement proposal 0003
	// §Deterministic hash-based dataset naming: a 10-hex-char identity hash, and a
	// 53-char ceiling because the dataset name feeds a label value and the
	// "<name>-compile" Job name, whose binding limit is 63.
	datasetNameHashLen = 10
	maxDatasetNameLen  = 53
)

// GetTargetDatasetName returns the deterministic name of the OSRMDataset an
// OSRMDeployment builds and serves: "<deploymentName>-<hash>", where the hash is the
// first 10 hex chars of the SHA-256 of the identity tuple
// "region|profile|sourceDate|backendVersion" and the deployment name is truncated so
// the whole name stays within 53 characters (proposal 0003 §Deterministic hash-based
// dataset naming). Deterministic naming makes get-or-create idempotent — a duplicate
// create collapses into AlreadyExists instead of a second multi-hour compile.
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

// BuildTargetDataset constructs (without creating) the OSRMDataset the deployment
// wants built: spec.dataset mirrored into the dataset's spec, the shared storage
// config copied, controller-owned by the OSRMDeployment.
func BuildTargetDataset(dep *osrmv1alpha1.OSRMDeployment, name string,
	scheme *runtime.Scheme) (*osrmv1alpha1.OSRMDataset, error) {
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

	if err := controllerutil.SetControllerReference(dep, ds, scheme); err != nil {
		return nil, err
	}

	return ds, nil
}
