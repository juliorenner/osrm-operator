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

package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
)

// The OSRMDeployment's admission behaviour — defaulting, the validation rules and
// the scale subresource — needs a real API server, so it lives in the envtest suite
// beside the controller specs.
var _ = Describe("OSRMDeployment Controller", func() {
	Context("API validation", func() {
		ctx := context.Background()

		It("should accept a valid resource", func() {
			deployment := newDeployment("valid-name")
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
		})

		It("should reject a metadata.name longer than 53 characters", func() {
			// 54 chars: still a valid DNS subdomain, but over the cap that keeps
			// child resource names and label values within their limits.
			deployment := newDeployment(strings.Repeat("a", 54))
			err := k8sClient.Create(ctx, deployment)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("metadata.name must be at most 53 characters"))
		})

		It("should reject an empty backendVersion", func() {
			deployment := newDeployment("empty-backend-version")
			deployment.Spec.Dataset.BackendVersion = ""
			err := k8sClient.Create(ctx, deployment)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("backendVersion"))
		})

		It("should reject a malformed backendVersion", func() {
			deployment := newDeployment("malformed-backend-version")
			deployment.Spec.Dataset.BackendVersion = "bad tag!"
			err := k8sClient.Create(ctx, deployment)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("backendVersion"))
		})

		It("should reject updating spec.dataset.region", func() {
			deployment := newDeployment("immutable-region")
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			})

			deployment.Spec.Dataset.Region = "europe/andorra"
			err := k8sClient.Update(ctx, deployment)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec.dataset.region is immutable"))
		})

		It("should reject updating spec.dataset.profile", func() {
			deployment := newDeployment("immutable-profile")
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			})

			deployment.Spec.Dataset.Profile = "bicycle"
			err := k8sClient.Update(ctx, deployment)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec.dataset.profile is immutable"))
		})

		It("should accept updating spec.dataset.sourceDate", func() {
			deployment := newDeployment("mutable-source-date")
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			})

			deployment.Spec.Dataset.SourceDate = "260801"
			Expect(k8sClient.Update(ctx, deployment)).To(Succeed())
		})

		It("should reject an unknown algorithm or loadMode", func() {
			deployment := newDeployment("bad-algorithm")
			deployment.Spec.Dataset.Algorithm = "dijkstra"
			err := k8sClient.Create(ctx, deployment)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("algorithm"))

			deployment = newDeployment("bad-load-mode")
			deployment.Spec.Serving.LoadMode = "sharedMemory"
			err = k8sClient.Create(ctx, deployment)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("loadMode"))
		})

		It("should default algorithm to ch and loadMode to heap", func() {
			deployment := newDeployment("defaulted-serving-model")
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			})

			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: deployment.Name, Namespace: deployment.Namespace},
				deployment)).To(Succeed())
			Expect(deployment.Spec.Dataset.Algorithm).To(Equal(osrmv1alpha1.AlgorithmCH))
			Expect(deployment.Spec.Serving.LoadMode).To(Equal(osrmv1alpha1.LoadModeHeap))
		})

		It("should default spec.history.limit to 1", func() {
			deployment := newDeployment("defaulted-history")
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			})

			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: deployment.Name, Namespace: deployment.Namespace},
				deployment)).To(Succeed())
			Expect(deployment.Spec.History.Limit).To(HaveValue(BeEquivalentTo(osrmv1alpha1.DefaultHistoryLimit)))
		})

		It("should accept a history limit from 0 to 3 and reject one outside it", func() {
			for _, limit := range []int32{-1, 4} {
				deployment := newDeployment(fmt.Sprintf("bad-history-%d", limit+1))
				deployment.Spec.History.Limit = ptr.To(limit)
				err := k8sClient.Create(ctx, deployment)
				Expect(err).To(HaveOccurred(), "limit %d", limit)
				Expect(err.Error()).To(ContainSubstring("spec.history.limit"))
			}

			deployment := newDeployment("history-limit-edit")
			deployment.Spec.History.Limit = ptr.To[int32](0)
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			})
			deployment.Spec.History.Limit = ptr.To[int32](3)
			Expect(k8sClient.Update(ctx, deployment)).To(Succeed())
		})

		It("should default spec.swapRetry to three retries six hours apart", func() {
			deployment := newDeployment("defaulted-swap-retry")
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			})

			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: deployment.Name, Namespace: deployment.Namespace},
				deployment)).To(Succeed())
			Expect(deployment.Spec.SwapRetry.Limit).To(HaveValue(BeEquivalentTo(osrmv1alpha1.DefaultSwapRetryLimit)))
			Expect(deployment.Spec.SwapRetry.Interval).To(HaveValue(Equal(
				metav1.Duration{Duration: osrmv1alpha1.DefaultSwapRetryInterval})))
		})

		It("should accept a swap retry limit from 0 to 10 and reject one outside it", func() {
			for _, limit := range []int32{-1, 11} {
				deployment := newDeployment(fmt.Sprintf("bad-retry-limit-%d", limit+1))
				deployment.Spec.SwapRetry.Limit = ptr.To(limit)
				err := k8sClient.Create(ctx, deployment)
				Expect(err).To(HaveOccurred(), "limit %d", limit)
				Expect(err.Error()).To(ContainSubstring("spec.swapRetry.limit"))
			}
			for _, limit := range []int32{0, 10} {
				deployment := newDeployment(fmt.Sprintf("retry-limit-%d", limit))
				deployment.Spec.SwapRetry.Limit = ptr.To(limit)
				Expect(k8sClient.Create(ctx, deployment)).To(Succeed(), "limit %d", limit)
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			}
		})

		It("should accept a swap retry interval from 1m to 168h and reject one outside it", func() {
			for i, interval := range []time.Duration{30 * time.Second, 0, 169 * time.Hour} {
				deployment := newDeployment(fmt.Sprintf("bad-retry-interval-%d", i))
				deployment.Spec.SwapRetry.Interval = &metav1.Duration{Duration: interval}
				err := k8sClient.Create(ctx, deployment)
				Expect(err).To(HaveOccurred(), "interval %v", interval)
				Expect(err.Error()).To(ContainSubstring("spec.swapRetry.interval must be between 1m and 168h"))
			}
			for i, interval := range []time.Duration{time.Minute, 90 * time.Minute, 168 * time.Hour} {
				deployment := newDeployment(fmt.Sprintf("retry-interval-%d", i))
				deployment.Spec.SwapRetry.Interval = &metav1.Duration{Duration: interval}
				Expect(k8sClient.Create(ctx, deployment)).To(Succeed(), "interval %v", interval)
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			}
		})

		It("should accept each probe field from its minimum to its maximum and reject one outside it", func() {
			type setter func(p *osrmv1alpha1.ServingProbeSpec, v int32)
			fields := []struct {
				name     string
				set      setter
				min, max int32
			}{
				{"periodSeconds", func(p *osrmv1alpha1.ServingProbeSpec, v int32) { p.PeriodSeconds = &v }, 1, 300},
				{"timeoutSeconds", func(p *osrmv1alpha1.ServingProbeSpec, v int32) { p.TimeoutSeconds = &v }, 1, 300},
				{"failureThreshold", func(p *osrmv1alpha1.ServingProbeSpec, v int32) { p.FailureThreshold = &v }, 1, 43200},
			}
			// Readiness and liveness: the startup probe has its own 24-hour rule below.
			probes := []struct {
				name string
				of   func(d *osrmv1alpha1.OSRMDeployment) **osrmv1alpha1.ServingProbeSpec
			}{
				{"readiness", func(d *osrmv1alpha1.OSRMDeployment) **osrmv1alpha1.ServingProbeSpec {
					return &d.Spec.Serving.Probes.Readiness
				}},
				{"liveness", func(d *osrmv1alpha1.OSRMDeployment) **osrmv1alpha1.ServingProbeSpec {
					return &d.Spec.Serving.Probes.Liveness
				}},
			}
			for _, probe := range probes {
				for _, f := range fields {
					for _, row := range []struct {
						value    int32
						accepted bool
					}{{f.min - 1, false}, {f.min, true}, {f.max, true}, {f.max + 1, false}} {
						deployment := newDeployment(fmt.Sprintf("probe-%s-%s-%d",
							probe.name, strings.ToLower(f.name), row.value))
						spec := &osrmv1alpha1.ServingProbeSpec{}
						f.set(spec, row.value)
						*probe.of(deployment) = spec
						err := k8sClient.Create(ctx, deployment)
						if row.accepted {
							Expect(err).NotTo(HaveOccurred(), "%s.%s %d", probe.name, f.name, row.value)
							Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
							continue
						}
						Expect(err).To(HaveOccurred(), "%s.%s %d", probe.name, f.name, row.value)
						Expect(err.Error()).To(ContainSubstring(
							"spec.serving.probes." + probe.name + "." + f.name))
					}
				}
			}
		})

		It("should bound the startup checks to 24 hours, counting an unset field as its default", func() {
			// The defaults counted here are pinned to the operator's by
			// TestStartupWindowRuleRepeatsTheDefaults in internal/serving.
			for i, row := range []struct {
				startup  *osrmv1alpha1.ServingProbeSpec
				accepted bool
			}{
				{&osrmv1alpha1.ServingProbeSpec{FailureThreshold: ptr.To[int32](43200)}, true},  // 2 x 43200
				{&osrmv1alpha1.ServingProbeSpec{FailureThreshold: ptr.To[int32](43201)}, false}, // 2 x 43201
				{&osrmv1alpha1.ServingProbeSpec{PeriodSeconds: ptr.To[int32](192)}, true},       // 192 x 450
				{&osrmv1alpha1.ServingProbeSpec{PeriodSeconds: ptr.To[int32](193)}, false},      // 193 x 450
				{&osrmv1alpha1.ServingProbeSpec{TimeoutSeconds: ptr.To[int32](192)}, true},      // 192 x 450
				{&osrmv1alpha1.ServingProbeSpec{TimeoutSeconds: ptr.To[int32](193)}, false},     // 193 x 450
				{&osrmv1alpha1.ServingProbeSpec{PeriodSeconds: ptr.To[int32](60),
					FailureThreshold: ptr.To[int32](1440)}, true}, // 86400
				{&osrmv1alpha1.ServingProbeSpec{PeriodSeconds: ptr.To[int32](60),
					FailureThreshold: ptr.To[int32](1441)}, false}, // 86460
				{&osrmv1alpha1.ServingProbeSpec{}, true}, // 2 x 450
			} {
				deployment := newDeployment(fmt.Sprintf("startup-window-%d", i))
				deployment.Spec.Serving.Probes.Startup = row.startup
				err := k8sClient.Create(ctx, deployment)
				if row.accepted {
					Expect(err).NotTo(HaveOccurred(), "startup %+v", *row.startup)
					Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
					continue
				}
				Expect(err).To(HaveOccurred(), "startup %+v", *row.startup)
				Expect(err.Error()).To(ContainSubstring("spec.serving.probes.startup: Invalid value"))
				Expect(err.Error()).To(ContainSubstring(
					"the longer of periodSeconds and timeoutSeconds, times failureThreshold, must be at most 86400"))
			}
		})

		It("should accept an empty probes object", func() {
			// ServingSpec.Probes is a struct, so the client always sends probes: {}.
			deployment := newDeployment("empty-probes")
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
		})

		It("should accept a probe timeout above its period, as Kubernetes does", func() {
			deployment := newDeployment("probe-timeout-above-period")
			deployment.Spec.Serving.Probes.Liveness = &osrmv1alpha1.ServingProbeSpec{
				PeriodSeconds: ptr.To[int32](5), TimeoutSeconds: ptr.To[int32](10)}
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
		})

		It("should accept editing spec.serving.probes", func() {
			deployment := newDeployment("mutable-probes")
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			})
			deployment.Spec.Serving.Probes.Startup = &osrmv1alpha1.ServingProbeSpec{FailureThreshold: ptr.To[int32](1200)}
			Expect(k8sClient.Update(ctx, deployment)).To(Succeed())
		})

		It("should accept updating spec.dataset.algorithm and spec.serving.loadMode", func() {
			// Both are edits, not identity: the algorithm rebuilds and swaps, the
			// load mode rolls in place — neither needs a recreate.
			deployment := newDeployment("mutable-serving-model")
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			})

			deployment.Spec.Dataset.Algorithm = osrmv1alpha1.AlgorithmMLD
			deployment.Spec.Serving.LoadMode = osrmv1alpha1.LoadModeMmap
			Expect(k8sClient.Update(ctx, deployment)).To(Succeed())
		})

		It("should reject an extra flag the operator sets or relies on, or the start of one", func() {
			// osrm-routed reads the start of a flag name as that flag, so
			// "thread" and "algo" are rejected like the full names. Each managed
			// name is listed whole and by a start of it. memory_file has no
			// whole-name row: its underscore fails the name pattern first.
			const (
				useThreads    = "set spec.serving.args.threads instead"
				useTableSize  = "set spec.serving.args.maxTableSize instead"
				useAlgorithm  = "set spec.dataset.algorithm"
				useLoadMode   = "set spec.serving.loadMode"
				ownCopy       = "each serving pod loads its own copy of the dataset"
				keepDefaults  = "the Service and the probes rely on their defaults"
				operatorsPath = "the operator sets the dataset path"
				stopsOSRM     = "they stop osrm-routed before it serves"
			)
			for _, tc := range []struct{ name, message string }{
				{"threads", useThreads},
				{"thread", useThreads},
				{"t", useThreads},
				// The other limit flags share "max-" and "max-t", so only a start
				// from "max-ta" on reads as max-table-size alone.
				{"max-table-size", useTableSize},
				{"max-table", useTableSize},
				{"max-ta", useTableSize},
				{"algorithm", useAlgorithm},
				{"algo", useAlgorithm},
				{"mmap", useLoadMode},
				{"mm", useLoadMode},
				{"memory", useLoadMode},
				{"shared-memory", ownCopy},
				{"shared", ownCopy},
				{"dataset-name", ownCopy},
				{"dataset", ownCopy},
				{"port", keepDefaults},
				{"po", keepDefaults},
				{"ip", keepDefaults},
				{"i", keepDefaults},
				{"base", operatorsPath},
				{"ba", operatorsPath},
				{"trial", stopsOSRM},
				{"tri", stopsOSRM},
				{"help", stopsOSRM},
				{"he", stopsOSRM},
				{"version", stopsOSRM},
				{"vers", stopsOSRM},
			} {
				deployment := newDeployment("managed-extra-arg")
				deployment.Spec.Serving.Args.Extra = []osrmv1alpha1.ServingExtraArg{{Name: tc.name, Value: "1"}}
				err := k8sClient.Create(ctx, deployment)
				Expect(err).To(HaveOccurred(), "extra name %q should be rejected", tc.name)
				Expect(err.Error()).To(ContainSubstring(tc.message), tc.name)
			}
		})

		It("should reject a malformed extra flag", func() {
			tooMany := make([]osrmv1alpha1.ServingExtraArg, 33)
			for i := range tooMany {
				tooMany[i] = osrmv1alpha1.ServingExtraArg{Name: fmt.Sprintf("max-matching-size-%d", i)}
			}
			const (
				namePath    = "spec.serving.args.extra[0].name"
				valuePath   = "spec.serving.args.extra[0].value"
				namePattern = "should match '^[a-z][a-z0-9-]*$'"
			)
			for _, tc := range []struct {
				name     string
				extra    []osrmv1alpha1.ServingExtraArg
				messages []string
			}{
				{"dashes in the name", []osrmv1alpha1.ServingExtraArg{{Name: "--max-table-size", Value: "8000"}},
					[]string{namePath, namePattern}},
				{"an underscore", []osrmv1alpha1.ServingExtraArg{{Name: "max_table_size"}}, []string{namePath, namePattern}},
				{"memory_file, whose underscore fails the pattern", []osrmv1alpha1.ServingExtraArg{{Name: "memory_file"}},
					[]string{namePath, namePattern}},
				{"an upper-case letter", []osrmv1alpha1.ServingExtraArg{{Name: "Max-table-size"}}, []string{namePath, namePattern}},
				{"a leading digit", []osrmv1alpha1.ServingExtraArg{{Name: "1max"}}, []string{namePath, namePattern}},
				{"a name over 64 characters", []osrmv1alpha1.ServingExtraArg{{Name: "m" + strings.Repeat("a", 64)}},
					[]string{namePath, "Too long"}},
				{"a value over 256 characters",
					[]osrmv1alpha1.ServingExtraArg{{Name: "max-matching-size", Value: strings.Repeat("9", 257)}},
					[]string{valuePath, "Too long"}},
				{"33 entries", tooMany, []string{"spec.serving.args.extra", "Too many"}},
			} {
				deployment := newDeployment("bad-extra-arg")
				deployment.Spec.Serving.Args.Extra = tc.extra
				err := k8sClient.Create(ctx, deployment)
				Expect(err).To(HaveOccurred(), tc.name)
				for _, message := range tc.messages {
					Expect(err.Error()).To(ContainSubstring(message), tc.name)
				}
			}

			// A missing name and an empty value only reach the API server when
			// written out: the Go fields omit or require themselves.
			for i, tc := range []struct {
				entry    map[string]any
				messages []string
			}{
				{map[string]any{"value": "8000"}, []string{"spec.serving.args.extra[0].name: Required value"}},
				{map[string]any{"name": "max-trip-size", "value": ""},
					[]string{valuePath, "should be at least 1 chars long"}},
			} {
				raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(
					newDeployment(fmt.Sprintf("bad-extra-entry-%d", i)))
				Expect(err).NotTo(HaveOccurred())
				obj := &unstructured.Unstructured{Object: raw}
				obj.SetGroupVersionKind(osrmv1alpha1.SchemeGroupVersion.WithKind("OSRMDeployment"))
				Expect(unstructured.SetNestedSlice(obj.Object, []any{tc.entry},
					"spec", "serving", "args", "extra")).To(Succeed())
				err = k8sClient.Create(ctx, obj)
				Expect(err).To(HaveOccurred(), "%v", tc.entry)
				for _, message := range tc.messages {
					Expect(err.Error()).To(ContainSubstring(message), "%v", tc.entry)
				}
			}
		})

		It("should reject threads below 1", func() {
			for _, threads := range []int32{0, -1} {
				deployment := newDeployment("bad-threads")
				deployment.Spec.Serving.Args.Threads = ptr.To(threads)
				err := k8sClient.Create(ctx, deployment)
				Expect(err).To(HaveOccurred(), "threads %d", threads)
				Expect(err.Error()).To(ContainSubstring("spec.serving.args.threads"))
			}
		})

		It("should reject maxTableSize below 1", func() {
			for _, size := range []int32{0, -1} {
				deployment := newDeployment("bad-max-table-size")
				deployment.Spec.Serving.Args.MaxTableSize = ptr.To(size)
				err := k8sClient.Create(ctx, deployment)
				Expect(err).To(HaveOccurred(), "maxTableSize %d", size)
				Expect(err.Error()).To(ContainSubstring("spec.serving.args.maxTableSize"))
				Expect(err.Error()).To(ContainSubstring("should be greater than or equal to 1"))
			}
		})

		It("should accept and round-trip args, and accept an edit of them", func() {
			deployment := newDeployment("serving-args")
			deployment.Spec.Serving.Args = osrmv1alpha1.ServingArgsSpec{
				Threads:      ptr.To[int32](1),
				MaxTableSize: ptr.To[int32](8000),
				Extra: []osrmv1alpha1.ServingExtraArg{
					// The other limit flags share the start "max-" with
					// max-table-size and stay accepted here.
					{Name: "max-viaroute-size", Value: "1000"},
					{Name: "max-trip-size", Value: "1000"},
					{Name: "max-matching-size", Value: "1000"},
					{Name: "max-nearest-size", Value: "1000"},
					{Name: "max-alternatives", Value: "5"},
					{Name: "max-matching-radius", Value: "-1.0"},
					// Starts shared with max-trip-size: osrm-routed refuses them
					// as ambiguous, so admission must not read them as
					// max-table-size.
					{Name: "max-t", Value: "1000"},
					{Name: "max-tr", Value: "1000"},
					{Name: "verbosity", Value: "WARNING"},
					{Name: "keepalive-timeout", Value: "10"},
					// A list flag takes one entry per value, so a name may repeat.
					{Name: "disable-feature-dataset", Value: "ROUTE_STEPS"},
					{Name: "disable-feature-dataset", Value: "ROUTE_GEOMETRY"},
					{Name: "m" + strings.Repeat("a", 63)},
				},
			}
			want := deployment.Spec.Serving.Args.DeepCopy()
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			})

			key := types.NamespacedName{Name: deployment.Name, Namespace: deployment.Namespace}
			Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())
			Expect(deployment.Spec.Serving.Args).To(Equal(*want))

			deployment.Spec.Serving.Args.Threads = ptr.To[int32](64)
			deployment.Spec.Serving.Args.MaxTableSize = nil
			deployment.Spec.Serving.Args.Extra = nil
			Expect(k8sClient.Update(ctx, deployment)).To(Succeed())
		})

		It("should store a request carrying spec.serving.extraArgs without that field", func() {
			// The field was removed. A client that asks for no field
			// validation, like this one, gets it pruned; a strict client such
			// as kubectl apply is rejected instead (not covered here).
			raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(newDeployment("old-extra-args"))
			Expect(err).NotTo(HaveOccurred())
			old := &unstructured.Unstructured{Object: raw}
			old.SetGroupVersionKind(osrmv1alpha1.SchemeGroupVersion.WithKind("OSRMDeployment"))
			Expect(unstructured.SetNestedStringSlice(old.Object, []string{"--max-table-size", "8000"},
				"spec", "serving", "extraArgs")).To(Succeed())
			Expect(k8sClient.Create(ctx, old)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, old)).To(Succeed())
			})

			stored := &unstructured.Unstructured{}
			stored.SetGroupVersionKind(old.GroupVersionKind())
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(old), stored)).To(Succeed())
			_, found, err := unstructured.NestedFieldNoCopy(stored.Object, "spec", "serving", "extraArgs")
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeFalse())
		})

		It("should accept updating spec.dataset.backendVersion", func() {
			deployment := newDeployment("mutable-backend-version")
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			})

			deployment.Spec.Dataset.BackendVersion = "v6.1.0"
			Expect(k8sClient.Update(ctx, deployment)).To(Succeed())
		})

		It("should accept removing and re-adding spec.dataset.sourceDate", func() {
			deployment := newDeployment("optional-source-date")
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			})

			deployment.Spec.Dataset.SourceDate = ""
			Expect(k8sClient.Update(ctx, deployment)).To(Succeed())
			deployment.Spec.Dataset.SourceDate = "260801"
			Expect(k8sClient.Update(ctx, deployment)).To(Succeed())
		})

		It("should accept a tracking resource: no sourceDate, a monthly schedule, with or without a time zone", func() {
			for i, upgrade := range []osrmv1alpha1.UpgradeSpec{
				{Schedule: "0 3 1 * *"},
				{Schedule: "30 2 15 * *", TimeZone: "UTC"},
				{Schedule: "0 3 1 jan,jul *", TimeZone: "Europe/Berlin"},
				{Schedule: "5 23 28 jan-jun/2 *", TimeZone: "America/Vancouver"},
				// A day some months lack fires only in the months that have it.
				{Schedule: "0 3 29 * *"},
				{Schedule: "0 3 30 * *"},
				{Schedule: "0 3 31 * *"},
				// A leading zero on the day, as the cron parser reads it.
				{Schedule: "0 3 01 * *"},
				{Schedule: "0 3 09 * *"},
				{Schedule: "@monthly"},
				{Schedule: "@yearly"},
				{Schedule: "@annually"},
				{Schedule: "@MONTHLY"},
			} {
				deployment := newDeployment(fmt.Sprintf("tracking-%d", i))
				deployment.Spec.Dataset.SourceDate = ""
				deployment.Spec.Upgrade = &upgrade
				Expect(k8sClient.Create(ctx, deployment)).To(Succeed(), upgrade.Schedule)
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			}
		})

		It("should reject a schedule that is malformed or fires more than once a month", func() {
			for i, schedule := range []string{
				// Malformed, or more than once a day.
				"", "0 3 * *", "61 3 * * *", "0 24 * * *", "0,30 3 * * *", "0 */6 * * *",
				"* 3 * * *", "0 3 */0 * *", "*/5 * * * *", "@hourly", "@every 2h", "TZ=UTC 0 3 1 * *",
				// More than once a month.
				"0 3 * * *", "@daily", "@midnight", "@weekly", "0 3 */15 * *", "0 3 1,16 * *",
				"0 3 1-5 * *", "0 3 ? * *", "0 3 * * 1", "0 3 1 * mon", "0 3 1 * 1", "0 3 1 * ?",
				// Not a day of the month.
				"0 3 0 * *", "0 3 00 * *", "0 3 32 * *",
			} {
				deployment := newDeployment(fmt.Sprintf("bad-schedule-%d", i))
				deployment.Spec.Upgrade = &osrmv1alpha1.UpgradeSpec{Schedule: schedule}
				err := k8sClient.Create(ctx, deployment)
				Expect(err).To(HaveOccurred(), schedule)
				Expect(err.Error()).To(ContainSubstring("spec.upgrade.schedule"), schedule)
			}
		})

		It("should reject a time zone that is unknown, Local, or a fixed offset", func() {
			for i, tc := range []struct{ zone, message string }{
				{"Nope/Zone", "must be a valid IANA time zone name"},
				{"Local", "not Local"},
				{"+05:00", "spec.upgrade.timeZone"},
			} {
				deployment := newDeployment(fmt.Sprintf("bad-zone-%d", i))
				deployment.Spec.Upgrade = &osrmv1alpha1.UpgradeSpec{Schedule: "0 3 1 * *", TimeZone: tc.zone}
				err := k8sClient.Create(ctx, deployment)
				Expect(err).To(HaveOccurred(), tc.zone)
				Expect(err.Error()).To(ContainSubstring(tc.message), tc.zone)
			}
		})

		It("should store no null timestamps when only the tracked date is set in status", func() {
			deployment := newDeployment("upgrade-status-shape")
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			})

			deployment.Status.Upgrade = osrmv1alpha1.UpgradeStatus{SourceDate: "260911"}
			Expect(k8sClient.Status().Update(ctx, deployment)).To(Succeed())

			stored := &unstructured.Unstructured{}
			stored.SetGroupVersionKind(osrmv1alpha1.SchemeGroupVersion.WithKind("OSRMDeployment"))
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), stored)).To(Succeed())
			upgrade, _, err := unstructured.NestedMap(stored.Object, "status", "upgrade")
			Expect(err).NotTo(HaveOccurred())
			Expect(upgrade).To(Equal(map[string]any{"sourceDate": "260911"}))
		})

		It("should accept updating spec.dataset.job.nodeSelector", func() {
			// Mutable on the deployment: the pair is dataset intent, so an edit
			// mints a new dataset and swaps to it — it must pass admission.
			deployment := newDeployment("mutable-dataset-node-selector")
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			})

			deployment.Spec.Dataset.Job = &osrmv1alpha1.BuildJobSpec{NodeSelector: map[string]string{testPoolLabelKey: testBuildPool}}
			Expect(k8sClient.Update(ctx, deployment)).To(Succeed())
		})

		It("should accept updating spec.serving.tolerations", func() {
			// Mutable serving config: reconciles in place, never a dataset swap.
			deployment := newDeployment("mutable-serving-tolerations")
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			})

			deployment.Spec.Serving.Tolerations = []corev1.Toleration{{
				Key:      testSchedulingTaintKey,
				Operator: corev1.TolerationOpEqual,
				Value:    testServePool,
				Effect:   corev1.TaintEffectNoSchedule,
			}}
			Expect(k8sClient.Update(ctx, deployment)).To(Succeed())
		})

		It("should reject a toleration with an unknown operator or effect, and accept a corrected one", func() {
			// The imported Toleration type carries no enum markers, so the
			// item-level CEL rules on both toleration arrays are what reject
			// bad enums.
			deployment := newDeployment("toleration-enum")
			deployment.Spec.Dataset.Job = &osrmv1alpha1.BuildJobSpec{Tolerations: []corev1.Toleration{{
				Key:      testSchedulingTaintKey,
				Operator: corev1.TolerationOpEqual,
				Value:    testBuildPool,
				Effect:   corev1.TaintEffect("BadEffect"),
			}}}
			err := k8sClient.Create(ctx, deployment)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("toleration effect must be NoSchedule, PreferNoSchedule or NoExecute"))

			deployment.Spec.Dataset.Job.Tolerations[0].Effect = corev1.TaintEffectNoSchedule
			deployment.Spec.Serving.Tolerations = []corev1.Toleration{{
				Key:      testSchedulingTaintKey,
				Operator: corev1.TolerationOperator("BadOperator"),
				Value:    testServePool,
			}}
			err = k8sClient.Create(ctx, deployment)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("toleration operator must be Exists or Equal"))

			deployment.Spec.Serving.Tolerations[0].Operator = corev1.TolerationOpEqual
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			})
		})

		It("should reject resources where a request exceeds its limit, on both specs", func() {
			deployment := newDeployment("resources-request-over-limit")
			deployment.Spec.Dataset.Job = &osrmv1alpha1.BuildJobSpec{Resources: &osrmv1alpha1.ComputeResources{
				Requests: &osrmv1alpha1.ComputeQuantities{Memory: quantityPtr("2Gi")},
				Limits:   &osrmv1alpha1.ComputeQuantities{Memory: quantityPtr("1Gi")},
			}}
			err := k8sClient.Create(ctx, deployment)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("memory request must not exceed memory limit"))

			deployment.Spec.Dataset.Job = nil
			deployment.Spec.Serving.Resources = &osrmv1alpha1.ComputeResources{
				Requests: &osrmv1alpha1.ComputeQuantities{CPU: quantityPtr("2")},
				Limits:   &osrmv1alpha1.ComputeQuantities{CPU: quantityPtr("500m")},
			}
			err = k8sClient.Create(ctx, deployment)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("cpu request must not exceed cpu limit"))
		})

		It("should reject negative resource quantities", func() {
			deployment := newDeployment("resources-negative-quantity")
			deployment.Spec.Serving.Resources = &osrmv1alpha1.ComputeResources{
				Limits: &osrmv1alpha1.ComputeQuantities{Memory: quantityPtr("-8Gi")},
			}
			err := k8sClient.Create(ctx, deployment)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("memory must not be negative"))
		})

		It("should accept valid resources blocks and round-trip the values", func() {
			// Requests-only on the dataset side and limits-only on the serving
			// side also prove the cross-field rules guard for an absent
			// requests/limits parent instead of erroring on it.
			deployment := newDeployment("resources-roundtrip")
			deployment.Spec.Dataset.Job = &osrmv1alpha1.BuildJobSpec{Resources: &osrmv1alpha1.ComputeResources{
				Requests: &osrmv1alpha1.ComputeQuantities{CPU: quantityPtr("500m"), Memory: quantityPtr("8Gi")},
			}}
			deployment.Spec.Serving.Resources = &osrmv1alpha1.ComputeResources{
				Limits: &osrmv1alpha1.ComputeQuantities{CPU: quantityPtr("1"), Memory: quantityPtr("2Gi")},
			}
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			})

			fetched := &osrmv1alpha1.OSRMDeployment{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name:      deployment.Name,
				Namespace: deployment.Namespace,
			}, fetched)).To(Succeed())
			Expect(fetched.Spec.Dataset.Job.Resources).To(Equal(deployment.Spec.Dataset.Job.Resources))
			Expect(fetched.Spec.Serving.Resources).To(Equal(deployment.Spec.Serving.Resources))
		})

		It("should accept updating spec.dataset.job.resources and spec.serving.resources", func() {
			// Both are mutable on the deployment: a dataset-side edit mints a
			// new dataset and swaps; a serving-side edit rolls in place.
			deployment := newDeployment("mutable-resources")
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			})

			deployment.Spec.Dataset.Job = &osrmv1alpha1.BuildJobSpec{Resources: &osrmv1alpha1.ComputeResources{
				Limits: &osrmv1alpha1.ComputeQuantities{Memory: quantityPtr("16Gi")},
			}}
			deployment.Spec.Serving.Resources = &osrmv1alpha1.ComputeResources{
				Requests: &osrmv1alpha1.ComputeQuantities{CPU: quantityPtr("250m")},
			}
			Expect(k8sClient.Update(ctx, deployment)).To(Succeed())
		})

		It("should round-trip the build and serving scheduling pairs", func() {
			deployment := newDeployment("scheduling-roundtrip")
			deployment.Spec.Dataset.Job = &osrmv1alpha1.BuildJobSpec{
				NodeSelector: map[string]string{testPoolLabelKey: testBuildPool},
				Tolerations: []corev1.Toleration{{
					Key:      testSchedulingTaintKey,
					Operator: corev1.TolerationOpEqual,
					Value:    testBuildPool,
					Effect:   corev1.TaintEffectNoSchedule,
				}},
			}
			deployment.Spec.Serving.NodeSelector = map[string]string{testPoolLabelKey: testServePool}
			deployment.Spec.Serving.Tolerations = []corev1.Toleration{{
				Key:      testSchedulingTaintKey,
				Operator: corev1.TolerationOpEqual,
				Value:    testServePool,
				Effect:   corev1.TaintEffectNoSchedule,
			}}
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			})

			fetched := &osrmv1alpha1.OSRMDeployment{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name:      deployment.Name,
				Namespace: deployment.Namespace,
			}, fetched)).To(Succeed())
			Expect(fetched.Spec.Dataset.Job.NodeSelector).To(Equal(deployment.Spec.Dataset.Job.NodeSelector))
			Expect(fetched.Spec.Dataset.Job.Tolerations).To(Equal(deployment.Spec.Dataset.Job.Tolerations))
			Expect(fetched.Spec.Serving.NodeSelector).To(Equal(deployment.Spec.Serving.NodeSelector))
			Expect(fetched.Spec.Serving.Tolerations).To(Equal(deployment.Spec.Serving.Tolerations))
		})
	})
})

