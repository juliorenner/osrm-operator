package dataset

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func buildScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{osrmv1alpha1.AddToScheme, storagev1.AddToScheme} {
		if err := add(s); err != nil {
			t.Fatalf("failed to build scheme: %v", err)
		}
	}
	return s
}

// wffcStorageClass is the serving prerequisite every target step needs: the
// deployment's StorageClass, binding WaitForFirstConsumer.
func wffcStorageClass() *storagev1.StorageClass {
	mode := storagev1.VolumeBindingWaitForFirstConsumer
	return &storagev1.StorageClass{
		ObjectMeta:        metav1.ObjectMeta{Name: "standard"},
		Provisioner:       "csi.example.com",
		VolumeBindingMode: &mode,
	}
}

func newDeployment() *osrmv1alpha1.OSRMDeployment {
	return &osrmv1alpha1.OSRMDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "dep", Namespace: "default", UID: "dep-uid"},
		Spec: osrmv1alpha1.OSRMDeploymentSpec{
			Dataset: osrmv1alpha1.DatasetSpec{
				Region:         "europe/croatia",
				Profile:        "car",
				BackendVersion: testBackendVersion,
				SourceDate:     "260713",
			},
			Storage: osrmv1alpha1.StorageSpec{
				StorageClassName: "standard",
				Size:             resource.MustParse("10Gi"),
			},
		},
	}
}

func setup(t *testing.T, objs ...client.Object) *DatasetHandler {
	t.Helper()
	s := buildScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()
	return New(c, s)
}

func TestReconcileCreatesOwnedDataset(t *testing.T) {
	ctx := context.Background()
	dep := newDeployment()
	h := setup(t, dep, wffcStorageClass())

	target, err := h.Reconcile(ctx, dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if target.Phase != TargetBuilding {
		t.Errorf("phase = %q, want Building for a just-created target", target.Phase)
	}
	ds := target.Dataset
	if ds.Name != GetTargetDatasetName(dep) {
		t.Errorf("name = %q, want the deterministic name %q", ds.Name, GetTargetDatasetName(dep))
	}

	live := &osrmv1alpha1.OSRMDataset{}
	key := client.ObjectKey{Name: GetTargetDatasetName(dep), Namespace: dep.Namespace}
	if err := h.k8s.client.Get(ctx, key, live); err != nil {
		t.Fatalf("dataset not created: %v", err)
	}
	if !metav1.IsControlledBy(live, dep) {
		t.Error("dataset should be controller-owned by the OSRMDeployment")
	}
	if live.Spec.Region != dep.Spec.Dataset.Region ||
		live.Spec.Profile != dep.Spec.Dataset.Profile ||
		live.Spec.SourceDate != dep.Spec.Dataset.SourceDate ||
		live.Spec.BackendVersion != dep.Spec.Dataset.BackendVersion {
		t.Errorf("dataset spec %+v does not mirror the deployment's dataset spec %+v",
			live.Spec, dep.Spec.Dataset)
	}
	if live.Spec.Storage.StorageClassName != dep.Spec.Storage.StorageClassName ||
		!live.Spec.Storage.Size.Equal(dep.Spec.Storage.Size) {
		t.Errorf("dataset storage %+v should copy the deployment's storage %+v",
			live.Spec.Storage, dep.Spec.Storage)
	}
	if live.Labels[osrmv1alpha1.DeploymentLabel] != dep.Name {
		t.Errorf("labels = %v, want the deployment label set", live.Labels)
	}
}

func TestReconcileReturnsExistingOwnedDataset(t *testing.T) {
	ctx := context.Background()
	dep := newDeployment()
	existing, err := BuildTargetDataset(dep, GetTargetDatasetName(dep), buildScheme(t))
	if err != nil {
		t.Fatalf("BuildTargetDataset: %v", err)
	}
	// A create call would fail (AlreadyExists is swallowed, others are not), so prove
	// the existing dataset is returned without a create by intercepting Create.
	s := buildScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(dep, existing, wffcStorageClass()).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object,
				opts ...client.CreateOption) error {
				t.Error("Reconcile must not create when an owned dataset already exists")
				return cl.Create(ctx, obj, opts...)
			},
		}).Build()
	h := New(c, s)

	target, err := h.Reconcile(ctx, dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	ds := target.Dataset
	if ds == nil || ds.Name != existing.Name {
		t.Errorf("returned %q, want the existing dataset %q", ds.Name, existing.Name)
	}
}

