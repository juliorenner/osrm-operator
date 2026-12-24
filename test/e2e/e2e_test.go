//go:build e2e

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

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"k8s.io/apimachinery/pkg/util/rand"
	clocktesting "k8s.io/utils/clock/testing"

	"github.com/juliorenner/osrm-operator/internal/compiler"
	"github.com/juliorenner/osrm-operator/internal/upgrade"
	"github.com/juliorenner/osrm-operator/test/utils"
)

// namespace where the project is deployed in
const namespace = "osrm-operator-system"

// serviceAccountName created for the project
const serviceAccountName = "osrm-operator-controller-manager"

// metricsServiceName is the name of the metrics service of the project
const metricsServiceName = "osrm-operator-controller-manager-metrics-service"

// metricsRoleBindingName is the name of the RBAC that will be created to allow get the metrics data
const metricsRoleBindingName = "osrm-operator-metrics-binding"

// curlMetricsPodName scrapes the endpoint before any custom resource exists.
const curlMetricsPodName = "curl-metrics"

// buildMetricsPodName scrapes it again once a real build has finished: a metric with no
// series is not exposed at all, so only then do the operator's own metrics appear.
const buildMetricsPodName = "curl-build-metrics"

// servingMetricsPodName scrapes it a third time, once the deployment serves and has swapped.
const servingMetricsPodName = "curl-serving-metrics"

