package serving

import (
	"context"
	"errors"
	"strings"
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/dataset"
	"github.com/juliorenner/osrm-operator/internal/snapshot"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// ---------------------------------------------------------------------------
// Fixtures: datasets the deployment controls, live serving Deployments with a
// chosen rollout status, and the persisted swap verdict.
// ---------------------------------------------------------------------------

const (
	// ownerKind is the controller owner every fixture dataset is stamped with.
	ownerKind         = "OSRMDeployment"
	servedDatasetName = "croatia-routing-served"
	stalledMessage    = `ReplicaSet "croatia-routing-7d4f9c" has timed out progressing.`
)

// ownedDatasetNamed is a dataset the deployment controls, not built yet.
func ownedDatasetNamed(dep *osrmv1alpha1.OSRMDeployment, name string) *osrmv1alpha1.OSRMDataset {
	ds := newBuiltDataset()
	ds.Name = name
	ds.UID = types.UID("uid-" + name)
	ds.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: osrmv1alpha1.GroupVersion.String(),
		Kind:       ownerKind,
		Name:       dep.Name,
		UID:        dep.UID,
		Controller: ptr.To(true),
	}}
	return ds
}

// builtDatasetNamed is an ownedDatasetNamed whose build succeeded.
func builtDatasetNamed(dep *osrmv1alpha1.OSRMDeployment, name string) *osrmv1alpha1.OSRMDataset {
	ds := ownedDatasetNamed(dep, name)
	for _, condType := range []osrmv1alpha1.OSRMDatasetConditionName{
		osrmv1alpha1.ConditionReady, osrmv1alpha1.ConditionFinished,
	} {
		meta.SetStatusCondition(&ds.Status.Conditions, metav1.Condition{
			Type: string(condType), Status: metav1.ConditionTrue,
			Reason: string(osrmv1alpha1.ReasonSucceeded), Message: "Dataset built",
		})
	}
	return ds
}

// liveDeployment is the serving Deployment as the builder renders it for ds, with a
// caller-chosen rollout status.
func liveDeployment(t *testing.T, dep *osrmv1alpha1.OSRMDeployment, ds *osrmv1alpha1.OSRMDataset,
	status appsv1.DeploymentStatus) *appsv1.Deployment {
	t.Helper()
	live := buildDeployment(t, dep, ds)
	live.Status = status
	return live
}

// Rollout statuses at one replica. The high observedGeneration keeps the verdicts
// stable across the fake client's generation bumps.
var (
	completeRollout   = appsv1.DeploymentStatus{ObservedGeneration: 999, Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}
	incompleteRollout = appsv1.DeploymentStatus{ObservedGeneration: 999, Replicas: 2, UpdatedReplicas: 1, AvailableReplicas: 1}
	stalledRollout    = appsv1.DeploymentStatus{
		ObservedGeneration: 999, Replicas: 2, UpdatedReplicas: 1, AvailableReplicas: 1,
		Conditions: []appsv1.DeploymentCondition{{
			Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse,
			Reason: progressDeadlineExceededReason, Message: stalledMessage,
		}},
	}
)

// withSwapFailed seeds the failed swap a previous pass's revert leaves behind:
// the SwapFailed reason and the target dataset it gave up on.
func withSwapFailed(dep *osrmv1alpha1.OSRMDeployment) *osrmv1alpha1.OSRMDeployment {
	meta.SetStatusCondition(&dep.Status.Conditions, metav1.Condition{
		Type:               string(osrmv1alpha1.DeployConditionDatasetUpToDate),
		Status:             metav1.ConditionFalse,
		Reason:             string(osrmv1alpha1.DeployReasonSwapFailed),
		ObservedGeneration: dep.Generation,
		Message:            "Swap to the target dataset was given up on; serving the previous dataset",
	})
	dep.Status.DatasetSwap.FailedDataset = dataset.GetTargetDatasetName(dep)
	return dep
}

// withSwapFailedFromAnOlderOperator seeds the SwapFailed an operator from before
// status.datasetSwap.failedDataset existed leaves behind: the reason, and no dataset named.
func withSwapFailedFromAnOlderOperator(dep *osrmv1alpha1.OSRMDeployment) *osrmv1alpha1.OSRMDeployment {
	withSwapFailed(dep)
	dep.Status.DatasetSwap.FailedDataset = ""
	return dep
}