func TestReconcileDatasetConflict(t *testing.T) {
	ctx := context.Background()
	dep := newDeployment()
	// A same-named dataset the deployment does NOT own → conflict, never adoption.
	foreign := &osrmv1alpha1.OSRMDataset{
		ObjectMeta: metav1.ObjectMeta{Name: GetTargetDatasetName(dep), Namespace: dep.Namespace},
	}
	h := setup(t, dep, foreign, wffcStorageClass())

	target, err := h.Reconcile(ctx, dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if target.Phase != TargetConflict || target.Dataset != nil {
		t.Fatalf("outcome = %+v, want Conflict with no dataset", target)
	}

	live := &osrmv1alpha1.OSRMDataset{}
	key := client.ObjectKey{Name: foreign.Name, Namespace: foreign.Namespace}
	if err := h.k8s.client.Get(ctx, key, live); err != nil {
		t.Fatalf("get dataset: %v", err)
	}
	if len(live.OwnerReferences) != 0 {
		t.Errorf("foreign dataset owner refs = %+v, want none (never adopt)", live.OwnerReferences)
	}
}

func TestReconcileSwallowsAlreadyExistsRace(t *testing.T) {
	ctx := context.Background()
	dep := newDeployment()
	s := buildScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(dep, wffcStorageClass()).
		WithInterceptorFuncs(interceptor.Funcs{
			// The deterministic-name race: another reconcile created the dataset
			// between our Get and Create.
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object,
				opts ...client.CreateOption) error {
				return apierrors.NewAlreadyExists(
					osrmv1alpha1.GroupVersion.WithResource("osrmdatasets").GroupResource(), obj.GetName())
			},
		}).Build()
	h := New(c, s)

	if _, err := h.Reconcile(ctx, dep); err != nil {
		t.Fatalf("AlreadyExists must collapse into a no-op, got: %v", err)
	}
}