var _ = Describe("Manager", Ordered, func() {
	var controllerPodName string

	// Before running the tests, set up the environment by creating the namespace,
	// enforce the restricted security policy to the namespace, installing CRDs,
	// and deploying the controller.
	BeforeAll(func() {
		By("creating manager namespace")
		cmd := exec.Command("kubectl", "create", "ns", namespace)
		_, err := utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), "Failed to create namespace")

		By("labeling the namespace to enforce the restricted security policy")
		cmd = exec.Command("kubectl", "label", "--overwrite", "ns", namespace,
			"pod-security.kubernetes.io/enforce=restricted")
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), "Failed to label namespace with restricted policy")

		By("installing CRDs")
		cmd = exec.Command("make", "install")
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), "Failed to install CRDs")

		By("deploying the controller-manager")
		cmd = exec.Command("make", "deploy", fmt.Sprintf("IMG=%s", managerImage))
		_, err = utils.Run(cmd)
		Expect(err).NotTo(HaveOccurred(), "Failed to deploy the controller-manager")
	})

	// After all tests have been executed, clean up by undeploying the controller, uninstalling CRDs,
	// and deleting the namespace.
	AfterAll(func() {
		By("cleaning up the curl pods for metrics")
		cmd := exec.Command("kubectl", "delete", "pod", curlMetricsPodName, buildMetricsPodName,
			servingMetricsPodName, "-n", namespace, "--ignore-not-found")
		_, _ = utils.Run(cmd)

		By("removing the metrics ClusterRoleBinding")
		cmd = exec.Command("kubectl", "delete", "clusterrolebinding", metricsRoleBindingName,
			"--ignore-not-found")
		_, _ = utils.Run(cmd)

		By("undeploying the controller-manager")
		cmd = exec.Command("make", "undeploy")
		_, _ = utils.Run(cmd)

		By("uninstalling CRDs")
		cmd = exec.Command("make", "uninstall")
		_, _ = utils.Run(cmd)

		By("removing manager namespace")
		cmd = exec.Command("kubectl", "delete", "ns", namespace)
		_, _ = utils.Run(cmd)
	})

	// After each test, check for failures and collect logs, events,
	// and pod descriptions for debugging.
	AfterEach(func() {
		specReport := CurrentSpecReport()
		if specReport.Failed() {
			By("Fetching controller manager pod logs")
			cmd := exec.Command("kubectl", "logs", controllerPodName, "-n", namespace)
			controllerLogs, err := utils.Run(cmd)
			if err == nil {
				_, _ = fmt.Fprintf(GinkgoWriter, "Controller logs:\n %s", controllerLogs)
			} else {
				_, _ = fmt.Fprintf(GinkgoWriter, "Failed to get Controller logs: %s", err)
			}

			By("Fetching Kubernetes events")
			cmd = exec.Command("kubectl", "get", "events", "-n", namespace, "--sort-by=.lastTimestamp")
			eventsOutput, err := utils.Run(cmd)
			if err == nil {
				_, _ = fmt.Fprintf(GinkgoWriter, "Kubernetes events:\n%s", eventsOutput)
			} else {
				_, _ = fmt.Fprintf(GinkgoWriter, "Failed to get Kubernetes events: %s", err)
			}

			// A pod that was never created only prints its error; it does not fail the dump.
			for _, podName := range []string{curlMetricsPodName, buildMetricsPodName, servingMetricsPodName} {
				By(fmt.Sprintf("Fetching %s logs", podName))
				metricsOutput, err := getMetricsOutput(podName)
				if err == nil {
					_, _ = fmt.Fprintf(GinkgoWriter, "%s logs:\n %s", podName, metricsOutput)
				} else {
					_, _ = fmt.Fprintf(GinkgoWriter, "Failed to get %s logs: %s", podName, err)
				}
			}

			By("Fetching controller manager pod description")
			cmd = exec.Command("kubectl", "describe", "pod", controllerPodName, "-n", namespace)
			podDescription, err := utils.Run(cmd)
			if err == nil {
				fmt.Println("Pod description:\n", podDescription)
			} else {
				fmt.Println("Failed to describe controller pod")
			}
		}
	})

	SetDefaultEventuallyTimeout(2 * time.Minute)
	SetDefaultEventuallyPollingInterval(time.Second)

	Context("Manager", func() {
		It("should run successfully", func() {
			By("validating that the controller-manager pod is running as expected")
			verifyControllerUp := func(g Gomega) {
				By("getting the name of the controller-manager pod")
				cmd := exec.Command("kubectl", "get",
					"pods", "-l", "control-plane=controller-manager",
					"-o", "go-template={{ range .items }}"+
						"{{ if not .metadata.deletionTimestamp }}"+
						"{{ .metadata.name }}"+
						"{{ \"\\n\" }}{{ end }}{{ end }}",
					"-n", namespace,
				)

				podOutput, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred(), "Failed to retrieve controller-manager pod information")
				podNames := utils.GetNonEmptyLines(podOutput)
				g.Expect(podNames).To(HaveLen(1), "expected 1 controller pod running")
				controllerPodName = podNames[0]
				g.Expect(controllerPodName).To(ContainSubstring("controller-manager"))

				By("validating the pod's status")
				cmd = exec.Command("kubectl", "get",
					"pods", controllerPodName, "-o", "jsonpath={.status.phase}",
					"-n", namespace,
				)
				output, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(Equal("Running"), "Incorrect controller-manager pod status")
			}
			Eventually(verifyControllerUp).Should(Succeed())
		})

		It("should ensure the metrics endpoint is serving metrics", func() {
			By("creating a ClusterRoleBinding for the service account to allow access to metrics")
			// A failed run leaves the cluster behind, because test-e2e aborts before
			// cleanup-test-e2e. This binding is cluster-scoped, so it outlives the
			// namespace teardown and would make the next run fail as AlreadyExists.
			_, _ = utils.Run(exec.Command("kubectl", "delete", "clusterrolebinding",
				metricsRoleBindingName, "--ignore-not-found"))
			cmd := exec.Command("kubectl", "create", "clusterrolebinding", metricsRoleBindingName,
				"--clusterrole=osrm-operator-metrics-reader",
				fmt.Sprintf("--serviceaccount=%s:%s", namespace, serviceAccountName),
			)
			_, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred(), "Failed to create ClusterRoleBinding")

			By("validating that the metrics service is available")
			cmd = exec.Command("kubectl", "get", "service", metricsServiceName, "-n", namespace)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred(), "Metrics service should exist")

			By("ensuring the controller pod is ready")
			verifyControllerPodReady := func(g Gomega) {
				cmd := exec.Command("kubectl", "get", "pod", controllerPodName, "-n", namespace,
					"-o", "jsonpath={.status.conditions[?(@.type=='Ready')].status}")
				output, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(Equal("True"), "Controller pod not ready")
			}
			Eventually(verifyControllerPodReady, 3*time.Minute, time.Second).Should(Succeed())

			By("verifying that the controller manager is serving the metrics server")
			verifyMetricsServerStarted := func(g Gomega) {
				cmd := exec.Command("kubectl", "logs", controllerPodName, "-n", namespace)
				output, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(ContainSubstring("Serving metrics server"),
					"Metrics server not yet started")
			}
			Eventually(verifyMetricsServerStarted, 3*time.Minute, time.Second).Should(Succeed())

			// +kubebuilder:scaffold:e2e-metrics-webhooks-readiness

			By("creating the curl-metrics pod to access the metrics endpoint")
			runCurlMetricsPod(curlMetricsPodName)

			By("getting the metrics by checking curl-metrics logs")
			verifyMetricsAvailable := func(g Gomega) {
				metricsOutput, err := getMetricsOutput(curlMetricsPodName)
				g.Expect(err).NotTo(HaveOccurred(), "Failed to retrieve logs from curl pod")
				g.Expect(metricsOutput).NotTo(BeEmpty())
				g.Expect(metricsOutput).To(MatchRegexp(`(?m)^HTTP/1\.1 200 OK`))
			}
			Eventually(verifyMetricsAvailable, 2*time.Minute).Should(Succeed())
		})

		// +kubebuilder:scaffold:e2e-webhooks-checks
	})

	// Reaching Compiling is the cheapest end-to-end proof that the cluster's snapshot
	// stack is installed: Step 0's build-prereq gate resolves both the StorageClass and
	// the VolumeSnapshotClass before anything is provisioned, so a dataset past that gate
	// has cleared both. It also needs no source extract — the compile Job only has to
	// exist for the handler to report JobRunning — so the spec stays fast and offline.
	Context("OSRMDataset", func() {
		const datasetNamespace = "osrm-e2e"
		const datasetName = "e2e-monaco"
		const datasetLabelSelector = "osrm.juliorenner/dataset=" + datasetName

		// createdDatasetNamespace gates the teardown below, mirroring the suite's
		// shouldCleanupCertManager: only remove what this run created.
		var createdDatasetNamespace bool

		BeforeAll(func() {
			By("creating the dataset namespace")
			cmd := exec.Command("kubectl", "create", "ns", datasetNamespace)
			_, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred(), "Failed to create the dataset namespace")
			createdDatasetNamespace = true
		})

		// Ginkgo runs AfterAll even when BeforeAll failed, so a pre-existing namespace of
		// the same name — a developer's own, or a previous aborted run's — would otherwise
		// be deleted here along with its datasets, PVCs and snapshots. Deleting without
		// --wait keeps a retained cluster reusable: the next run's create would hit
		// AlreadyExists while the namespace was still Terminating.
		AfterAll(func() {
			if !createdDatasetNamespace {
				return
			}
			By("removing the dataset namespace")
			cmd := exec.Command("kubectl", "delete", "ns", datasetNamespace, "--ignore-not-found")
			_, _ = utils.Run(cmd)
		})

		// The suite-level AfterEach dumps only the operator's namespace, so a failure here
		// would otherwise surface with nothing from the dataset's own namespace.
		AfterEach(func() {
			if !CurrentSpecReport().Failed() {
				return
			}
			dumpNamespace(datasetNamespace)
		})

		It("should clear the build-prereq gate and create the compile Job", func() {
			By("applying an OSRMDataset")
			manifest := filepath.Join(GinkgoT().TempDir(), "osrmdataset.yaml")
			Expect(os.WriteFile(manifest, []byte(datasetManifest(datasetName)), os.FileMode(0o644))).
				To(Succeed(), "Failed to write the OSRMDataset manifest")
			cmd := exec.Command("kubectl", "apply", "-n", datasetNamespace, "-f", manifest)
			_, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred(), "Failed to apply the OSRMDataset")

			By("waiting for the dataset to report Ready=False with reason Compiling")
			verifyCompiling := func(g Gomega) {
				cmd := exec.Command("kubectl", "get", "osrmdataset", datasetName,
					"-n", datasetNamespace,
					"-o", "jsonpath={.status.conditions[?(@.type=='Ready')].reason}")
				output, err := utils.Run(cmd)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(output).To(Equal("Compiling"),
					"dataset did not reach Compiling; a StorageClassNotFound, SnapshotAPIMissing or "+
						"SnapshotClassNotFound reason means the cluster's snapshot stack is missing")
			}
			Eventually(verifyCompiling, 2*time.Minute).Should(Succeed())

			By("verifying the compile Job was created")
			cmd = exec.Command("kubectl", "get", "job", "-n", datasetNamespace,
				"-l", datasetLabelSelector, "-o", "jsonpath={.items[*].metadata.name}")
			output, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())
			Expect(output).To(Equal(datasetName+"-compile"), "expected exactly one compile Job")

			By("verifying the build PVC was created")
			cmd = exec.Command("kubectl", "get", "pvc", "-n", datasetNamespace,
				"-l", datasetLabelSelector, "-o", "jsonpath={.items[*].metadata.name}")
			output, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())
			Expect(output).NotTo(BeEmpty(), "expected a build PVC for the dataset")
		})

		It("should reconcile without hitting an RBAC denial", func() {
			cmd := exec.Command("kubectl", "logs", controllerPodName, "-n", namespace)
			output, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred(), "Failed to get controller logs")
			Expect(output).NotTo(ContainSubstring("is forbidden"),
				"the controller hit an RBAC denial, so its markers are missing a verb (ADR-0006)")
		})
	})

	// These specs build europe/monaco for real — 707KB of source and a 23MB engine
	// image, so a complete build is seconds of CPU rather than the hours a continent
	// would take. That buys the coverage the Compiling specs above cannot reach: a
	// finished snapshot, pods actually answering /route, and a swap between two
	// datasets. The cost is a dependency on download.geofabrik.de being reachable.
	Context("real build", Ordered, func() {
		const buildNamespace = "osrm-e2e-build"
		const deploymentName = "e2e-serving"
		const datasetName = "e2e-build"

		// Geofabrik keeps dated extracts for about a week, so the dates cannot be
		// literals: a hardcoded one turns into SourceNotFound within days. Both are
		// resolved against upstream when the suite runs.
		var latestDate, previousDate string
		var createdBuildNamespace bool

		BeforeAll(func() {
			By("resolving the dates upstream actually serves")
			var err error
			latestDate, previousDate, err = resolveTwoSourceDates(buildRegion)
			Expect(err).NotTo(HaveOccurred(),
				"could not resolve two dated extracts for %s; upstream may be unreachable", buildRegion)
			_, _ = fmt.Fprintf(GinkgoWriter, "resolved sourceDates: latest=%s previous=%s\n",
				latestDate, previousDate)

			By("creating the build namespace")
			cmd := exec.Command("kubectl", "create", "ns", buildNamespace)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred(), "Failed to create the build namespace")
			createdBuildNamespace = true
		})

		AfterAll(func() {
			if !createdBuildNamespace {
				return
			}
			By("removing the build namespace")
			cmd := exec.Command("kubectl", "delete", "ns", buildNamespace, "--ignore-not-found")
			_, _ = utils.Run(cmd)
		})

		AfterEach(func() {
			if !CurrentSpecReport().Failed() {
				return
			}
			dumpNamespace(buildNamespace)
		})

		It("should build a dataset through to a ready snapshot", func() {
			By("applying an OSRMDataset pinned to the newest upstream date")
			applyManifest(buildNamespace, buildDatasetManifest(datasetName, latestDate))

			By("waiting for the build to finish")
			Eventually(func(g Gomega) {
				g.Expect(conditionReason(g, buildNamespace, "osrmdataset", datasetName, "Ready")).
					To(Equal("Succeeded"), "build did not succeed; see the compile Job's logs")
				g.Expect(conditionStatus(g, buildNamespace, "osrmdataset", datasetName, "Finished")).
					To(Equal("True"))
			}, buildTimeout, 5*time.Second).Should(Succeed())

			By("verifying the snapshot is ready to use")
			Eventually(func(g Gomega) {
				out := kubectlOut(g, "get", "volumesnapshot", "-n", buildNamespace,
					"-l", "osrm.juliorenner/dataset="+datasetName,
					"-o", "jsonpath={.items[*].status.readyToUse}")
				g.Expect(out).To(Equal("true"), "the dataset's VolumeSnapshot is not readyToUse")
			}, 5*time.Minute, 5*time.Second).Should(Succeed())

			// ADR-0009 orders the build PVC's delete before Finished, and that ordering is
			// what this asserts. The object itself outlives the assertion: Kubernetes holds
			// kubernetes.io/pvc-protection while the compile pod exists, and the pod lives
			// as long as its Job, so the PVC stays Terminating for the Job's TTL. Asserting
			// the deletionTimestamp checks the part the operator controls.
			By("verifying the build PVC was marked for deletion before Finished")
			Eventually(func(g Gomega) {
				out := kubectlOut(g, "get", "pvc", "-n", buildNamespace,
					"-l", "osrm.juliorenner/dataset="+datasetName,
					"-o", "jsonpath={.items[*].metadata.deletionTimestamp}")
				g.Expect(out).NotTo(BeEmpty(),
					"the build PVC was never deleted, so the disk behind it leaks (ADR-0009)")
			}, 2*time.Minute, 5*time.Second).Should(Succeed())
		})

		// Runs after the build spec above, so the dataset has finished: the counter has its
		// zero series from the first pass and the Succeeded one has moved to 1, once.
		It("should count the finished build on the metrics endpoint", func() {
			By("scraping the metrics endpoint")
			expectManagerNotRestarted(controllerPodName)
			runCurlMetricsPod(buildMetricsPodName)

			metricsOutput, err := getMetricsOutput(buildMetricsPodName)
			Expect(err).NotTo(HaveOccurred(), "Failed to retrieve logs from the curl pod")
			expectManagerNotRestarted(controllerPodName)
			Expect(metricsOutput).To(ContainSubstring("osrm_dataset_builds_total"))
			Expect(metricsOutput).To(MatchRegexp(
				`(?m)^osrm_dataset_builds_total\{[^}]*namespace="%s"[^}]*reason="Succeeded"[^}]*\} 1$`,
				buildNamespace), "the finished build was not counted exactly once")
		})

		It("should serve routes from the finished dataset", func() {
			By("applying an OSRMDeployment on the same date")
			applyManifest(buildNamespace, buildDeploymentManifest(deploymentName, latestDate))

			By("waiting for the deployment to report Ready")
			Eventually(func(g Gomega) {
				g.Expect(conditionStatus(g, buildNamespace, "osrmdeployment", deploymentName, "Ready")).
					To(Equal("True"))
			}, buildTimeout, 5*time.Second).Should(Succeed())

			By("verifying the serving Deployment and Service exist")
			Eventually(func(g Gomega) {
				ready := kubectlOut(g, "get", "deployment", deploymentName, "-n", buildNamespace,
					"-o", "jsonpath={.status.readyReplicas}")
				g.Expect(ready).To(Equal("1"), "no serving pod is ready")
			}, 5*time.Minute, 5*time.Second).Should(Succeed())
			out, err := utils.Run(exec.Command("kubectl", "get", "service", deploymentName,
				"-n", buildNamespace, "-o", "jsonpath={.spec.type}"))
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(Equal("ClusterIP"), "the Service should stay ClusterIP (ADR-0010)")

			By("asking the serving pods for a real route")
			Eventually(func(g Gomega) {
				g.Expect(routeResponse(buildNamespace, deploymentName)).To(ContainSubstring(`"code":"Ok"`),
					"osrm-routed did not answer the route request")
			}, 5*time.Minute, 10*time.Second).Should(Succeed())
		})

		It("should swap to a second dataset and keep the superseded one for rollback", func() {
			By("recording the dataset currently served")
			servedBefore, err := utils.Run(exec.Command("kubectl", "get", "osrmdeployment", deploymentName,
				"-n", buildNamespace, "-o", "jsonpath={.status.served.dataset}"))
			Expect(err).NotTo(HaveOccurred())
			Expect(servedBefore).NotTo(BeEmpty(), "nothing is served yet, so there is no swap to make")

			By("repointing the deployment at the previous date")
			_, err = utils.Run(exec.Command("kubectl", "patch", "osrmdeployment", deploymentName,
				"-n", buildNamespace, "--type=merge",
				"-p", fmt.Sprintf(`{"spec":{"dataset":{"sourceDate":%q}}}`, previousDate)))
			Expect(err).NotTo(HaveOccurred(), "Failed to patch the sourceDate")

			By("waiting for the swap to complete")
			Eventually(func(g Gomega) {
				g.Expect(conditionStatus(g, buildNamespace, "osrmdeployment", deploymentName,
					"DatasetUpToDate")).To(Equal("True"), "the swap did not complete")
				served := kubectlOut(g, "get", "osrmdeployment", deploymentName, "-n", buildNamespace,
					"-o", "jsonpath={.status.served.sourceDate}")
				g.Expect(served).To(Equal(previousDate), "the pods still serve the old date")
			}, buildTimeout, 5*time.Second).Should(Succeed())

			By("verifying the superseded dataset is kept and listed in the history")
			Eventually(func(g Gomega) {
				out := kubectlOut(g, "get", "osrmdataset", "-n", buildNamespace,
					"-o", "jsonpath={.items[*].metadata.name}")
				g.Expect(out).To(ContainSubstring(servedBefore),
					"the superseded dataset was deleted, so a rollback would rebuild it")
				kept := kubectlOut(g, "get", "osrmdeployment", deploymentName, "-n", buildNamespace,
					"-o", "jsonpath={.status.history[0].dataset}")
				g.Expect(kept).To(Equal(servedBefore), "status.history does not list the superseded dataset")
			}, 5*time.Minute, 5*time.Second).Should(Succeed())

			By("asking the swapped pods for a route")
			Eventually(func(g Gomega) {
				g.Expect(routeResponse(buildNamespace, deploymentName)).To(ContainSubstring(`"code":"Ok"`))
			}, 5*time.Minute, 10*time.Second).Should(Succeed())
		})

		// Runs after the swap spec above: the first dataset served counted no swap, and the
		// swap to the previous date counted one.
		It("should report the serving deployment and its swap on the metrics endpoint", func() {
			By("scraping the metrics endpoint")
			expectManagerNotRestarted(controllerPodName)
			runCurlMetricsPod(servingMetricsPodName)

			metricsOutput, err := getMetricsOutput(servingMetricsPodName)
			Expect(err).NotTo(HaveOccurred(), "Failed to retrieve logs from the curl pod")
			expectManagerNotRestarted(controllerPodName)
			Expect(metricsOutput).To(MatchRegexp(
				`(?m)^osrm_deployment_condition\{name="%s",namespace="%s",reason="Ready",status="True",type="Ready"\} 1$`,
				deploymentName, buildNamespace), "the Ready condition gauge is missing")
			Expect(metricsOutput).To(MatchRegexp(
				`(?m)^osrm_deployment_swaps_total\{name="%s",namespace="%s",result="completed"\} 1$`,
				deploymentName, buildNamespace), "the swap was not counted exactly once")
		})

		// Runs after the metrics spec, so the swap count above stays one.
		It("should roll back to the kept dataset without a rebuild", func() {
			jobsBefore, err := utils.Run(exec.Command("kubectl", "get", "jobs", "-n", buildNamespace,
				"-o", "jsonpath={.items[*].metadata.name}"))
			Expect(err).NotTo(HaveOccurred())
			datasetsBefore, err := utils.Run(exec.Command("kubectl", "get", "osrmdataset", "-n", buildNamespace,
				"-o", "jsonpath={.items[*].metadata.name}"))
			Expect(err).NotTo(HaveOccurred())
			servedBefore, err := utils.Run(exec.Command("kubectl", "get", "osrmdeployment", deploymentName,
				"-n", buildNamespace, "-o", "jsonpath={.status.served.dataset}"))
			Expect(err).NotTo(HaveOccurred())

			By("setting the date back to the kept dataset's")
			_, err = utils.Run(exec.Command("kubectl", "patch", "osrmdeployment", deploymentName,
				"-n", buildNamespace, "--type=merge",
				"-p", fmt.Sprintf(`{"spec":{"dataset":{"sourceDate":%q}}}`, latestDate)))
			Expect(err).NotTo(HaveOccurred(), "Failed to patch the sourceDate")

			By("waiting for the swap back to complete")
			Eventually(func(g Gomega) {
				g.Expect(conditionReason(g, buildNamespace, "osrmdeployment", deploymentName,
					"DatasetUpToDate")).To(Equal("UpToDate"), "the rollback did not complete")
				served := kubectlOut(g, "get", "osrmdeployment", deploymentName, "-n", buildNamespace,
					"-o", "jsonpath={.status.served.sourceDate}")
				g.Expect(served).To(Equal(latestDate), "the pods still serve the date rolled back from")
			}, 5*time.Minute, 5*time.Second).Should(Succeed())

			By("verifying no dataset and no compile Job were created, and the swapped-off dataset is kept")
			Expect(utils.Run(exec.Command("kubectl", "get", "jobs", "-n", buildNamespace,
				"-o", "jsonpath={.items[*].metadata.name}"))).To(Equal(jobsBefore), "a rollback started a build")
			Expect(utils.Run(exec.Command("kubectl", "get", "osrmdataset", "-n", buildNamespace,
				"-o", "jsonpath={.items[*].metadata.name}"))).To(Equal(datasetsBefore), "a rollback changed the datasets")
			Expect(utils.Run(exec.Command("kubectl", "get", "osrmdeployment", deploymentName, "-n", buildNamespace,
				"-o", "jsonpath={.status.history[0].dataset}"))).To(Equal(servedBefore),
				"the dataset rolled away from is not the kept one")

			By("asking the rolled-back pods for a route")
			Eventually(func(g Gomega) {
				g.Expect(routeResponse(buildNamespace, deploymentName)).To(ContainSubstring(`"code":"Ok"`))
			}, 5*time.Minute, 10*time.Second).Should(Succeed())
		})
	})
})