func snapshotOf(t *testing.T, deploy *appsv1.Deployment) string {
	t.Helper()
	name, ok := ServedSnapshotName(deploy)
	if !ok {
		t.Fatal("Deployment has no snapshot-backed volume")
	}
	return name
}

// ---------------------------------------------------------------------------
// decideSwap: the rule order is the contract.
// ---------------------------------------------------------------------------

func TestDecideSwap(t *testing.T) {
	dep := newDeployment()
	served := builtDatasetNamed(dep, servedDatasetName)
	target := builtDatasetNamed(dep, dataset.GetTargetDatasetName(dep))
	liveOnServed := liveDeployment(t, dep, served, completeRollout)
	stalledOnTarget := liveDeployment(t, dep, target, stalledRollout)
	stalledOnServed := liveDeployment(t, dep, served, stalledRollout)
	zeroUpdated := stalledRollout
	zeroUpdated.UpdatedReplicas = 0
	notYetAPodOnTarget := liveDeployment(t, dep, target, zeroUpdated)
	failedSwap := withSwapFailed(newDeployment())
	failedThenRescaled := withSwapFailed(newDeployment())
	failedThenRescaled.Generation++
	failedThenRescaled.Spec.Serving.Replicas = ptr.To(int32(5))
	failedThenScaledToZero := withSwapFailed(newDeployment())
	failedThenScaledToZero.Generation++
	failedThenScaledToZero.Spec.Serving.Replicas = ptr.To(int32(0))
	failedForAnotherDataset := withSwapFailed(newDeployment())
	failedForAnotherDataset.Status.DatasetSwap.FailedDataset = "croatia-routing-other"
	failedSwapFromAnOlderOperator := withSwapFailedFromAnOlderOperator(newDeployment())
	failedSwapFromAnOlderOperatorAtZero := withSwapFailedFromAnOlderOperator(newDeployment())
	failedSwapFromAnOlderOperatorAtZero.Spec.Serving.Replicas = ptr.To(int32(0))

	for _, tc := range []struct {
		name           string
		dep            *osrmv1alpha1.OSRMDeployment
		served, target *osrmv1alpha1.OSRMDataset
		live           *appsv1.Deployment
		wantPayload    *osrmv1alpha1.OSRMDataset
		wantPhase      SwapPhase
		wantDetail     string
	}{
		{"no servable target and nothing served applies nothing",
			dep, nil, nil, nil, nil, SwapBlocked, ""},
		{"no servable target keeps serving",
			dep, served, nil, liveOnServed, served, SwapBlocked, ""},
		{"nothing served applies the target",
			dep, nil, target, nil, target, SwapProceeding, ""},
		{"nothing served ignores a persisted SwapFailed",
			failedSwap, nil, target, nil, target, SwapProceeding, ""},
		{"nothing served does not revert a stalled first rollout",
			dep, nil, target, stalledOnTarget, target, SwapProceeding, ""},
		{"a failed swap blocks the target before stall detection, with no detail",
			failedSwap, served, target, stalledOnTarget, served, SwapFailed, ""},
		{"a stalled rollout toward the target reverts with the cause",
			dep, served, target, stalledOnTarget, served, SwapRetryPending,
			progressDeadlineExceededReason + ": " + stalledMessage},
		{"a stall while the template is still on the served dataset is not a swap stall",
			dep, served, target, stalledOnServed, target, SwapProceeding, ""},
		{"a timeout with no pod for the new template yet is not a stall",
			dep, served, target, notYetAPodOnTarget, target, SwapProceeding, ""},
		{"a replica count change keeps a persisted SwapFailed",
			failedThenRescaled, served, target, liveOnServed, served, SwapFailed, ""},
		{"a scale to zero keeps a persisted SwapFailed",
			failedThenScaledToZero, served, target, liveOnServed, served, SwapFailed, ""},
		{"a failed swap to another dataset does not block the target",
			failedForAnotherDataset, served, target, liveOnServed, target, SwapProceeding, ""},
		{"a SwapFailed from an older operator blocks the target",
			failedSwapFromAnOlderOperator, served, target, liveOnServed, served, SwapFailed, ""},
		{"a SwapFailed from an older operator blocks the target at zero",
			failedSwapFromAnOlderOperatorAtZero, served, target, liveOnServed, served, SwapFailed, ""},
		{"no live Deployment proceeds",
			dep, served, target, nil, target, SwapProceeding, ""},
		{"served is already the target",
			dep, target, target, liveDeployment(t, dep, target, completeRollout), target, SwapProceeding, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := decideSwap(tc.dep, tc.served, tc.target, tc.live, testNow)
			payload, phase, detail := d.payload, d.phase, d.detail
			if payload != tc.wantPayload {
				t.Errorf("payload = %v, want %v", nameOf(payload), nameOf(tc.wantPayload))
			}
			if phase != tc.wantPhase {
				t.Errorf("phase = %q, want %q", phase, tc.wantPhase)
			}
			if detail != tc.wantDetail {
				t.Errorf("detail = %q, want %q", detail, tc.wantDetail)
			}
		})
	}
}