// newDeployment is the minimal valid OSRMDeployment the API specs start from:
// a pinned dataset and a storage class, with nothing else set.
func newDeployment(name string) *osrmv1alpha1.OSRMDeployment {
	return &osrmv1alpha1.OSRMDeployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: resourceNamespace,
		},
		Spec: osrmv1alpha1.OSRMDeploymentSpec{
			Dataset: osrmv1alpha1.DatasetSpec{
				Region:         testRegionMonaco,
				Profile:        testProfileCar,
				BackendVersion: "v6.0.0",
				SourceDate:     "260724",
			},
			Storage: osrmv1alpha1.StorageSpec{
				StorageClassName: testStorageClassName,
				Size:             resource.MustParse("2Gi"),
			},
		},
	}
}

// The serving config surface — the autoscaling bounds, the disruption budget, the
// placement fields and the scale subresource — is validated by the API server, so
// these specs exercise it through a real one.
var _ = Describe("OSRMDeployment Controller", func() {
	Context("Serving API validation", func() {
		ctx := context.Background()

		cpuRequest := func(cpu string) *osrmv1alpha1.ComputeResources {
			return &osrmv1alpha1.ComputeResources{
				Requests: &osrmv1alpha1.ComputeQuantities{CPU: quantityPtr(cpu)},
			}
		}

		minAvailable := func(value intstr.IntOrString) *osrmv1alpha1.DisruptionBudgetSpec {
			return &osrmv1alpha1.DisruptionBudgetSpec{MinAvailable: &value}
		}

		maxUnavailable := func(value intstr.IntOrString) *osrmv1alpha1.DisruptionBudgetSpec {
			return &osrmv1alpha1.DisruptionBudgetSpec{MaxUnavailable: &value}
		}

		It("should default targetCPUUtilizationPercentage to 60", func() {
			deployment := newDeployment("autoscaling-default-target")
			deployment.Spec.Serving.Resources = cpuRequest("2")
			deployment.Spec.Serving.Autoscaling = &osrmv1alpha1.AutoscalingSpec{MinReplicas: 2, MaxReplicas: 10}
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			})

			fetched := &osrmv1alpha1.OSRMDeployment{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), fetched)).To(Succeed())
			Expect(fetched.Spec.Serving.Autoscaling.TargetCPUUtilizationPercentage).To(Equal(ptr.To(int32(60))))
		})

		It("should reject maxReplicas below minReplicas, and minReplicas 0", func() {
			deployment := newDeployment("autoscaling-max-below-min")
			deployment.Spec.Serving.Resources = cpuRequest("2")
			deployment.Spec.Serving.Autoscaling = &osrmv1alpha1.AutoscalingSpec{MinReplicas: 5, MaxReplicas: 2}
			err := k8sClient.Create(ctx, deployment)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("maxReplicas must not be below minReplicas"))

			deployment = newDeployment("autoscaling-zero-min")
			deployment.Spec.Serving.Resources = cpuRequest("2")
			deployment.Spec.Serving.Autoscaling = &osrmv1alpha1.AutoscalingSpec{MinReplicas: 0, MaxReplicas: 10}
			err = k8sClient.Create(ctx, deployment)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("minReplicas"))

			// Equal bounds are a fixed count the autoscaler may not move, and
			// they are the edge the comparison has to admit.
			deployment = newDeployment("autoscaling-equal-bounds")
			deployment.Spec.Serving.Resources = cpuRequest("2")
			deployment.Spec.Serving.Autoscaling = &osrmv1alpha1.AutoscalingSpec{MinReplicas: 3, MaxReplicas: 3}
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
		})

		It("should reject autoscaling without a non-zero cpu request", func() {
			// The autoscaler's target is a percentage of the cpu request, so a
			// missing or zero request leaves it with nothing to scale on.
			deployment := newDeployment("autoscaling-no-cpu-request")
			deployment.Spec.Serving.Autoscaling = &osrmv1alpha1.AutoscalingSpec{MinReplicas: 2, MaxReplicas: 10}
			err := k8sClient.Create(ctx, deployment)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec.serving.resources.requests.cpu"))

			// "0m" is a second spelling of zero that only a quantity comparison
			// catches; a string check against "0" would let it through.
			for _, cpu := range []string{"0", "0m"} {
				deployment.Spec.Serving.Resources = cpuRequest(cpu)
				err = k8sClient.Create(ctx, deployment)
				Expect(err).To(HaveOccurred(), cpu)
				Expect(err.Error()).To(ContainSubstring("spec.serving.resources.requests.cpu"), cpu)
			}

			deployment.Spec.Serving.Resources = cpuRequest("100m")
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
		})

		It("should reject replicas above the autoscaling ceiling", func() {
			const aboveCeiling = "replicas must not be above the pod count ceiling"

			for i, tc := range []struct {
				replicas    int32
				autoscaling *osrmv1alpha1.AutoscalingSpec
				rejected    bool
			}{
				{replicas: 10, autoscaling: &osrmv1alpha1.AutoscalingSpec{MinReplicas: 2, MaxReplicas: 4},
					rejected: true},
				// The ceiling itself is a count the autoscaler writes, so the
				// comparison has to admit it.
				{replicas: 4, autoscaling: &osrmv1alpha1.AutoscalingSpec{MinReplicas: 2, MaxReplicas: 4}},
				{replicas: 3, autoscaling: &osrmv1alpha1.AutoscalingSpec{MinReplicas: 2, MaxReplicas: 4}},
				// Without autoscaling there is no ceiling to exceed.
				{replicas: 10},
			} {
				deployment := newDeployment(fmt.Sprintf("replicas-ceiling-%d", i))
				deployment.Spec.Serving.Replicas = ptr.To(tc.replicas)
				deployment.Spec.Serving.Autoscaling = tc.autoscaling
				deployment.Spec.Serving.Resources = cpuRequest("2")

				err := k8sClient.Create(ctx, deployment)
				if tc.rejected {
					Expect(err).To(HaveOccurred(), "case %d", i)
					Expect(err.Error()).To(ContainSubstring(aboveCeiling), "case %d", i)
					continue
				}
				Expect(err).NotTo(HaveOccurred(), "case %d", i)
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			}

			// The reported over-count came from an edit of a serving resource,
			// not a create, and that is the path the rule has to close.
			serving := newDeployment("replicas-ceiling-edit")
			serving.Spec.Serving.Replicas = ptr.To(int32(2))
			serving.Spec.Serving.Autoscaling = &osrmv1alpha1.AutoscalingSpec{MinReplicas: 2, MaxReplicas: 4}
			serving.Spec.Serving.Resources = cpuRequest("2")
			Expect(k8sClient.Create(ctx, serving)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, serving)).To(Succeed())
			})

			serving.Spec.Serving.Replicas = ptr.To(int32(10))
			err := k8sClient.Update(ctx, serving)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(aboveCeiling))
		})

		It("should reject a disruption budget with both fields or neither", func() {
			deployment := newDeployment("budget-both-fields")
			deployment.Spec.Serving.DisruptionBudget = &osrmv1alpha1.DisruptionBudgetSpec{
				MinAvailable:   ptr.To(intstr.FromInt32(1)),
				MaxUnavailable: ptr.To(intstr.FromInt32(1)),
			}
			err := k8sClient.Create(ctx, deployment)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("exactly one of minAvailable or maxUnavailable"))

			deployment = newDeployment("budget-neither-field")
			deployment.Spec.Serving.DisruptionBudget = &osrmv1alpha1.DisruptionBudgetSpec{}
			err = k8sClient.Create(ctx, deployment)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("exactly one of minAvailable or maxUnavailable"))
		})

		It("should reject a disruption budget that leaves no room to evict", func() {
			const (
				belowFloor     = "minAvailable must be below the pod count floor"
				percentageOver = "minAvailable percentage must round up to fewer pods than the pod count floor"
				resolvesToZero = "maxUnavailable must not resolve to zero pods"
			)

			for i, tc := range []struct {
				replicas    int32
				autoscaling *osrmv1alpha1.AutoscalingSpec
				budget      *osrmv1alpha1.DisruptionBudgetSpec
				message     string
			}{
				{replicas: 2, budget: minAvailable(intstr.FromInt32(2)),
					message: belowFloor},
				// The floor is minReplicas, not replicas: the autoscaler may walk
				// the count down to 2, where a budget of 4 blocks every eviction.
				{replicas: 5, autoscaling: &osrmv1alpha1.AutoscalingSpec{MinReplicas: 2, MaxReplicas: 10},
					budget: minAvailable(intstr.FromInt32(4)), message: belowFloor},
				{replicas: 2, budget: minAvailable(intstr.FromString("51%")),
					message: percentageOver},
				{replicas: 3, budget: minAvailable(intstr.FromString("67%")),
					message: percentageOver},
				// Against the minReplicas floor of 1 even half the pods is every
				// pod; a rule reading replicas would accept this.
				{replicas: 5, autoscaling: &osrmv1alpha1.AutoscalingSpec{MinReplicas: 1, MaxReplicas: 10},
					budget: minAvailable(intstr.FromString("50%")), message: percentageOver},
				{replicas: 2, budget: maxUnavailable(intstr.FromInt32(0)),
					message: resolvesToZero},
				{replicas: 2, budget: maxUnavailable(intstr.FromString("0%")),
					message: resolvesToZero},
				// "00%" matches the percentage pattern as readily as "0%", so the
				// rule has to test the value rather than the spelling.
				{replicas: 2, budget: maxUnavailable(intstr.FromString("00%")),
					message: resolvesToZero},
			} {
				deployment := newDeployment(fmt.Sprintf("budget-deadlock-%d", i))
				deployment.Spec.Serving.Replicas = ptr.To(tc.replicas)
				deployment.Spec.Serving.Autoscaling = tc.autoscaling
				deployment.Spec.Serving.DisruptionBudget = tc.budget
				deployment.Spec.Serving.Resources = cpuRequest("2")
				err := k8sClient.Create(ctx, deployment)
				Expect(err).To(HaveOccurred(), "case %d", i)
				Expect(err.Error()).To(ContainSubstring(tc.message), "case %d", i)
			}
		})

		It("should accept a disruption budget that stays inside the floor", func() {
			for i, tc := range []struct {
				replicas    int32
				autoscaling *osrmv1alpha1.AutoscalingSpec
				budget      *osrmv1alpha1.DisruptionBudgetSpec
			}{
				{replicas: 2, budget: minAvailable(intstr.FromInt32(1))},
				// A replicas-based check would wrongly reject this: replicas
				// carries its default of 1 while the floor is minReplicas.
				{replicas: 1, autoscaling: &osrmv1alpha1.AutoscalingSpec{MinReplicas: 5, MaxReplicas: 10},
					budget: minAvailable(intstr.FromInt32(3))},
				{replicas: 2, budget: minAvailable(intstr.FromString("50%"))},
				// A percentage against a minReplicas floor, where replicas is
				// left to its default: a rule reading replicas would reject it.
				{autoscaling: &osrmv1alpha1.AutoscalingSpec{MinReplicas: 5, MaxReplicas: 10},
					budget: minAvailable(intstr.FromString("80%"))},
				{replicas: 2, budget: maxUnavailable(intstr.FromInt32(1))},
				{replicas: 2, budget: maxUnavailable(intstr.FromString("25%"))},
				{replicas: 7, budget: maxUnavailable(intstr.FromString("25%"))},
			} {
				deployment := newDeployment(fmt.Sprintf("budget-valid-%d", i))
				if tc.replicas > 0 {
					deployment.Spec.Serving.Replicas = ptr.To(tc.replicas)
				}
				deployment.Spec.Serving.Autoscaling = tc.autoscaling
				deployment.Spec.Serving.DisruptionBudget = tc.budget
				deployment.Spec.Serving.Resources = cpuRequest("2")
				Expect(k8sClient.Create(ctx, deployment)).To(Succeed(), "case %d", i)
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			}
		})

		It("should reject a malformed disruption budget value", func() {
			const (
				shape      = `should match '^([0-9]{1,2}|100)%$'`
				wholeRange = "must be a whole number between 0 and 2147483647"
			)

			for i, tc := range []struct {
				budget  *osrmv1alpha1.DisruptionBudgetSpec
				message string
			}{
				{minAvailable(intstr.FromString("25 %")), shape},
				{minAvailable(intstr.FromString("120%")), shape},
				{maxUnavailable(intstr.FromString("25 %")), shape},
				{minAvailable(intstr.FromInt32(-1)), "minAvailable " + wholeRange},
				{maxUnavailable(intstr.FromInt32(-1)), "maxUnavailable " + wholeRange},
			} {
				deployment := newDeployment(fmt.Sprintf("budget-malformed-%d", i))
				deployment.Spec.Serving.Replicas = ptr.To(int32(4))
				deployment.Spec.Serving.DisruptionBudget = tc.budget
				err := k8sClient.Create(ctx, deployment)
				Expect(err).To(HaveOccurred(), "case %d", i)
				Expect(err.Error()).To(ContainSubstring(tc.message), "case %d", i)
				// The percentage rules check the shape before converting, so a
				// malformed value reports the shape and nothing else: no
				// conversion failure, and no complaint about the pod count.
				Expect(err.Error()).NotTo(ContainSubstring("type conversion error"), "case %d", i)
				if tc.message == shape {
					Expect(err.Error()).NotTo(ContainSubstring("pod count floor"), "case %d", i)
				}
			}
		})

		It("should reject a disruption budget number past the 32-bit limit", func() {
			// Such a number is stored verbatim and then decodes into nothing, so
			// one of them stalls every typed reader of the API. The Go field
			// cannot hold it, so only a written-out manifest can carry it.
			for i, field := range []string{"minAvailable", "maxUnavailable"} {
				raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(
					newDeployment(fmt.Sprintf("budget-overflow-%d", i)))
				Expect(err).NotTo(HaveOccurred())
				oversized := &unstructured.Unstructured{Object: raw}
				oversized.SetGroupVersionKind(osrmv1alpha1.SchemeGroupVersion.WithKind("OSRMDeployment"))
				Expect(unstructured.SetNestedField(oversized.Object, int64(2147483648),
					"spec", "serving", "disruptionBudget", field)).To(Succeed())

				err = k8sClient.Create(ctx, oversized)
				Expect(err).To(HaveOccurred(), field)
				Expect(err.Error()).To(ContainSubstring(
					field+" must be a whole number between 0 and 2147483647"), field)
			}
		})

		It("should reject a malformed priorityClassName", func() {
			deployment := newDeployment("bad-priority-class")
			deployment.Spec.Serving.PriorityClassName = "Bad_Name"
			err := k8sClient.Create(ctx, deployment)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("priorityClassName"))

			// An empty name only reaches the API server when it is written out:
			// the Go field omits itself from the request, which is how "unset"
			// is expressed. A manifest that spells it out is still rejected.
			raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(newDeployment("empty-priority-class"))
			Expect(err).NotTo(HaveOccurred())
			empty := &unstructured.Unstructured{Object: raw}
			empty.SetGroupVersionKind(osrmv1alpha1.SchemeGroupVersion.WithKind("OSRMDeployment"))
			Expect(unstructured.SetNestedField(empty.Object, "", "spec", "serving", "priorityClassName")).To(Succeed())
			err = k8sClient.Create(ctx, empty)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("priorityClassName"))
		})

		It("should round-trip a full affinity block", func() {
			deployment := newDeployment("affinity-roundtrip")
			deployment.Spec.Serving.PriorityClassName = "routing-critical"
			deployment.Spec.Serving.Affinity = &corev1.Affinity{
				NodeAffinity: &corev1.NodeAffinity{
					RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
						NodeSelectorTerms: []corev1.NodeSelectorTerm{{
							MatchExpressions: []corev1.NodeSelectorRequirement{{
								Key:      testPoolLabelKey,
								Operator: corev1.NodeSelectorOpIn,
								Values:   []string{testServePool},
							}},
						}},
					},
				},
				PodAntiAffinity: &corev1.PodAntiAffinity{
					PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{
						Weight: 100,
						PodAffinityTerm: corev1.PodAffinityTerm{
							TopologyKey: corev1.LabelTopologyZone,
							LabelSelector: &metav1.LabelSelector{
								MatchLabels: osrmv1alpha1.DeploymentLabels("affinity-roundtrip"),
							},
						},
					}},
				},
			}
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			})

			fetched := &osrmv1alpha1.OSRMDeployment{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), fetched)).To(Succeed())
			Expect(fetched.Spec.Serving.Affinity).To(Equal(deployment.Spec.Serving.Affinity))
			Expect(fetched.Spec.Serving.PriorityClassName).To(Equal("routing-critical"))
		})

		It("should report status.replicas and status.selector through the scale subresource", func() {
			deployment := newDeployment("scale-subresource")
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			})

			deployment.Status.Replicas = 3
			deployment.Status.Selector = osrmv1alpha1.DeploymentSelector(deployment.Name)
			Expect(k8sClient.Status().Update(ctx, deployment)).To(Succeed())

			scale := &autoscalingv1.Scale{}
			Expect(k8sClient.SubResource("scale").Get(ctx, deployment, scale)).To(Succeed())
			Expect(scale.Spec.Replicas).To(Equal(int32(1)))
			Expect(scale.Status.Replicas).To(Equal(int32(3)))
			Expect(scale.Status.Selector).To(Equal("osrm.juliorenner/deployment=scale-subresource"))
		})

		It("should write spec.serving.replicas through the scale subresource", func() {
			deployment := newDeployment("scale-write")
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			})
			generation := deployment.Generation

			scale := &autoscalingv1.Scale{}
			Expect(k8sClient.SubResource("scale").Get(ctx, deployment, scale)).To(Succeed())
			scale.Spec.Replicas = 4
			Expect(k8sClient.SubResource("scale").Update(ctx, deployment, client.WithSubResourceBody(scale))).To(Succeed())

			fetched := &osrmv1alpha1.OSRMDeployment{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), fetched)).To(Succeed())
			Expect(fetched.Spec.Serving.Replicas).To(Equal(ptr.To(int32(4))))
			// A scale write is a spec write: it moves generation, which is why an
			// autoscaler's write is not inert for the rest of the pass.
			Expect(fetched.Generation).To(BeNumerically(">", generation))
		})

		It("should admit a scale write at maxReplicas and refuse one above it", func() {
			// The scale subresource runs the same rules as a spec write, so a
			// ceiling rule the autoscaler's own writes could violate would stop
			// it scaling at all. maxReplicas is the highest count it writes.
			deployment := newDeployment("scale-write-ceiling")
			deployment.Spec.Serving.Replicas = ptr.To(int32(2))
			deployment.Spec.Serving.Autoscaling = &osrmv1alpha1.AutoscalingSpec{MinReplicas: 2, MaxReplicas: 4}
			deployment.Spec.Serving.Resources = cpuRequest("2")
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			})

			scale := &autoscalingv1.Scale{}
			Expect(k8sClient.SubResource("scale").Get(ctx, deployment, scale)).To(Succeed())
			scale.Spec.Replicas = 4
			Expect(k8sClient.SubResource("scale").Update(ctx, deployment,
				client.WithSubResourceBody(scale))).To(Succeed())

			fetched := &osrmv1alpha1.OSRMDeployment{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), fetched)).To(Succeed())
			Expect(fetched.Spec.Serving.Replicas).To(Equal(ptr.To(int32(4))))

			Expect(k8sClient.SubResource("scale").Get(ctx, fetched, scale)).To(Succeed())
			scale.Spec.Replicas = 5
			err := k8sClient.SubResource("scale").Update(ctx, fetched, client.WithSubResourceBody(scale))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("replicas must not be above the pod count ceiling"))
		})

		It("should accept replicas 0 and reject a negative count", func() {
			atZero := newDeployment("replicas-zero")
			atZero.Spec.Serving.Replicas = ptr.To(int32(0))
			Expect(k8sClient.Create(ctx, atZero)).To(Succeed())
			Expect(k8sClient.Delete(ctx, atZero)).To(Succeed())

			negative := newDeployment("replicas-negative")
			negative.Spec.Serving.Replicas = ptr.To(int32(-1))
			err := k8sClient.Create(ctx, negative)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec.serving.replicas"))
		})

		It("should accept replicas 0 with autoscaling, and still reject minReplicas 0", func() {
			atZero := newDeployment("replicas-zero-autoscaling")
			atZero.Spec.Serving.Replicas = ptr.To(int32(0))
			atZero.Spec.Serving.Autoscaling = &osrmv1alpha1.AutoscalingSpec{MinReplicas: 2, MaxReplicas: 4}
			atZero.Spec.Serving.Resources = cpuRequest("2")
			Expect(k8sClient.Create(ctx, atZero)).To(Succeed())
			Expect(k8sClient.Delete(ctx, atZero)).To(Succeed())

			zeroFloor := newDeployment("replicas-zero-min-zero")
			zeroFloor.Spec.Serving.Replicas = ptr.To(int32(0))
			zeroFloor.Spec.Serving.Autoscaling = &osrmv1alpha1.AutoscalingSpec{MinReplicas: 0, MaxReplicas: 4}
			zeroFloor.Spec.Serving.Resources = cpuRequest("2")
			err := k8sClient.Create(ctx, zeroFloor)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("minReplicas"))
		})

		It("should accept any minAvailable at replicas 0 and keep the floor rules above it", func() {
			// With no pods there is nothing to evict, so the floor rules have
			// nothing to protect; the budget stays as written for the scale-up.
			for i, budget := range []*osrmv1alpha1.DisruptionBudgetSpec{
				minAvailable(intstr.FromInt32(0)),
				minAvailable(intstr.FromInt32(1)),
				minAvailable(intstr.FromString("50%")),
				maxUnavailable(intstr.FromInt32(1)),
			} {
				atZero := newDeployment(fmt.Sprintf("budget-zero-%d", i))
				atZero.Spec.Serving.Replicas = ptr.To(int32(0))
				atZero.Spec.Serving.DisruptionBudget = budget
				Expect(k8sClient.Create(ctx, atZero)).To(Succeed(), "case %d", i)
				Expect(k8sClient.Delete(ctx, atZero)).To(Succeed())
			}

			// A zero maxUnavailable blocks every drain at any count, so it is
			// rejected at zero too.
			blocked := newDeployment("budget-zero-max-unavailable")
			blocked.Spec.Serving.Replicas = ptr.To(int32(0))
			blocked.Spec.Serving.DisruptionBudget = maxUnavailable(intstr.FromInt32(0))
			err := k8sClient.Create(ctx, blocked)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("maxUnavailable must not resolve to zero pods"))
		})

		It("should admit a scale write to 0 and back up", func() {
			deployment := newDeployment("scale-write-zero")
			deployment.Spec.Serving.Replicas = ptr.To(int32(2))
			deployment.Spec.Serving.DisruptionBudget = minAvailable(intstr.FromInt32(1))
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, deployment)).To(Succeed())
			})

			scale := &autoscalingv1.Scale{}
			Expect(k8sClient.SubResource("scale").Get(ctx, deployment, scale)).To(Succeed())
			scale.Spec.Replicas = 0
			Expect(k8sClient.SubResource("scale").Update(ctx, deployment,
				client.WithSubResourceBody(scale))).To(Succeed())

			fetched := &osrmv1alpha1.OSRMDeployment{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), fetched)).To(Succeed())
			Expect(fetched.Spec.Serving.Replicas).To(Equal(ptr.To(int32(0))))

			// The budget is checked again once the count rises: minAvailable 1
			// leaves no pod to evict at 1, so that scale-up is refused.
			Expect(k8sClient.SubResource("scale").Get(ctx, fetched, scale)).To(Succeed())
			scale.Spec.Replicas = 1
			err := k8sClient.SubResource("scale").Update(ctx, fetched, client.WithSubResourceBody(scale))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("minAvailable must be below the pod count floor"))

			Expect(k8sClient.SubResource("scale").Get(ctx, fetched, scale)).To(Succeed())
			scale.Spec.Replicas = 2
			Expect(k8sClient.SubResource("scale").Update(ctx, fetched,
				client.WithSubResourceBody(scale))).To(Succeed())
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), fetched)).To(Succeed())
			Expect(fetched.Spec.Serving.Replicas).To(Equal(ptr.To(int32(2))))
		})

		It("should serve the scale subresource for a resource that never mentions spec.serving", func() {
			// The Go struct always sends an (empty) serving object, so only a
			// hand-written manifest can leave the parent out — and the scale
			// subresource has to read a replica count out of it anyway.
			raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(newDeployment("scale-no-serving"))
			Expect(err).NotTo(HaveOccurred())
			bare := &unstructured.Unstructured{Object: raw}
			bare.SetGroupVersionKind(osrmv1alpha1.SchemeGroupVersion.WithKind("OSRMDeployment"))
			unstructured.RemoveNestedField(bare.Object, "spec", "serving")
			Expect(k8sClient.Create(ctx, bare)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, bare)).To(Succeed())
			})

			// The scale subresource is read through the typed object: the
			// unstructured client cannot carry a typed Scale body.
			fetched := &osrmv1alpha1.OSRMDeployment{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(bare), fetched)).To(Succeed())

			scale := &autoscalingv1.Scale{}
			Expect(k8sClient.SubResource("scale").Get(ctx, fetched, scale)).To(Succeed())
			Expect(scale.Spec.Replicas).To(Equal(int32(1)))
		})
	})
})