func TestDeleteRemovesOwnedDataset(t *testing.T) {
	ctx := context.Background()
	dep := newDeployment()
	ds, err := BuildTargetDataset(dep, GetTargetDatasetName(dep), buildScheme(t))
	if err != nil {
		t.Fatalf("BuildTargetDataset: %v", err)
	}
	// A real UID so the delete's UID precondition is exercised on the match path.
	ds.UID = "ds-uid"
	h := setup(t, dep, ds)

	if err := h.deleteOwned(ctx, dep, ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	live := &osrmv1alpha1.OSRMDataset{}
	key := client.ObjectKey{Name: ds.Name, Namespace: ds.Namespace}
	if err := h.k8s.client.Get(ctx, key, live); !apierrors.IsNotFound(err) {
		t.Errorf("dataset should be deleted, get err = %v", err)
	}
}

func TestDeleteToleratesAlreadyDeletedDataset(t *testing.T) {
	ctx := context.Background()
	dep := newDeployment()
	// Owned but never seeded: the delete hits NotFound, which must collapse into
	// success so reconcile retries stay idempotent.
	ds, err := BuildTargetDataset(dep, GetTargetDatasetName(dep), buildScheme(t))
	if err != nil {
		t.Fatalf("BuildTargetDataset: %v", err)
	}
	h := setup(t, dep)

	if err := h.deleteOwned(ctx, dep, ds); err != nil {
		t.Errorf("an already-deleted dataset must be success, got: %v", err)
	}
}

func TestDeleteToleratesRecreatedSameNamedDataset(t *testing.T) {
	ctx := context.Background()
	dep := newDeployment()
	// The verify-then-delete race: the dataset the controller verified control of
	// was deleted and a same-named one recreated before the delete landed. The UID
	// precondition must refuse the delete, and Delete must treat that as success —
	// the object that was verified no longer exists, so there is nothing to do.
	verified, err := BuildTargetDataset(dep, GetTargetDatasetName(dep), buildScheme(t))
	if err != nil {
		t.Fatalf("BuildTargetDataset: %v", err)
	}
	verified.UID = "stale-uid"
	recreated := verified.DeepCopy()
	recreated.UID = "recreated-uid"
	s := buildScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(dep, recreated).
		WithInterceptorFuncs(interceptor.Funcs{
			// The fake client only enforces the ResourceVersion precondition, so
			// emulate the API server's UID precondition: a delete carrying a UID
			// that does not match the stored object is refused with Conflict.
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object,
				opts ...client.DeleteOption) error {
				delOpts := &client.DeleteOptions{}
				delOpts.ApplyOptions(opts)
				if delOpts.Preconditions == nil || delOpts.Preconditions.UID == nil {
					t.Error("Delete must carry a UID precondition")
					return cl.Delete(ctx, obj, opts...)
				}
				live := &osrmv1alpha1.OSRMDataset{}
				if err := cl.Get(ctx, client.ObjectKeyFromObject(obj), live); err != nil {
					return err
				}
				if *delOpts.Preconditions.UID != live.UID {
					return apierrors.NewConflict(
						osrmv1alpha1.GroupVersion.WithResource("osrmdatasets").GroupResource(),
						obj.GetName(), errors.New("the UID in the precondition does not match"))
				}
				return cl.Delete(ctx, obj, opts...)
			},
		}).Build()
	h := New(c, s)

	if err := h.deleteOwned(ctx, dep, verified); err != nil {
		t.Errorf("a UID-mismatched delete must be success, got: %v", err)
	}

	live := &osrmv1alpha1.OSRMDataset{}
	key := client.ObjectKey{Name: recreated.Name, Namespace: recreated.Namespace}
	if err := h.k8s.client.Get(ctx, key, live); err != nil {
		t.Fatalf("recreated dataset must survive the stale delete, get err = %v", err)
	}
	if live.UID != recreated.UID {
		t.Errorf("live UID = %q, want the recreated dataset %q untouched", live.UID, recreated.UID)
	}
}

func TestDeleteRefusesUncontrolledDataset(t *testing.T) {
	ctx := context.Background()
	dep := newDeployment()
	// Labeled for the deployment but with no controller reference: a label alone
	// must never make a dataset deletable.
	foreign := &osrmv1alpha1.OSRMDataset{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "foreign-dataset",
			Namespace: dep.Namespace,
			Labels:    osrmv1alpha1.DeploymentLabels(dep.Name),
		},
	}
	h := setup(t, dep, foreign)

	if err := h.deleteOwned(ctx, dep, foreign); err == nil {
		t.Fatal("expected an error refusing to delete an uncontrolled dataset")
	}

	live := &osrmv1alpha1.OSRMDataset{}
	key := client.ObjectKey{Name: foreign.Name, Namespace: foreign.Namespace}
	if err := h.k8s.client.Get(ctx, key, live); err != nil {
		t.Errorf("uncontrolled dataset must survive, get err = %v", err)
	}
}

func TestDeleteWrapsDeleteFailure(t *testing.T) {
	ctx := context.Background()
	dep := newDeployment()
	s := buildScheme(t)
	ds, err := BuildTargetDataset(dep, GetTargetDatasetName(dep), s)
	if err != nil {
		t.Fatalf("BuildTargetDataset: %v", err)
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(dep, ds).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object,
				opts ...client.DeleteOption) error {
				return apierrors.NewInternalError(errors.New("boom"))
			},
		}).Build()
	h := New(c, s)

	err = h.deleteOwned(ctx, dep, ds)
	if err == nil || !apierrors.IsInternalError(err) {
		t.Errorf("expected a wrapped InternalError, got %T: %v", err, err)
	}
}