func nameOf(ds *osrmv1alpha1.OSRMDataset) string {
	if ds == nil {
		return "<nil>"
	}
	return ds.Name
}

func TestRevertDetail(t *testing.T) {
	if got := revertDetail(nil); got != rolloutTimedOutDetail {
		t.Errorf("nil Deployment: %q", got)
	}
	if got := revertDetail(&appsv1.Deployment{}); got != rolloutTimedOutDetail {
		t.Errorf("no Progressing condition: %q", got)
	}
	live := &appsv1.Deployment{Status: stalledRollout}
	if got, want := revertDetail(live), progressDeadlineExceededReason+": "+stalledMessage; got != want {
		t.Errorf("revertDetail = %q, want %q", got, want)
	}
}

func TestPersistedSwapFailure(t *testing.T) {
	if got := PersistedSwapFailure(newDeployment()); got != nil {
		t.Errorf("no condition: got %v, want nil", got)
	}
	if got := PersistedSwapFailure(withSwapFailed(newDeployment())); got == nil {
		t.Error("a condition reading SwapFailed must be returned")
	}
	other := newDeployment()
	meta.SetStatusCondition(&other.Status.Conditions, metav1.Condition{
		Type: string(osrmv1alpha1.DeployConditionDatasetUpToDate), Status: metav1.ConditionFalse,
		Reason: string(osrmv1alpha1.DeployReasonRollingOut), ObservedGeneration: other.Generation,
	})
	if got := PersistedSwapFailure(other); got != nil {
		t.Errorf("RollingOut is not a failed swap, got %v", got)
	}
}