const (
	// buildRegion is the smallest Geofabrik extract that still routes: ~707KB, so a
	// full osrm-extract/osrm-contract cycle is seconds rather than hours.
	buildRegion = "europe/monaco"

	// buildTimeout covers a download, a compile, a snapshot and a rollout. Generous
	// because a cold run also pulls the engine image onto the node.
	buildTimeout = 15 * time.Minute

	// routeQuery is two points inside Monaco, so a successful build can answer it.
	routeQuery = "/route/v1/driving/7.4197,43.7312;7.4256,43.7384?overview=false"

	// resolveProbeTimeout bounds one upstream probe. Well above the sub-second a
	// present extract takes, because a probe that misses is answered far more slowly
	// and a timeout aborts the whole resolution rather than trying the next day.
	resolveProbeTimeout = 60 * time.Second

	// resolveBudget bounds resolving both dates, however many probes that takes.
	resolveBudget = 5 * time.Minute
)

// resolveTwoSourceDates returns two dated extracts upstream actually serves: the
// newer one the build and serving specs use, and an older one the swap spec moves
// to. It reuses the operator's own resolver rather than probing upstream again.
//
// Both resolutions start a day in the past, not today. Geofabrik answers a request
// for a file that exists in well under a second but takes tens of seconds to answer
// one that does not, and today's extract is usually not published yet — so starting
// at today means the first probe is the slow case every time. Starting at yesterday
// makes the common path two fast requests, which also keeps this suite's load on a
// free service to a minimum.
func resolveTwoSourceDates(region string) (newer, older string, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), resolveBudget)
	defer cancel()

	client := &http.Client{Timeout: resolveProbeTimeout}

	// One day per call, so a day upstream does not serve is skipped instead of
	// ending the search: LatestSourceDate stops its walk on any transport error,
	// and a missing day is exactly the slow case that can time out.
	probeDay := func(daysBack int) (string, bool) {
		resolver := upgrade.NewGeofabrikResolver(client, compiler.GeofabrikBaseURL,
			clocktesting.NewFakeClock(time.Now().UTC().AddDate(0, 0, -daysBack)))
		resolver.ProbeDays = 1
		date, probeErr := resolver.LatestSourceDate(ctx, region)
		if probeErr != nil {
			_, _ = fmt.Fprintf(GinkgoWriter, "no usable extract %d day(s) back: %v\n", daysBack, probeErr)
			return "", false
		}
		return date, true
	}

	var found []string
	for daysBack := 1; daysBack <= upgrade.DefaultProbeDays && len(found) < 2; daysBack++ {
		date, ok := probeDay(daysBack)
		if !ok {
			continue
		}
		if len(found) == 0 || date != found[0] {
			found = append(found, date)
		}
	}
	if len(found) < 2 {
		return "", "", fmt.Errorf("found %d dated extract(s) for %s within %d days; the swap needs two",
			len(found), region, upgrade.DefaultProbeDays)
	}
	return found[0], found[1], nil
}