func TestReconcileWrapsCreateFailure(t *testing.T) {
	ctx := context.Background()
	dep := newDeployment()
	s := buildScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(dep, wffcStorageClass()).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object,
				opts ...client.CreateOption) error {
				return apierrors.NewInternalError(errors.New("boom"))
			},
		}).Build()
	h := New(c, s)

	_, err := h.Reconcile(ctx, dep)
	if err == nil || !apierrors.IsInternalError(err) {
		t.Errorf("expected a wrapped InternalError, got %T: %v", err, err)
	}
}

// ownedDatasetNamed is a controller-owned dataset of the deployment at an arbitrary
// name (a previous or abandoned generation), with a real UID so deletes exercise
// the UID precondition.
func ownedDatasetNamed(t *testing.T, dep *osrmv1alpha1.OSRMDeployment, name string) *osrmv1alpha1.OSRMDataset {
	t.Helper()
	ds, err := BuildTargetDataset(dep, name, buildScheme(t))
	if err != nil {
		t.Fatalf("BuildTargetDataset: %v", err)
	}
	ds.UID = types.UID(name + "-uid")
	return ds
}

func withCondition(ds *osrmv1alpha1.OSRMDataset, condType osrmv1alpha1.OSRMDatasetConditionName,
	status metav1.ConditionStatus) *osrmv1alpha1.OSRMDataset {
	meta.SetStatusCondition(&ds.Status.Conditions, metav1.Condition{
		Type: string(condType), Status: status, Reason: "Test", Message: "test",
	})
	return ds
}

func TestBuildPhaseOf(t *testing.T) {
	dep := newDeployment()
	for _, tc := range []struct {
		name string
		ds   *osrmv1alpha1.OSRMDataset
		want BuildPhase
	}{
		{"no conditions yet", ownedDatasetNamed(t, dep, "fresh"), BuildRunning},
		{"ready false, not finished",
			withCondition(ownedDatasetNamed(t, dep, "compiling"),
				osrmv1alpha1.ConditionReady, metav1.ConditionFalse), BuildRunning},
		{"finished without ready",
			withCondition(withCondition(ownedDatasetNamed(t, dep, "failed"),
				osrmv1alpha1.ConditionReady, metav1.ConditionFalse),
				osrmv1alpha1.ConditionFinished, metav1.ConditionTrue), BuildFailed},
		{"ready",
			withCondition(withCondition(ownedDatasetNamed(t, dep, "built"),
				osrmv1alpha1.ConditionReady, metav1.ConditionTrue),
				osrmv1alpha1.ConditionFinished, metav1.ConditionTrue), BuildSucceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if phase := BuildPhaseOf(tc.ds); phase != tc.want {
				t.Errorf("phase = %q, want %q", phase, tc.want)
			}
		})
	}
}

// Names of the non-target generations gcFixture seeds.
const (
	abandonedDatasetName = "dep-abandoned"
	servedDatasetName    = "dep-served"
	failedDatasetName    = "dep-failed"
	keptDatasetName      = "dep-kept"
	goneDatasetName      = "dep-gone"
)

// gcFixture is the owned-dataset population GC judges: the target (unfinished), an
// abandoned build (unfinished, not the target), the previously served dataset
// (finished), a terminally failed generation (finished without Ready) and an older
// served dataset the history keeps (finished).
func gcFixture(t *testing.T, dep *osrmv1alpha1.OSRMDeployment) (list []osrmv1alpha1.OSRMDataset,
	targetName string) {
	t.Helper()
	targetName = GetTargetDatasetName(dep)
	target := ownedDatasetNamed(t, dep, targetName)
	abandoned := ownedDatasetNamed(t, dep, abandonedDatasetName)
	served := withCondition(withCondition(ownedDatasetNamed(t, dep, servedDatasetName),
		osrmv1alpha1.ConditionReady, metav1.ConditionTrue),
		osrmv1alpha1.ConditionFinished, metav1.ConditionTrue)
	failed := withCondition(ownedDatasetNamed(t, dep, failedDatasetName),
		osrmv1alpha1.ConditionFinished, metav1.ConditionTrue)
	kept := withCondition(withCondition(ownedDatasetNamed(t, dep, keptDatasetName),
		osrmv1alpha1.ConditionReady, metav1.ConditionTrue),
		osrmv1alpha1.ConditionFinished, metav1.ConditionTrue)
	return []osrmv1alpha1.OSRMDataset{*target, *abandoned, *served, *failed, *kept}, targetName
}