func TestRecordedFailedSwapDataset(t *testing.T) {
	named := withSwapFailed(newDeployment())
	named.Generation++
	retargeted := withSwapFailed(newDeployment())
	retargeted.Spec.Dataset.SourceDate = "260901"
	behindAPrerequisite := withSwapFailed(newDeployment())
	meta.SetStatusCondition(&behindAPrerequisite.Status.Conditions, metav1.Condition{
		Type: string(osrmv1alpha1.DeployConditionDatasetUpToDate), Status: metav1.ConditionFalse,
		Reason: string(osrmv1alpha1.DeployReasonStorageClassNotFound),
	})
	target := dataset.GetTargetDatasetName(newDeployment())
	olderOnTheServedDataset := withSwapFailedFromAnOlderOperator(newDeployment())
	olderOnTheServedDataset.Status.Served.Dataset = target
	olderOnAKeptDataset := withSwapFailedFromAnOlderOperator(newDeployment())
	olderOnAKeptDataset.Status.Served.Dataset = servedDatasetName
	olderOnAKeptDataset.Status.History = []osrmv1alpha1.PreviousDataset{{Dataset: target}}

	for _, tc := range []struct {
		name string
		dep  *osrmv1alpha1.OSRMDeployment
		want string
	}{
		{"nothing failed", newDeployment(), ""},
		{"the recorded dataset, whatever the generation", named, target},
		{"the recorded dataset after the target moved", retargeted, target},
		{"the recorded dataset while another reason shows", behindAPrerequisite, target},
		{"a SwapFailed from an older operator is about the target",
			withSwapFailedFromAnOlderOperator(newDeployment()), target},
		{"a SwapFailed from an older operator is not about a served target",
			olderOnTheServedDataset, ""},
		{"a SwapFailed from an older operator is not about a kept target",
			olderOnAKeptDataset, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := recordedFailedSwapDataset(tc.dep); got != tc.want {
				t.Errorf("recordedFailedSwapDataset = %q, want %q", got, tc.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Reconcile: the whole Deployment-side pass from the CR alone.
// ---------------------------------------------------------------------------

func reconcileOutcome(t *testing.T, h *ServingHandler, dep *osrmv1alpha1.OSRMDeployment,
	target *osrmv1alpha1.OSRMDataset) ServingOutcome {
	t.Helper()
	outcome, err := h.Reconcile(context.Background(), dep, target)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	return outcome
}

func TestReconcileAppliesBuiltTargetWhenNothingServed(t *testing.T) {
	dep := newDeployment()
	target := builtDatasetNamed(dep, dataset.GetTargetDatasetName(dep))
	h := setup(t, dep, target)

	outcome := reconcileOutcome(t, h, dep, target)
	if outcome.Phase != SwapProceeding || outcome.Served != nil || outcome.Deploy == nil {
		t.Fatalf("outcome = %+v, want Proceeding, nothing served, a Deployment applied", outcome)
	}
	if got := snapshotOf(t, outcome.Deploy); got != snapshot.GetSnapshotName(target.Name) {
		t.Errorf("applied snapshot = %q, want the target's", got)
	}
}

func TestReconcileKeepsServingWhileTargetBuilds(t *testing.T) {
	dep := newDeployment()
	served := builtDatasetNamed(dep, servedDatasetName)
	building := ownedDatasetNamed(dep, dataset.GetTargetDatasetName(dep))
	live := liveDeployment(t, dep, served, completeRollout)
	h := setup(t, dep, served, building, live)

	outcome := reconcileOutcome(t, h, dep, nil)
	if outcome.Phase != SwapBlocked || nameOf(outcome.Served) != served.Name || outcome.Deploy == nil {
		t.Fatalf("outcome = %+v, want Blocked, serving %q, the served dataset re-applied", outcome, served.Name)
	}
	if got := snapshotOf(t, outcome.Deploy); got != snapshot.GetSnapshotName(served.Name) {
		t.Errorf("applied snapshot = %q, want the served dataset's", got)
	}
}

// Nothing served and no servable target: nothing is applied, and a live Deployment
// whose dataset no longer exists is left exactly as it is.
func TestReconcileAppliesNothingWhenNothingServedAndTargetBuilds(t *testing.T) {
	dep := newDeployment()
	ghost := ownedDatasetNamed(dep, "croatia-routing-ghost") // never seeded
	dep.Status.Served.Dataset = ghost.Name
	live := liveDeployment(t, dep, ghost, completeRollout)
	live.Spec.Replicas = ptr.To(int32(3)) // an apply would reset this to the spec's default
	h := setup(t, dep, ownedDatasetNamed(dep, dataset.GetTargetDatasetName(dep)), live)

	outcome := reconcileOutcome(t, h, dep, nil)
	if outcome.Phase != SwapBlocked || outcome.Served != nil || outcome.Deploy != nil {
		t.Fatalf("outcome = %+v, want Blocked with nothing served and nothing applied", outcome)
	}
	after := &appsv1.Deployment{}
	key := client.ObjectKey{Name: GetServingName(dep), Namespace: dep.Namespace}
	if err := h.k8s.client.Get(context.Background(), key, after); err != nil {
		t.Fatalf("get live Deployment: %v", err)
	}
	if *after.Spec.Replicas != 3 {
		t.Errorf("replicas = %d, want the untouched 3", *after.Spec.Replicas)
	}
}

func TestReconcileForeignDeploymentIsAConflict(t *testing.T) {
	dep := newDeployment()
	foreign := liveDeployment(t, dep, builtDatasetNamed(dep, servedDatasetName), completeRollout)
	foreign.OwnerReferences = nil
	h := setup(t, dep, foreign)

	if _, err := h.Reconcile(context.Background(), dep, builtDatasetNamed(dep, dataset.GetTargetDatasetName(dep))); !errors.Is(err, ErrDeploymentConflict) {
		t.Errorf("error = %v, want ErrDeploymentConflict", err)
	}
}

// The rollout toward the target stalled: the pass goes back to the served dataset
// and relays the cause captured before the revert apply.
func TestReconcileRevertsStalledSwap(t *testing.T) {
	dep := newDeployment()
	served := builtDatasetNamed(dep, servedDatasetName)
	target := builtDatasetNamed(dep, dataset.GetTargetDatasetName(dep))
	dep.Status.Served.Dataset = served.Name
	h := setup(t, dep, served, target, liveDeployment(t, dep, target, stalledRollout))

	outcome := reconcileOutcome(t, h, dep, target)
	if outcome.Phase != SwapRetryPending || !strings.Contains(outcome.FailureDetail, progressDeadlineExceededReason) {
		t.Fatalf("outcome = %+v, want RetryPending with the Progressing cause", outcome)
	}
	if got := snapshotOf(t, outcome.Deploy); got != snapshot.GetSnapshotName(served.Name) {
		t.Errorf("applied snapshot = %q, want the served dataset's (reverted)", got)
	}
}

// A previous pass already gave the swap up: keep serving, with no new detail.
func TestReconcileKeepsAFailedSwap(t *testing.T) {
	dep := withSwapFailed(newDeployment())
	served := builtDatasetNamed(dep, servedDatasetName)
	target := builtDatasetNamed(dep, dataset.GetTargetDatasetName(dep))
	dep.Status.Served.Dataset = served.Name
	h := setup(t, dep, served, target, liveDeployment(t, dep, served, completeRollout))

	outcome := reconcileOutcome(t, h, dep, target)
	if outcome.Phase != SwapFailed || outcome.FailureDetail != "" {
		t.Fatalf("outcome = %+v, want Failed with no detail", outcome)
	}
	if got := snapshotOf(t, outcome.Deploy); got != snapshot.GetSnapshotName(served.Name) {
		t.Errorf("applied snapshot = %q, want the served dataset's", got)
	}
}

// ---------------------------------------------------------------------------
// Served-dataset resolution, observed through Outcome.Served.
// ---------------------------------------------------------------------------

func TestReconcileResolvesServedFromLiveTemplate(t *testing.T) {
	dep := newDeployment() // status never recorded
	served := builtDatasetNamed(dep, servedDatasetName)
	h := setup(t, dep, served, ownedDatasetNamed(dep, dataset.GetTargetDatasetName(dep)),
		liveDeployment(t, dep, served, completeRollout))

	if got := nameOf(reconcileOutcome(t, h, dep, nil).Served); got != served.Name {
		t.Errorf("served = %q, want the dataset the live template restores from", got)
	}
}

func TestReconcileResolvesServedFromRecordedStatus(t *testing.T) {
	dep := newDeployment()
	served := builtDatasetNamed(dep, servedDatasetName)
	dep.Status.Served.Dataset = served.Name
	h := setup(t, dep, served, ownedDatasetNamed(dep, dataset.GetTargetDatasetName(dep)))

	if got := nameOf(reconcileOutcome(t, h, dep, nil).Served); got != served.Name {
		t.Errorf("served = %q, want the recorded dataset when the Deployment is gone", got)
	}

	// A fresh handler: the pass above created the Deployment, which would resolve
	// the served dataset from its template instead of from status.
	dep.Status.Served.Dataset = "deleted-generation"
	gone := setup(t, dep, served, ownedDatasetNamed(dep, dataset.GetTargetDatasetName(dep)))
	if got := reconcileOutcome(t, gone, dep, nil).Served; got != nil {
		t.Errorf("a recorded dataset that no longer exists must resolve to nothing, got %q", got.Name)
	}
}

// A read failure while resolving the served dataset must fail the pass, not read as
// "nothing is served": that verdict would let decideSwap treat a live deployment as a
// first deploy and apply the target with nothing to revert to.
func TestReconcileServedDatasetReadFailureFailsThePass(t *testing.T) {
	dep := newDeployment()
	served := builtDatasetNamed(dep, servedDatasetName)
	h := setupWithInterceptor(t, interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey,
			obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*osrmv1alpha1.OSRMDataset); ok {
				return apierrors.NewInternalError(errors.New("boom"))
			}
			return cl.Get(ctx, key, obj, opts...)
		},
	}, dep, served, liveDeployment(t, dep, served, completeRollout))

	_, err := h.Reconcile(context.Background(), dep, nil)
	if err == nil || !apierrors.IsInternalError(err) {
		t.Errorf("expected a wrapped InternalError, got %T: %v", err, err)
	}
}

func TestReconcileDoesNotResolveServedFromForeignDeployment(t *testing.T) {
	dep := newDeployment()
	served := builtDatasetNamed(dep, servedDatasetName)
	foreign := liveDeployment(t, dep, served, completeRollout)
	foreign.OwnerReferences = nil
	// The target is still building, so nothing is applied and the foreign
	// Deployment is not touched: resolution alone is under test.
	h := setup(t, dep, served, ownedDatasetNamed(dep, dataset.GetTargetDatasetName(dep)), foreign)

	if got := reconcileOutcome(t, h, dep, nil).Served; got != nil {
		t.Errorf("a Deployment we do not control must not resolve, got %q", got.Name)
	}
}

// Mid-swap the template already restores from the target while the old ReplicaSet
// still serves: the target counts as served only once its rollout is complete.
func TestReconcileGatesTargetOnRolloutCompletion(t *testing.T) {
	dep := newDeployment()
	served := builtDatasetNamed(dep, servedDatasetName)
	target := builtDatasetNamed(dep, dataset.GetTargetDatasetName(dep))
	dep.Status.Served.Dataset = served.Name

	rolling := setup(t, dep, served, target, liveDeployment(t, dep, target, incompleteRollout))
	if got := nameOf(reconcileOutcome(t, rolling, dep, target).Served); got != served.Name {
		t.Errorf("served = %q during an incomplete rollout, want the recorded dataset", got)
	}

	complete := setup(t, dep, served, target, liveDeployment(t, dep, target, completeRollout))
	if got := nameOf(reconcileOutcome(t, complete, dep, target).Served); got != target.Name {
		t.Errorf("served = %q after a complete rollout, want the target", got)
	}
}

// The outcome names the dataset a failed swap is about after this pass. The name
// outlives a pass where a missing prerequisite blocks the target, and ends once that
// dataset is gone or being built again: deleting it is the retry.
func TestReconcileReportsTheFailedSwapDataset(t *testing.T) {
	dep := newDeployment()
	targetName := dataset.GetTargetDatasetName(dep)
	served := builtDatasetNamed(dep, servedDatasetName)
	target := builtDatasetNamed(dep, targetName)
	rebuilding := ownedDatasetNamed(dep, targetName)

	for _, tc := range []struct {
		name        string
		dep         *osrmv1alpha1.OSRMDeployment
		live        *appsv1.Deployment
		inCluster   *osrmv1alpha1.OSRMDataset
		servable    *osrmv1alpha1.OSRMDataset
		wantDataset string
	}{
		{"a swap given up on this pass", newDeployment(),
			liveDeployment(t, dep, target, stalledRollout), target, target, targetName},
		{"a failed swap kept", withSwapFailed(newDeployment()),
			liveDeployment(t, dep, served, completeRollout), target, target, targetName},
		{"a failed swap while a prerequisite blocks the target", withSwapFailed(newDeployment()),
			liveDeployment(t, dep, served, completeRollout), target, nil, targetName},
		{"a failed swap from an older operator while a prerequisite blocks the target",
			withSwapFailedFromAnOlderOperator(newDeployment()),
			liveDeployment(t, dep, served, completeRollout), target, nil, targetName},
		{"a failed swap whose dataset is being built again", withSwapFailed(newDeployment()),
			liveDeployment(t, dep, served, completeRollout), rebuilding, nil, ""},
		{"a failed swap whose dataset was deleted", withSwapFailed(newDeployment()),
			liveDeployment(t, dep, served, completeRollout), nil, nil, ""},
		{"a swap under way", newDeployment(),
			liveDeployment(t, dep, served, completeRollout), target, target, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.dep.Status.Served.Dataset = served.Name
			objs := []client.Object{tc.dep, served, tc.live}
			if tc.inCluster != nil {
				objs = append(objs, tc.inCluster.DeepCopy())
			}
			h := setup(t, objs...)

			outcome := reconcileOutcome(t, h, tc.dep, tc.servable)
			if got := outcome.DatasetSwap.FailedDataset; got != tc.wantDataset {
				t.Errorf("DatasetSwap.FailedDataset = %q, want %q (phase %q)", got, tc.wantDataset, outcome.Phase)
			}
		})
	}
}