// routeResponse asks the serving Service for a route from inside the cluster, which
// is the only way to reach a ClusterIP (ADR-0010 keeps ingress out of the operator).
func routeResponse(ns, name string) (string, error) {
	url := fmt.Sprintf("http://%s.%s.svc.cluster.local%s", name, ns, routeQuery)
	cmd := exec.Command("kubectl", "run", "route-check-"+rand.String(5),
		"-n", ns, "--rm", "--attach", "--restart=Never", "--quiet",
		"--image=curlimages/curl:8.11.1", "--command", "--",
		"curl", "-sS", "--max-time", "20", url)
	return utils.Run(cmd)
}

// applyManifest writes a manifest to a temp file and applies it, so a failure names
// a file a reader can open rather than a here-doc.
func applyManifest(ns, manifest string) {
	path := filepath.Join(GinkgoT().TempDir(), "manifest.yaml")
	ExpectWithOffset(1, os.WriteFile(path, []byte(manifest), os.FileMode(0o644))).To(Succeed())
	_, err := utils.Run(exec.Command("kubectl", "apply", "-n", ns, "-f", path))
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed to apply manifest:\n%s", manifest)
}

// kubectlOut runs kubectl inside an Eventually block, failing that attempt rather
// than the spec so the poll keeps going while a resource is still appearing.
func kubectlOut(g Gomega, args ...string) string {
	out, err := utils.Run(exec.Command("kubectl", args...))
	g.Expect(err).NotTo(HaveOccurred())
	return out
}