// keptHistory is the history entry that keeps gcFixture's kept dataset.
func keptHistory() []osrmv1alpha1.PreviousDataset {
	return []osrmv1alpha1.PreviousDataset{{Dataset: keptDatasetName, SourceDate: "260601"}}
}

func namesOf(list []*osrmv1alpha1.OSRMDataset) []string {
	names := make([]string, 0, len(list))
	for _, ds := range list {
		names = append(names, ds.Name)
	}
	return names
}

func TestSupersededDatasets(t *testing.T) {
	list, targetName := gcFixture(t, newDeployment())

	onlyTarget := []string{targetName}
	// Rule 1: the abandoned build and the failed build go; a built dataset waits for
	// the built datasets to be releasable, because it may be the one serving.
	if got := namesOf(SupersededDatasets(list, onlyTarget, false, nil)); !reflect.DeepEqual(got, []string{abandonedDatasetName, failedDatasetName}) {
		t.Errorf("not releasable: superseded = %v, want the abandoned and the failed builds", got)
	}
	// Rule 2: once built datasets are releasable, every dataset not in use goes.
	want := []string{abandonedDatasetName, servedDatasetName, failedDatasetName, keptDatasetName}
	if got := namesOf(SupersededDatasets(list, onlyTarget, true, nil)); !reflect.DeepEqual(got, want) {
		t.Errorf("releasable: superseded = %v, want %v", got, want)
	}
	// A dataset in use is never selected, even with the others released.
	want = []string{abandonedDatasetName, failedDatasetName, keptDatasetName}
	if got := namesOf(SupersededDatasets(list, []string{targetName, servedDatasetName}, true, nil)); !reflect.DeepEqual(got, want) {
		t.Errorf("others released, served in use: superseded = %v, want %v", got, want)
	}
	// A dataset the history keeps is never selected.
	want = []string{abandonedDatasetName, servedDatasetName, failedDatasetName}
	if got := namesOf(SupersededDatasets(list, onlyTarget, true, keptHistory())); !reflect.DeepEqual(got, want) {
		t.Errorf("target served, history kept: superseded = %v, want %v", got, want)
	}
}

func datasetExists(t *testing.T, h *DatasetHandler, namespace, name string) bool {
	t.Helper()
	err := h.k8s.client.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: name},
		&osrmv1alpha1.OSRMDataset{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("get dataset %q: %v", name, err)
	}
	return err == nil
}

