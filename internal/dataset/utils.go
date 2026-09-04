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
	"maps"
	"slices"
	"strconv"
	"strings"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	// datasetNameHashLen and maxDatasetNameLen bound the deterministic dataset name:
	// a 10-hex-char identity hash, and a 53-char ceiling because the dataset name
	// feeds a label value and the "<name>-compile" Job name, whose binding limit
	// is 63.
	datasetNameHashLen = 10
	maxDatasetNameLen  = 53
)

// GetTargetDatasetName returns the deterministic name of the OSRMDataset an
// OSRMDeployment builds and serves: "<deploymentName>-<hash>", where the hash is the
// first 10 hex chars of the SHA-256 of the identity tuple
// "region|profile|sourceDate|backendVersion" plus the canonical encoding of the
// spec.dataset scheduling pair, and the deployment name is truncated so the whole
// name stays within 53 characters. Deterministic naming makes get-or-create
// idempotent — a duplicate create collapses into AlreadyExists instead of a second
// multi-hour compile.
func GetTargetDatasetName(dep *osrmv1alpha1.OSRMDeployment) string {
	d := dep.Spec.Dataset
	sum := sha256.Sum256(fmt.Appendf(nil, "%s|%s|%s|%s%s",
		d.Region, d.Profile, d.SourceDate, d.BackendVersion, schedulingIdentity(d)))
	hash := hex.EncodeToString(sum[:])[:datasetNameHashLen]

	name := dep.Name
	if maxPrefix := maxDatasetNameLen - datasetNameHashLen - 1; len(name) > maxPrefix {
		// Trim any trailing hyphens the cut leaves behind so the name never carries "--".
		name = strings.TrimRight(name[:maxPrefix], "-")
	}
	return name + "-" + hash
}

// schedulingIdentity is the canonical hash-input suffix for the spec.dataset
// scheduling pair — part of the dataset identity, so a scheduling edit mints a new
// dataset. Canonical means one byte sequence per content: nodeSelector keys are
// sorted (map iteration order must not move the hash), tolerations stay in user
// order, and — load-bearing for upgrades — empty fields contribute NOTHING, so a
// deployment without scheduling keeps the byte-identical name the pre-scheduling
// algorithm produced instead of re-minting (and rebuilding) every existing dataset
// when the operator upgrades. Every string component is Go-quoted (%q) to keep
// the encoding injective: a delimiter byte inside a component stays inside its
// quotes instead of impersonating a field or entry boundary, so distinct content
// can never collide into one name. Reordering semantically-equal tolerations does
// change the hash — an accepted edge, not defended.
func schedulingIdentity(d osrmv1alpha1.DatasetSpec) string {
	var b strings.Builder
	if len(d.NodeSelector) > 0 {
		b.WriteString("|nodeSelector:")
		for i, k := range slices.Sorted(maps.Keys(d.NodeSelector)) {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, "%q=%q", k, d.NodeSelector[k])
		}
	}
	if len(d.Tolerations) > 0 {
		b.WriteString("|tolerations:")
		for i, tol := range d.Tolerations {
			if i > 0 {
				b.WriteByte(',')
			}
			seconds := ""
			if tol.TolerationSeconds != nil {
				seconds = strconv.FormatInt(*tol.TolerationSeconds, 10)
			}
			// The unquoted seconds tail is still unambiguous: decimal-or-empty,
			// closed by the entry separator or the string end.
			fmt.Fprintf(&b, "%q/%q/%q/%q/%s",
				tol.Key, string(tol.Operator), tol.Value, string(tol.Effect), seconds)
		}
	}
	return b.String()
}

// BuildTargetDataset constructs (without creating) the OSRMDataset the deployment
// wants built: spec.dataset mirrored into the dataset's spec (scheduling pair
// included), the shared storage config copied, controller-owned by the
// OSRMDeployment.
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
			NodeSelector:   dep.Spec.Dataset.NodeSelector,
			Tolerations:    dep.Spec.Dataset.Tolerations,
			Storage:        dep.Spec.Storage,
		},
	}

	if err := controllerutil.SetControllerReference(dep, ds, scheme); err != nil {
		return nil, err
	}

	return ds, nil
}