// conditionStatus reads one condition's status (True/False) off any of our kinds.
func conditionStatus(g Gomega, ns, kind, name, condition string) string {
	return kubectlOut(g, "get", kind, name, "-n", ns, "-o",
		fmt.Sprintf("jsonpath={.status.conditions[?(@.type=='%s')].status}", condition))
}

// conditionReason reads one condition's reason, which carries the verdict our
// conventions put the detail in (ADR-0001).
func conditionReason(g Gomega, ns, kind, name, condition string) string {
	return kubectlOut(g, "get", kind, name, "-n", ns, "-o",
		fmt.Sprintf("jsonpath={.status.conditions[?(@.type=='%s')].reason}", condition))
}

// dumpNamespace prints what a reader needs to diagnose a failed build: the objects,
// their events, and the compile Job's logs.
func dumpNamespace(ns string) {
	for _, args := range [][]string{
		{"get", "osrmdataset,osrmdeployment,pods,pvc,job,volumesnapshot,deployment,svc", "-n", ns},
		{"describe", "osrmdataset", "-n", ns},
		{"describe", "osrmdeployment", "-n", ns},
		{"get", "events", "-n", ns, "--sort-by=.lastTimestamp"},
		{"logs", "-n", ns, "-l", "app.kubernetes.io/name=osrm", "--all-containers", "--tail=100"},
	} {
		out, err := utils.Run(exec.Command("kubectl", args...))
		if err != nil {
			out = err.Error()
		}
		_, _ = fmt.Fprintf(GinkgoWriter, "kubectl %s:\n%s\n", strings.Join(args, " "), out)
	}
}