func TestCollectGarbageDeletesSupersededDatasets(t *testing.T) {
	dep := newDeployment()
	list, targetName := gcFixture(t, dep)
	objs := make([]client.Object, 0, 1+len(list))
	objs = append(objs, dep)
	for i := range list {
		objs = append(objs, &list[i])
	}
	h := setup(t, objs...)
	dep.Status.History = append(keptHistory(), osrmv1alpha1.PreviousDataset{Dataset: goneDatasetName})

	garbage, err := h.CollectGarbage(context.Background(), dep, nil, false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := namesOf(garbage.Deleted); !reflect.DeepEqual(got, []string{abandonedDatasetName, failedDatasetName}) {
		t.Errorf("deleted = %v, want the abandoned and the failed builds reported back", got)
	}
	if got := historyNames(garbage.History); !reflect.DeepEqual(got, []string{keptDatasetName}) {
		t.Errorf("history = %v, want only the entry whose dataset still exists", got)
	}
	for name, want := range map[string]bool{
		targetName: true, abandonedDatasetName: false, servedDatasetName: true, failedDatasetName: false,
		keptDatasetName: true,
	} {
		if got := datasetExists(t, h, dep.Namespace, name); got != want {
			t.Errorf("after GC with target unserved, %q exists = %v, want %v", name, got, want)
		}
	}

	if _, err := h.CollectGarbage(context.Background(), dep, nil, true); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for name, want := range map[string]bool{
		targetName: true, servedDatasetName: false, keptDatasetName: true,
	} {
		if got := datasetExists(t, h, dep.Namespace, name); got != want {
			t.Errorf("after GC with target served, %q exists = %v, want %v", name, got, want)
		}
	}
}

// The dataset status.served names and the one the live template restores from are
// never collected, even once the caller says no pod restores from the others: at
// zero they are what the scale-up brings back.
func TestCollectGarbageKeepsTheDatasetsInUse(t *testing.T) {
	dep := newDeployment()
	list, targetName := gcFixture(t, dep)
	objs := make([]client.Object, 0, 1+len(list))
	objs = append(objs, dep)
	for i := range list {
		objs = append(objs, &list[i])
	}
	h := setup(t, objs...)
	dep.Status.Served.Dataset = servedDatasetName

	if _, err := h.CollectGarbage(context.Background(), dep, &osrmv1alpha1.OSRMDataset{ObjectMeta: metav1.ObjectMeta{Name: keptDatasetName}}, true); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for name, want := range map[string]bool{
		targetName: true, servedDatasetName: true, keptDatasetName: true, abandonedDatasetName: false,
	} {
		if got := datasetExists(t, h, dep.Namespace, name); got != want {
			t.Errorf("%q exists = %v, want %v", name, got, want)
		}
	}
}

// A dataset the deployment does not control must never be deleted no matter how it
// is labeled: a label alone is client-forgeable, so the owned list excludes it.
func TestCollectGarbageIgnoresUncontrolledDataset(t *testing.T) {
	dep := newDeployment()
	foreign := ownedDatasetNamed(t, dep, "dep-foreign")
	foreign.OwnerReferences = nil
	h := setup(t, dep, foreign)

	garbage, err := h.CollectGarbage(context.Background(), dep, nil, true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(garbage.Deleted) != 0 {
		t.Errorf("deleted = %v, want nothing", namesOf(garbage.Deleted))
	}
	if !datasetExists(t, h, dep.Namespace, foreign.Name) {
		t.Error("the uncontrolled dataset must survive")
	}
}

func TestCollectGarbageWrapsDeleteFailure(t *testing.T) {
	dep := newDeployment()
	abandoned := ownedDatasetNamed(t, dep, abandonedDatasetName)
	boom := errors.New("boom")
	c := fake.NewClientBuilder().WithScheme(buildScheme(t)).WithObjects(dep, abandoned).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
				return boom
			},
		}).Build()
	h := New(c, buildScheme(t))

	_, err := h.CollectGarbage(context.Background(), dep, nil, false)
	if !errors.Is(err, boom) {
		t.Fatalf("error = %v, want it to wrap the delete failure", err)
	}
	if !strings.Contains(err.Error(), `garbage-collecting dataset "dep-abandoned"`) {
		t.Errorf("error %q must name the dataset it failed to collect", err)
	}
}

// A failed delete does not hide what the list showed: the history it returns is
// already pruned of the entry whose dataset is gone.
func TestCollectGarbageReportsHistoryWhenADeleteFails(t *testing.T) {
	dep := newDeployment()
	list, _ := gcFixture(t, dep)
	objs := make([]client.Object, 0, 1+len(list))
	objs = append(objs, dep)
	for i := range list {
		objs = append(objs, &list[i])
	}
	dep.Status.History = append(keptHistory(), osrmv1alpha1.PreviousDataset{Dataset: goneDatasetName})
	c := fake.NewClientBuilder().WithScheme(buildScheme(t)).WithObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
				return errors.New("boom")
			},
		}).Build()

	garbage, err := New(c, buildScheme(t)).CollectGarbage(context.Background(), dep, nil, true)
	if err == nil {
		t.Fatal("expected the delete failure")
	}
	if got := historyNames(garbage.History); !reflect.DeepEqual(got, []string{keptDatasetName}) {
		t.Errorf("history = %v, want the pruned history even though a delete failed", got)
	}
}

