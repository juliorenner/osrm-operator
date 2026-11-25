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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	runtimeconfig "sigs.k8s.io/controller-runtime/pkg/config"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/dataset"
	"github.com/juliorenner/osrm-operator/internal/serving"
	"github.com/juliorenner/osrm-operator/internal/upgrade"
)

// The scaffolding the specs that need a real watch share. Recovering an owned resource
// someone deleted cannot be tested by calling Reconcile — it is the watch that has to
// notice — so those specs run the controller the way cmd/main.go wires it, against the
// API server.

// startDeploymentManager starts the OSRMDeployment controller with its watches and
// stops it when the spec ends. Controller-name validation is skipped because it is
// process-wide: every spec that starts a manager registers the same controller name,
// so the second one to run would be refused, in whichever order the suite runs them.
func startDeploymentManager() {
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:     k8sClient.Scheme(),
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: runtimeconfig.Controller{SkipNameValidation: ptr.To(true)},
	})
	Expect(err).NotTo(HaveOccurred())

	reconciler := &OSRMDeploymentReconciler{
		Client:         mgr.GetClient(),
		APIReader:      mgr.GetAPIReader(),
		Scheme:         mgr.GetScheme(),
		DatasetHandler: dataset.New(mgr.GetClient(), mgr.GetScheme()),
		ServingHandler: serving.New(mgr.GetClient()),
		UpgradeHandler: upgrade.New(&stubResolver{err: errUpstreamDown},
			clocktesting.NewFakeClock(trackingNow)),
		Recorder: events.NewFakeRecorder(100),
	}
	Expect(reconciler.SetupWithManager(mgr)).To(Succeed())

	mgrCtx, stopManager := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		defer GinkgoRecover()
		Expect(mgr.Start(mgrCtx)).To(Succeed())
	}()
	DeferCleanup(func() {
		stopManager()
		Eventually(stopped, time.Minute).Should(BeClosed())
	})
	Expect(mgr.GetCache().WaitForCacheSync(mgrCtx)).To(BeTrue())
}

// seedServableDeployment creates what a serving pass needs: the storage
// prerequisites, the deployment itself, and its target dataset already built. owned
// names the resources the spec expects the operator to create, so they are cleaned up
// beside the seeded ones.
func seedServableDeployment(dep *osrmv1alpha1.OSRMDeployment, owned ...client.Object) {
	bindWhenScheduled := storagev1.VolumeBindingWaitForFirstConsumer
	storageClass := &storagev1.StorageClass{
		ObjectMeta:        metav1.ObjectMeta{Name: dep.Spec.Storage.StorageClassName},
		Provisioner:       testCSIDriver,
		VolumeBindingMode: &bindWhenScheduled,
	}
	Expect(k8sClient.Create(ctx, storageClass)).To(Succeed())
	snapshotClass := defaultSnapshotClass()
	Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, snapshotClass))).To(Succeed())

	Expect(k8sClient.Create(ctx, dep)).To(Succeed())

	// Built after the deployment exists, so its owner reference carries the UID the
	// ownership checks compare against.
	ds := builtDataset(dep)
	built := ds.Status.DeepCopy()
	Expect(k8sClient.Create(ctx, ds)).To(Succeed())
	ds.Status = *built
	Expect(k8sClient.Status().Update(ctx, ds)).To(Succeed())

	DeferCleanup(func() {
		cleanup := []client.Object{
			dep, ds, storageClass, snapshotClass,
			&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
				Name: serving.GetServingName(dep), Namespace: dep.Namespace}},
			&corev1.Service{ObjectMeta: metav1.ObjectMeta{
				Name: serving.GetServiceName(dep), Namespace: dep.Namespace}},
		}
		for _, obj := range append(cleanup, owned...) {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
		}
	})
}

// quiesceDeployment waits until the operator stops writing to the deployment, so that
// anything happening after it was almost certainly woken by what the spec does next.
// Without it a pass still settling could recreate an object the spec just deleted, and
// the spec would pass with no watch at all.
//
// A still resourceVersion is strong evidence rather than proof: an owned-object event
// enqueues a pass for the owner key without touching the deployment, so a queued pass
// is invisible here. The watch specs were therefore measured, not assumed — each was
// run 20 times with its Owns(...) removed and failed 20/20, so in practice nothing
// else wakes a pass once this returns. To re-measure: drop the Owns(...) line for the
// kind under test and run
// `go test ./internal/controller/ -run TestControllers -count=1 -args -ginkgo.focus=recreate`.
func quiesceDeployment(dep *osrmv1alpha1.OSRMDeployment) {
	// Wait until the object exists and has been through a pass at all.
	Eventually(func() string {
		fetched := &osrmv1alpha1.OSRMDeployment{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dep), fetched)).To(Succeed())
		return fetched.ResourceVersion
	}, 30*time.Second, 200*time.Millisecond).ShouldNot(BeEmpty())

	// Then wait for the controller itself to go idle. A settled resourceVersion is not
	// enough: an event on an owned object enqueues a pass that writes nothing to the CR,
	// so the CR can look still while work is queued — and a pass landing after the
	// delete below would recreate the object and let a watch spec pass with no watch at
	// all.
	//
	// Three readings, because no one of them is sufficient. The reconcile counter only
	// moves when a pass RETURNS, so a pass already running is invisible to it for its
	// whole duration; active workers catch exactly that. Queue depth catches work that
	// has been enqueued but not yet picked up. And the counter has to hold still for a
	// window wide enough that a pass starting right after the readings would have been
	// seen. All three come from controller-runtime's own registry, and the manager under
	// test shares this process, so these are its live numbers rather than a proxy.
	Eventually(func(g Gomega) {
		g.Expect(deploymentActiveWorkers()).To(BeZero(), "a reconcile is still running")
		g.Expect(deploymentQueueDepth()).To(BeZero(), "work is still queued")
		before := deploymentReconcileCount()
		g.Consistently(func() float64 {
			return deploymentReconcileCount() + deploymentActiveWorkers() + deploymentQueueDepth()
		}, 3*time.Second, 200*time.Millisecond).Should(Equal(before))
	}, 60*time.Second, time.Second).Should(Succeed())
}

// deploymentReconcileCount is how many passes the OSRMDeployment controller has
// finished, summed over result labels.
func deploymentReconcileCount() float64 {
	return deploymentMetric("controller_runtime_reconcile_total")
}

// deploymentActiveWorkers is how many passes are running right now. The reconcile
// counter cannot see these: it only moves when a pass returns.
func deploymentActiveWorkers() float64 {
	return deploymentMetric("controller_runtime_active_workers")
}

// deploymentQueueDepth is how many items are waiting to be picked up, summed over the
// queue's priority bands.
func deploymentQueueDepth() float64 {
	return deploymentMetric("workqueue_depth")
}

// deploymentMetric sums every sample of name that carries controller=osrmdeployment,
// whether it is a counter or a gauge.
func deploymentMetric(name string) float64 {
	families, err := ctrlmetrics.Registry.Gather()
	Expect(err).NotTo(HaveOccurred())
	total := 0.0
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() != "controller" || label.GetValue() != "osrmdeployment" {
					continue
				}
				total += metric.GetCounter().GetValue() + metric.GetGauge().GetValue()
			}
		}
	}
	return total
}