// buildDatasetManifest returns a standalone OSRMDataset for a real compile.
func buildDatasetManifest(name, sourceDate string) string {
	return fmt.Sprintf(`apiVersion: osrm.juliorenner/v1alpha1
kind: OSRMDataset
metadata:
  name: %s
spec:
  region: %q
  profile: "car"
  sourceDate: %q
  storage:
    storageClassName: csi-hostpath-sc
    snapshotClassName: csi-hostpath-snapclass
    size: 2Gi
`, name, buildRegion, sourceDate)
}

// buildDeploymentManifest returns an OSRMDeployment serving one replica of the
// dataset for sourceDate.
func buildDeploymentManifest(name, sourceDate string) string {
	return fmt.Sprintf(`apiVersion: osrm.juliorenner/v1alpha1
kind: OSRMDeployment
metadata:
  name: %s
spec:
  dataset:
    region: %q
    profile: "car"
    backendVersion: "v6.0.0"
    sourceDate: %q
  serving:
    replicas: 1
  storage:
    storageClassName: csi-hostpath-sc
    snapshotClassName: csi-hostpath-snapclass
    size: 2Gi
`, name, buildRegion, sourceDate)
}

// datasetManifest returns an OSRMDataset that references the snapshot-capable storage
// `make kind-install-snapshot` provisions. The size is the smallest the build PVC needs,
// since the compile never runs to completion here.
func datasetManifest(name string) string {
	return fmt.Sprintf(`apiVersion: osrm.juliorenner/v1alpha1
kind: OSRMDataset
metadata:
  name: %s
spec:
  region: "europe/monaco"
  profile: "car"
  sourceDate: "260815"
  storage:
    storageClassName: csi-hostpath-sc
    snapshotClassName: csi-hostpath-snapclass
    size: 1Gi
`, name)
}