// When the datasets cannot be listed nothing is known about them, so the history
// returned is the one status already holds.
func TestCollectGarbageKeepsHistoryWhenListingFails(t *testing.T) {
	dep := newDeployment()
	dep.Status.History = append(keptHistory(), osrmv1alpha1.PreviousDataset{Dataset: goneDatasetName})
	c := fake.NewClientBuilder().WithScheme(buildScheme(t)).WithObjects(dep).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return errors.New("boom")
			},
		}).Build()

	garbage, err := New(c, buildScheme(t)).CollectGarbage(context.Background(), dep, nil, true)
	if err == nil {
		t.Fatal("expected the list failure")
	}
	if !reflect.DeepEqual(garbage.History, dep.Status.History) {
		t.Errorf("history = %+v, want status.history unchanged %+v", garbage.History, dep.Status.History)
	}
}

// The serving storage prerequisite is checked before anything is created: a
// dataset that could never be served is not worth a multi-hour build.
func TestReconcileStoragePrerequisitePhases(t *testing.T) {
	ctx := context.Background()

	dep := newDeployment()
	missing := setup(t, dep)
	target, err := missing.Reconcile(ctx, dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if target.Phase != TargetStorageClassNotFound || target.Dataset != nil || target.Servable() != nil {
		t.Errorf("no StorageClass: outcome = %+v, want StorageClassNotFound and no dataset", target)
	}
	if datasetExists(t, missing, dep.Namespace, GetTargetDatasetName(dep)) {
		t.Error("no dataset must be created while the StorageClass is missing")
	}

	immediate := wffcStorageClass()
	mode := storagev1.VolumeBindingImmediate
	immediate.VolumeBindingMode = &mode
	notWFFC := setup(t, dep, immediate)
	if target, err := notWFFC.Reconcile(ctx, dep); err != nil || target.Phase != TargetStorageClassMisconfigured {
		t.Errorf("Immediate binding: outcome = %+v, err = %v, want StorageClassMisconfigured", target, err)
	}
}

// An existing owned target reports its build phase; only a built one is servable.
func TestReconcileReportsBuildPhase(t *testing.T) {
	ctx := context.Background()
	dep := newDeployment()

	built := withCondition(withCondition(ownedDatasetNamed(t, dep, GetTargetDatasetName(dep)),
		osrmv1alpha1.ConditionReady, metav1.ConditionTrue),
		osrmv1alpha1.ConditionFinished, metav1.ConditionTrue)
	target, err := setup(t, dep, wffcStorageClass(), built).Reconcile(ctx, dep)
	if err != nil || target.Phase != TargetReady || target.Servable() == nil {
		t.Errorf("built target: outcome = %+v, err = %v, want Ready and servable", target, err)
	}

	failed := withCondition(withCondition(ownedDatasetNamed(t, dep, GetTargetDatasetName(dep)),
		osrmv1alpha1.ConditionReady, metav1.ConditionFalse),
		osrmv1alpha1.ConditionFinished, metav1.ConditionTrue)
	target, err = setup(t, dep, wffcStorageClass(), failed).Reconcile(ctx, dep)
	if err != nil || target.Phase != TargetFailed || target.Servable() != nil || target.ReadyCondition == nil {
		t.Errorf("failed target: outcome = %+v, err = %v, want Failed, not servable, Ready condition relayed", target, err)
	}
}

// Without a pin, a tracked date, or a served date there is nothing to name: the
// upgrade step is expected to have resolved one first, so this is a programming
// fault, not a phase.
func TestReconcileFailsWithoutAnEffectiveDate(t *testing.T) {
	dep := newDeployment()
	dep.Spec.Dataset.SourceDate = ""
	h := setup(t, dep, wffcStorageClass())

	_, err := h.Reconcile(context.Background(), dep)
	if err == nil {
		t.Fatal("expected an error for a deployment with no effective source date")
	}
	list := &osrmv1alpha1.OSRMDatasetList{}
	if err := h.k8s.client.List(context.Background(), list); err != nil {
		t.Fatalf("list datasets: %v", err)
	}
	if len(list.Items) != 0 {
		t.Errorf("created %d datasets, want none", len(list.Items))
	}
}