// curlMetricsCommand builds the retry loop the curl-metrics pod runs. It is assembled
// here rather than inline in the pod override because that override is a raw string
// literal: a line break inside it would change the JSON, not just the formatting.
// The shell inside the pod reads the pod's own mounted token, so the token never reaches
// a command line this suite logs; a JWT holds no spaces, so the substitution needs no quotes.
// -D - prints only the response headers, for the status line; -v would also print the
// request's Authorization header, and the failure dump prints these logs.
func curlMetricsCommand() string {
	return fmt.Sprintf("for i in $(seq 1 30); do "+
		"curl -sS -D - -k "+
		"--oauth2-bearer $(cat /var/run/secrets/kubernetes.io/serviceaccount/token) "+
		"https://%s.%s.svc.cluster.local:8443/metrics "+
		"&& exit 0 || sleep 2; done; exit 1",
		metricsServiceName, namespace)
}

// runCurlMetricsPod starts a pod that scrapes the metrics endpoint as the manager's
// service account and waits for it to finish. Its logs then hold the scrape: read them
// with getMetricsOutput.
func runCurlMetricsPod(podName string) {
	cmd := exec.Command("kubectl", "run", podName, "--restart=Never",
		"--namespace", namespace,
		"--image=curlimages/curl:latest",
		"--overrides",
		fmt.Sprintf(`{
			"spec": {
				"containers": [{
					"name": "curl",
					"image": "curlimages/curl:latest",
					"command": ["/bin/sh", "-c"],
					"args": ["%s"],
					"securityContext": {
						"readOnlyRootFilesystem": true,
						"allowPrivilegeEscalation": false,
						"capabilities": {
							"drop": ["ALL"]
						},
						"runAsNonRoot": true,
						"runAsUser": 1000,
						"seccompProfile": {
							"type": "RuntimeDefault"
						}
					}
				}],
				"serviceAccountName": "%s"
			}
		}`, curlMetricsCommand(), serviceAccountName))
	_, err := utils.Run(cmd)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed to create the %s pod", podName)

	By(fmt.Sprintf("waiting for the %s pod to complete", podName))
	verifyCurlUp := func(g Gomega) {
		cmd := exec.Command("kubectl", "get", "pods", podName,
			"-o", "jsonpath={.status.phase}",
			"-n", namespace)
		output, err := utils.Run(cmd)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(output).To(Equal("Succeeded"), "curl pod in wrong status")
	}
	EventuallyWithOffset(1, verifyCurlUp, 5*time.Minute).Should(Succeed())
}

// expectManagerNotRestarted fails when the manager container has restarted. The counters
// live in its memory, so an exact count read after a restart would look like a miscount.
func expectManagerNotRestarted(podName string) {
	restarts, err := utils.Run(exec.Command("kubectl", "get", "pod", podName, "-n", namespace,
		"-o", "jsonpath={.status.containerStatuses[?(@.name=='manager')].restartCount}"))
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed to read the manager's restart count")
	ExpectWithOffset(1, restarts).To(Equal("0"),
		"the manager restarted, counters reset; this is not a miscount")
}

// getMetricsOutput returns the logs of a pod started by runCurlMetricsPod.
func getMetricsOutput(podName string) (string, error) {
	By(fmt.Sprintf("getting the %s logs", podName))
	cmd := exec.Command("kubectl", "logs", podName, "-n", namespace)
	return utils.Run(cmd)
}
