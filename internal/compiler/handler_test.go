package compiler

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/storage"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func testScheme(t *testing.T) *runtime.Scheme {
	s := runtime.NewScheme()
	if err := osrmv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("failed to add osrm scheme: %v", err)
	}
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("failed to add core v1 scheme: %v", err)
	}
	if err := batchv1.AddToScheme(s); err != nil {
		t.Fatalf("failed to add batch v1 scheme: %v", err)
	}

	return s
}

func setup(t *testing.T, initialObjs ...client.Object) *CompilerHandler {
	s := testScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(initialObjs...).Build()
	return New(c, c, s)
}

func setupWithInterceptor(t *testing.T, interceptorFns interceptor.Funcs, initialObjs ...client.Object) *CompilerHandler {
	s := testScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(initialObjs...).
		WithInterceptorFuncs(interceptorFns).
		Build()
	return New(c, c, s)
}

func newOSRMDataset() *osrmv1alpha1.OSRMDataset {
	return &osrmv1alpha1.OSRMDataset{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-ds",
			Namespace: "default",
			UID:       "test-uid",
		},
		Spec: osrmv1alpha1.OSRMDatasetSpec{
			Region:         prefixedRegion,
			Profile:        "car",
			SourceDate:     "260711",
			BackendVersion: "latest",
			Storage: osrmv1alpha1.StorageSpec{
				StorageClassName: "standard",
				Size:             resource.MustParse("10Gi"),
			},
		},
	}
}

// compileJobUID is the fixed UID existingJob stamps on the compile Job, so pod
// fixtures can carry a controller reference that IsControlledBy accepts.
const compileJobUID = "test-job-uid"

// existingJob builds a Job named after the dataset, controller-owned by it, carrying the
// given conditions.
func existingJob(ds *osrmv1alpha1.OSRMDataset, conds ...batchv1.JobCondition) *batchv1.Job {
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:            GetCompileJobName(ds.Name),
			Namespace:       ds.Namespace,
			UID:             compileJobUID,
			OwnerReferences: []metav1.OwnerReference{datasetOwnerRef(ds)},
		},
		Status: batchv1.JobStatus{Conditions: conds},
	}
}

// datasetOwnerRef is a controller owner reference to the dataset, so IsControlledBy(obj, ds)
// is true.
func datasetOwnerRef(ds *osrmv1alpha1.OSRMDataset) metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion: "osrm.juliorenner/v1alpha1",
		Kind:       "OSRMDataset",
		Name:       ds.Name,
		UID:        ds.UID,
		Controller: new(true),
	}
}

func jobCond(condType batchv1.JobConditionType, status corev1.ConditionStatus) batchv1.JobCondition {
	return batchv1.JobCondition{Type: condType, Status: status}
}

// assertPodFailurePolicy checks the Job fails fast on wget server errors and
// ignores involuntary disruption.
func assertPodFailurePolicy(t *testing.T, job *batchv1.Job) {
	t.Helper()

	if job.Spec.PodFailurePolicy == nil {
		t.Fatal("expected a podFailurePolicy")
	}

	var sawFailJob, sawIgnore bool
	for _, rule := range job.Spec.PodFailurePolicy.Rules {
		switch rule.Action {
		case batchv1.PodFailurePolicyActionFailJob:
			if rule.OnExitCodes != nil && len(rule.OnExitCodes.Values) == 1 &&
				rule.OnExitCodes.Values[0] == sourceNotFoundExitCode &&
				rule.OnExitCodes.ContainerName != nil &&
				*rule.OnExitCodes.ContainerName == downloadContainerName {
				sawFailJob = true
			}
		case batchv1.PodFailurePolicyActionIgnore:
			for _, c := range rule.OnPodConditions {
				if c.Type == corev1.DisruptionTarget {
					sawIgnore = true
				}
			}
		}
	}

	if !sawFailJob {
		t.Errorf("expected a FailJob rule on the source-not-found exit code %d", sourceNotFoundExitCode)
	}
	if !sawIgnore {
		t.Errorf("expected an Ignore rule on the DisruptionTarget condition")
	}
}

func TestReconcileCreatesJob(t *testing.T) {
	ctx := context.Background()
	ds := newOSRMDataset()

	h := setup(t, ds)

	outcome, err := h.Reconcile(ctx, ds)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if outcome.Phase != JobRunning {
		t.Errorf("phase = %q, want %q", outcome.Phase, JobRunning)
	}

	// Fetch the created Job and inspect its shape.
	job := &batchv1.Job{}
	key := client.ObjectKey{Name: GetCompileJobName(ds.Name), Namespace: ds.Namespace}
	if err := h.k8s.client.Get(ctx, key, job); err != nil {
		t.Fatalf("job not found: %v", err)
	}

	if !metav1.IsControlledBy(job, ds) {
		t.Errorf("job should be controller-owned by the dataset")
	}
	if job.Labels[osrmv1alpha1.DatasetLabel] != ds.Name {
		t.Errorf("labels = %v, want %s=%s", job.Labels, osrmv1alpha1.DatasetLabel, ds.Name)
	}
	if job.Spec.BackoffLimit == nil || *job.Spec.BackoffLimit != compileBackoffLimit {
		t.Errorf("backoffLimit = %v, want %d", job.Spec.BackoffLimit, compileBackoffLimit)
	}

	assertPodFailurePolicy(t, job)

	pod := job.Spec.Template.Spec
	if pod.RestartPolicy != corev1.RestartPolicyNever {
		t.Errorf("restartPolicy = %q, want Never", pod.RestartPolicy)
	}
	if got := job.Spec.Template.Annotations["cluster-autoscaler.kubernetes.io/safe-to-evict"]; got != "false" {
		t.Errorf("safe-to-evict annotation = %q, want false", got)
	}

	assertVolumes(t, pod, ds)

	assertPodNonRoot(t, pod)
	assertDownloadInitContainer(t, pod, ds)
	assertCompileContainer(t, pod, ds)
}

// assertVolumes checks the pod exposes the build PVC.
func assertVolumes(t *testing.T, pod corev1.PodSpec, ds *osrmv1alpha1.OSRMDataset) {
	t.Helper()
	var sawPVC bool
	for _, v := range pod.Volumes {
		if v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == storage.GetBuildStorageName(ds.Name) {
			sawPVC = true
		}
	}
	if !sawPVC {
		t.Errorf("volumes = %v, want the build PVC", pod.Volumes)
	}
}

// assertPodNonRoot checks the pod runs non-root with an fsGroup so the shared build
// PVC is group-writable by both containers.
func assertPodNonRoot(t *testing.T, pod corev1.PodSpec) {
	t.Helper()
	sc := pod.SecurityContext
	if sc == nil || sc.RunAsNonRoot == nil || !*sc.RunAsNonRoot ||
		sc.RunAsUser == nil || *sc.RunAsUser == 0 || sc.FSGroup == nil {
		t.Errorf("pod securityContext = %+v, want non-root with fsGroup", sc)
	}
}

// assertDownloadInitContainer checks the download initContainer: curl image, POSIX sh,
// the curl/404 fetch script, hardened, with REGION/SOURCE_DATE from spec.
func assertDownloadInitContainer(t *testing.T, pod corev1.PodSpec, ds *osrmv1alpha1.OSRMDataset) {
	t.Helper()
	if len(pod.InitContainers) != 1 {
		t.Fatalf("initContainers = %d, want 1 (download)", len(pod.InitContainers))
	}
	dl := pod.InitContainers[0]
	if dl.Name != downloadContainerName || dl.Image != curlImage {
		t.Errorf("init container = %q/%q, want %q/%q", dl.Name, dl.Image, downloadContainerName, curlImage)
	}
	assertHardenedContainer(t, dl)
	if len(dl.Command) != 3 || dl.Command[0] != shellInterpreter ||
		!strings.Contains(dl.Command[2], "curl") || !strings.Contains(dl.Command[2], "http_code") {
		t.Errorf("download command = %v, want [/bin/sh -c <curl fetch script>]", dl.Command)
	}
	if env := envMap(dl.Env); env[envRegion] != ds.Spec.Region || env[envSourceDate] != ds.Spec.SourceDate {
		t.Errorf("download env = %v, want REGION/SOURCE_DATE from spec", env)
	}
}

// assertCompileContainer checks the main container: osrm image, hardened, /data mount,
// spec env, and an extract/contract-only script (download moved to the initContainer).
func assertCompileContainer(t *testing.T, pod corev1.PodSpec, ds *osrmv1alpha1.OSRMDataset) {
	t.Helper()
	if len(pod.Containers) != 1 {
		t.Fatalf("containers = %d, want 1", len(pod.Containers))
	}
	ctr := pod.Containers[0]
	if ctr.Image != GetOSRMImage("latest") {
		t.Errorf("image = %q, want %q", ctr.Image, GetOSRMImage("latest"))
	}
	assertHardenedContainer(t, ctr)
	if len(ctr.VolumeMounts) != 1 || ctr.VolumeMounts[0].MountPath != dataMountPath {
		t.Errorf("volumeMounts = %v, want mount at %s", ctr.VolumeMounts, dataMountPath)
	}
	if env := envMap(ctr.Env); env[envRegion] != ds.Spec.Region || env[envProfile] != ds.Spec.Profile ||
		env[envSourceDate] != ds.Spec.SourceDate {
		t.Errorf("env = %v, want REGION/PROFILE/SOURCE_DATE from spec", env)
	}
	script := ctr.Command[2]
	// /bin/sh, not bash: recent osrm-backend images (v6.0.0+) ship no bash.
	if len(ctr.Command) != 3 || ctr.Command[0] != shellInterpreter || ctr.Command[1] != "-c" {
		t.Errorf("command = %v, want [/bin/sh -c <script>]", ctr.Command)
	}
	if !strings.Contains(script, "osrm-extract") || !strings.Contains(script, "osrm-contract") {
		t.Errorf("command script missing osrm-extract/osrm-contract: %q", script)
	}
	// The download moved to the initContainer — the compile container installs/downloads nothing.
	if strings.Contains(script, "apt-get") || strings.Contains(script, "curl") {
		t.Errorf("compile script should not download or install anything: %q", script)
	}
}

// assertHardenedContainer checks a container drops all capabilities, blocks privilege
// escalation, and runs with a read-only root filesystem.
func assertHardenedContainer(t *testing.T, c corev1.Container) {
	t.Helper()
	sc := c.SecurityContext
	if sc == nil || sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation {
		t.Errorf("%s: want allowPrivilegeEscalation=false, got %+v", c.Name, sc)
		return
	}
	if sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem {
		t.Errorf("%s: want readOnlyRootFilesystem=true, got %+v", c.Name, sc.ReadOnlyRootFilesystem)
	}
	if sc.Capabilities == nil || len(sc.Capabilities.Drop) != 1 || sc.Capabilities.Drop[0] != "ALL" {
		t.Errorf("%s: want capabilities drop [ALL], got %+v", c.Name, sc.Capabilities)
	}
}

func envMap(env []corev1.EnvVar) map[string]string {
	m := map[string]string{}
	for _, e := range env {
		m[e.Name] = e.Value
	}
	return m
}

func TestReconcilePhase(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name  string
		conds []batchv1.JobCondition
		want  JobPhase
	}{
		{"succeeded", []batchv1.JobCondition{jobCond(batchv1.JobComplete, corev1.ConditionTrue)}, JobSucceeded},
		{"failed", []batchv1.JobCondition{jobCond(batchv1.JobFailed, corev1.ConditionTrue)}, JobFailed},
		{"failed - backoff limit reason stays generic", []batchv1.JobCondition{{
			Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded",
		}}, JobFailed},
		// Every fail-fast rule stamps the same PodFailurePolicy reason; with no
		// surviving pod to attribute from, the failure must stay generic — the
		// old unconditional SourceNotFound mapping was a misattribution.
		{"pod failure policy without surviving pods stays generic", []batchv1.JobCondition{{
			Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: batchv1.JobReasonPodFailurePolicy,
		}}, JobFailed},
		{"running - no conditions", nil, JobRunning},
		{"running - complete not true", []batchv1.JobCondition{jobCond(batchv1.JobComplete, corev1.ConditionFalse)}, JobRunning},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ds := newOSRMDataset()
			job := existingJob(ds, tt.conds...)

			h := setup(t, ds, job)

			outcome, err := h.Reconcile(ctx, ds)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if outcome.Phase != tt.want {
				t.Errorf("phase = %q, want %q", outcome.Phase, tt.want)
			}
		})
	}
}

func TestReconcileJobConflict(t *testing.T) {
	ctx := context.Background()
	ds := newOSRMDataset()
	// A same-named Job the dataset does NOT own must not be adopted.
	foreign := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: GetCompileJobName(ds.Name), Namespace: ds.Namespace},
	}

	h := setup(t, ds, foreign)

	if _, err := h.Reconcile(ctx, ds); !errors.Is(err, ErrCompileJobConflict) {
		t.Fatalf("err = %v, want ErrCompileJobConflict", err)
	}
}

func TestReconcileErrors(t *testing.T) {
	ctx := context.Background()

	t.Run("wraps Get failure", func(t *testing.T) {
		ds := newOSRMDataset()

		h := setupWithInterceptor(t, interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey,
				obj client.Object, opts ...client.GetOption) error {
				return apierrors.NewInternalError(errors.New("boom"))
			},
		}, ds)

		_, err := h.Reconcile(ctx, ds)
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if !strings.Contains(err.Error(), "retrieving compile job") {
			t.Errorf("error %q should wrap the Get failure", err.Error())
		}
		if !apierrors.IsInternalError(err) {
			t.Errorf("expected an InternalError underneath, got %T: %v", err, err)
		}
	})

	t.Run("wraps pod List failure during failure attribution", func(t *testing.T) {
		ds := newOSRMDataset()

		h := setupWithInterceptor(t, interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList,
				opts ...client.ListOption) error {
				if _, ok := list.(*corev1.PodList); ok {
					return apierrors.NewInternalError(errors.New("boom"))
				}
				return cl.List(ctx, list, opts...)
			},
		}, ds, policyFailedJob(ds))

		_, err := h.Reconcile(ctx, ds)
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if !strings.Contains(err.Error(), "listing compile job pods") {
			t.Errorf("error %q should wrap the pod List failure", err.Error())
		}
	})

	t.Run("wraps Create failure", func(t *testing.T) {
		ds := newOSRMDataset()

		h := setupWithInterceptor(t, interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object,
				opts ...client.CreateOption) error {
				return apierrors.NewInternalError(errors.New("boom"))
			},
		}, ds)

		_, err := h.Reconcile(ctx, ds)
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if !strings.Contains(err.Error(), "creating compile job") {
			t.Errorf("error %q should wrap the Create failure", err.Error())
		}
	})
}

// policyFailedJob is a compile Job whose Failed condition carries the
// PodFailurePolicy reason — what any of the Job's fail-fast rules stamps.
func policyFailedJob(ds *osrmv1alpha1.OSRMDataset) *batchv1.Job {
	return existingJob(ds, batchv1.JobCondition{
		Type: batchv1.JobFailed, Status: corev1.ConditionTrue,
		Reason:  batchv1.JobReasonPodFailurePolicy,
		Message: "Pod default/test-ds-compile-abc12 has condition matching FailJob rule at index 0",
	})
}

// failedJobPod is a Failed pod labeled and controller-owned as one of the compile
// Job's pods, created at the given time so tests can order retries.
func failedJobPod(ds *osrmv1alpha1.OSRMDataset, name string, created time.Time) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         ds.Namespace,
			UID:               types.UID(name + "-uid"),
			Labels:            map[string]string{batchv1.JobNameLabel: GetCompileJobName(ds.Name)},
			CreationTimestamp: metav1.NewTime(created),
			OwnerReferences:   []metav1.OwnerReference{compileJobOwnerRef(ds)},
		},
		Status: corev1.PodStatus{Phase: corev1.PodFailed},
	}
}

// compileJobOwnerRef is a controller owner reference to the compile Job built by
// existingJob, so IsControlledBy(pod, job) is true.
func compileJobOwnerRef(ds *osrmv1alpha1.OSRMDataset) metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion: "batch/v1",
		Kind:       "Job",
		Name:       GetCompileJobName(ds.Name),
		UID:        compileJobUID,
		Controller: new(true),
	}
}

// withoutJobOwner strips the pod's owner references: a pod carrying the job-name
// label but no controller reference to the Job — forged, or left behind by an
// earlier same-name Job incarnation.
func withoutJobOwner(pod *corev1.Pod) *corev1.Pod {
	pod.OwnerReferences = nil
	return pod
}

// withCompileTermination records the compile container as terminated with the
// given reason and exit code.
func withCompileTermination(pod *corev1.Pod, reason string, exitCode int32) *corev1.Pod {
	pod.Status.ContainerStatuses = append(pod.Status.ContainerStatuses, corev1.ContainerStatus{
		Name: compileContainerName,
		State: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{Reason: reason, ExitCode: exitCode},
		},
	})
	return pod
}

// withDownloadTermination records the download initContainer as terminated with
// the given exit code.
func withDownloadTermination(pod *corev1.Pod, exitCode int32) *corev1.Pod {
	pod.Status.InitContainerStatuses = append(pod.Status.InitContainerStatuses, corev1.ContainerStatus{
		Name: downloadContainerName,
		State: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{Reason: "Error", ExitCode: exitCode},
		},
	})
	return pod
}

// Every fail-fast rule stamps the same PodFailurePolicy Job reason, so the cause
// must be attributed from the newest failed pod's container termination states.
func TestReconcilePolicyFailureAttribution(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)

	makePods := func(ds *osrmv1alpha1.OSRMDataset) map[string][]client.Object {
		return map[string][]client.Object{
			"compile OOMKilled": {
				withCompileTermination(failedJobPod(ds, "pod-a", base), oomKilledTerminationReason, oomKilledExitCode),
			},
			// cgroup-v1 nodes and some runtimes report reason "Error" with a
			// bare 137 for the same memory-limit kill.
			"compile exit 137 with reason Error": {
				withCompileTermination(failedJobPod(ds, "pod-a", base), "Error", oomKilledExitCode),
			},
			"download dedicated source-not-found exit code": {
				withDownloadTermination(failedJobPod(ds, "pod-a", base), sourceNotFoundExitCode),
			},
			// backoffLimit retries leave older failed pods behind; the pod that
			// tripped the fail-fast rule is always the newest, so it must win.
			"newest failed pod wins over an older transient failure": {
				withDownloadTermination(failedJobPod(ds, "pod-old", base.Add(-10*time.Minute)), 7),
				withCompileTermination(failedJobPod(ds, "pod-new", base), oomKilledTerminationReason, oomKilledExitCode),
			},
			"no surviving pods": {},
			"failed pod without a classifiable termination": {
				failedJobPod(ds, "pod-a", base),
			},
			// A compile crash that is not an OOM kill must stay generic — the
			// raise-your-memory-limit advice would be wrong.
			"compile failed with a non-OOM exit code": {
				withCompileTermination(failedJobPod(ds, "pod-a", base), "Error", 1),
			},
			// The job-name label is client-forgeable: a labeled pod the Job does
			// not control must never drive attribution, even when it is newer
			// than the owned pod that actually tripped the rule.
			"unowned labeled pod loses to an owned pod": {
				withDownloadTermination(failedJobPod(ds, "pod-owned", base.Add(-10*time.Minute)), sourceNotFoundExitCode),
				withoutJobOwner(withCompileTermination(failedJobPod(ds, "pod-forged", base), oomKilledTerminationReason, oomKilledExitCode)),
			},
			// With only an unowned labeled pod there is nothing trustworthy to
			// attribute from — the failure must stay generic.
			"unowned labeled pod alone stays generic": {
				withoutJobOwner(withCompileTermination(failedJobPod(ds, "pod-forged", base), oomKilledTerminationReason, oomKilledExitCode)),
			},
			// A pod that is not Failed (e.g. the running retry of an ignored
			// eviction) must not be attributed from.
			"non-failed pods are skipped": {
				func() client.Object {
					pod := withCompileTermination(failedJobPod(ds, "pod-running", base), oomKilledTerminationReason, oomKilledExitCode)
					pod.Status.Phase = corev1.PodRunning
					return pod
				}(),
			},
		}
	}

	wants := map[string]JobPhase{
		"compile OOMKilled":                                      JobCompileOOMKilled,
		"compile exit 137 with reason Error":                     JobCompileOOMKilled,
		"download dedicated source-not-found exit code":          JobSourceNotFound,
		"newest failed pod wins over an older transient failure": JobCompileOOMKilled,
		"no surviving pods":                                      JobFailed,
		"unowned labeled pod loses to an owned pod":              JobSourceNotFound,
		"unowned labeled pod alone stays generic":                JobFailed,
		"failed pod without a classifiable termination":          JobFailed,
		"compile failed with a non-OOM exit code":                JobFailed,
		"non-failed pods are skipped":                            JobFailed,
	}

	for name, want := range wants {
		t.Run(name, func(t *testing.T) {
			ds := newOSRMDataset()
			objs := append([]client.Object{ds, policyFailedJob(ds)}, makePods(ds)[name]...)

			h := setup(t, objs...)

			outcome, err := h.Reconcile(ctx, ds)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if outcome.Phase != want {
				t.Errorf("phase = %q, want %q", outcome.Phase, want)
			}
		})
	}
}

// A generic failure must relay the Job's own Failed condition so the dataset
// condition reads e.g. "DeadlineExceeded: ..." instead of a bare failure.
func TestReconcileGenericFailureRelaysJobCondition(t *testing.T) {
	ctx := context.Background()
	ds := newOSRMDataset()
	job := existingJob(ds, batchv1.JobCondition{
		Type: batchv1.JobFailed, Status: corev1.ConditionTrue,
		Reason:  batchv1.JobReasonDeadlineExceeded,
		Message: "Job was active longer than specified deadline",
	})

	h := setup(t, ds, job)

	outcome, err := h.Reconcile(ctx, ds)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if outcome.Phase != JobFailed {
		t.Errorf("phase = %q, want %q", outcome.Phase, JobFailed)
	}
	if !strings.Contains(outcome.FailureDetail, "DeadlineExceeded") ||
		!strings.Contains(outcome.FailureDetail, "active longer") {
		t.Errorf("FailureDetail = %q, want the Job's own reason and message relayed", outcome.FailureDetail)
	}
}

// A policy failure that cannot be attributed still relays the Job's condition
// as generic detail rather than losing it.
func TestReconcileUnattributedPolicyFailureRelaysJobCondition(t *testing.T) {
	ctx := context.Background()
	ds := newOSRMDataset()

	h := setup(t, ds, policyFailedJob(ds))

	outcome, err := h.Reconcile(ctx, ds)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if outcome.Phase != JobFailed {
		t.Errorf("phase = %q, want %q", outcome.Phase, JobFailed)
	}
	if !strings.Contains(outcome.FailureDetail, batchv1.JobReasonPodFailurePolicy) {
		t.Errorf("FailureDetail = %q, want the PodFailurePolicy condition relayed", outcome.FailureDetail)
	}
}

// withoutDatasetOwner strips the Job's owner references: a Job carrying the
// expected name but not controlled by this dataset.
func withoutDatasetOwner(job *batchv1.Job) *batchv1.Job {
	job.OwnerReferences = nil
	return job
}

// adoptedByAnotherJob points the pod's controller reference at a different Job
// that merely reuses the compile Job's name.
func adoptedByAnotherJob(pod *corev1.Pod) *corev1.Pod {
	ref := pod.OwnerReferences[0]
	ref.UID = "a-different-job-uid"
	pod.OwnerReferences = []metav1.OwnerReference{ref}
	return pod
}

func podNames(t *testing.T, c client.Client, ds *osrmv1alpha1.OSRMDataset) []string {
	t.Helper()
	pods := &corev1.PodList{}
	if err := c.List(context.Background(), pods, client.InNamespace(ds.Namespace)); err != nil {
		t.Fatalf("listing pods: %v", err)
	}
	names := make([]string, 0, len(pods.Items))
	for i := range pods.Items {
		names = append(names, pods.Items[i].Name)
	}
	return names
}

func TestReclaimPods(t *testing.T) {
	created := time.Now()

	tests := []struct {
		name        string
		objects     func(ds *osrmv1alpha1.OSRMDataset) []client.Object
		wantPending bool
		wantKept    []string
	}{
		{
			name: "deletes the pods the compile Job owns",
			objects: func(ds *osrmv1alpha1.OSRMDataset) []client.Object {
				return []client.Object{
					policyFailedJob(ds),
					failedJobPod(ds, "test-ds-compile-a", created),
					failedJobPod(ds, "test-ds-compile-b", created),
				}
			},
			wantPending: true,
			wantKept:    nil,
		},
		{
			name: "keeps a labeled pod with no controller owner",
			objects: func(ds *osrmv1alpha1.OSRMDataset) []client.Object {
				return []client.Object{
					policyFailedJob(ds),
					withoutJobOwner(failedJobPod(ds, "forged", created)),
				}
			},
			wantPending: false,
			wantKept:    []string{"forged"},
		},
		{
			name: "keeps a pod controlled by a different Job of the same name",
			objects: func(ds *osrmv1alpha1.OSRMDataset) []client.Object {
				return []client.Object{
					policyFailedJob(ds),
					adoptedByAnotherJob(failedJobPod(ds, "another-jobs-pod", created)),
				}
			},
			wantPending: false,
			wantKept:    []string{"another-jobs-pod"},
		},
		{
			name: "keeps everything when the Job is not controlled by the dataset",
			objects: func(ds *osrmv1alpha1.OSRMDataset) []client.Object {
				return []client.Object{
					withoutDatasetOwner(policyFailedJob(ds)),
					failedJobPod(ds, "not-ours", created),
				}
			},
			wantPending: false,
			wantKept:    []string{"not-ours"},
		},
		{
			name: "is a no-op when the Job is already collected",
			objects: func(ds *osrmv1alpha1.OSRMDataset) []client.Object {
				return []client.Object{}
			},
			wantPending: false,
			wantKept:    nil,
		},
		{
			name: "is a no-op when the Job has no pods left",
			objects: func(ds *osrmv1alpha1.OSRMDataset) []client.Object {
				return []client.Object{policyFailedJob(ds)}
			},
			wantPending: false,
			wantKept:    nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ds := newOSRMDataset()
			h := setup(t, tc.objects(ds)...)

			pending, err := h.ReclaimPods(context.Background(), ds)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if pending != tc.wantPending {
				t.Errorf("pending = %v, want %v", pending, tc.wantPending)
			}

			kept := podNames(t, h.k8s.client, ds)
			if len(kept) != len(tc.wantKept) {
				t.Fatalf("surviving pods = %v, want %v", kept, tc.wantKept)
			}
			for i := range kept {
				if kept[i] != tc.wantKept[i] {
					t.Errorf("surviving pods = %v, want %v", kept, tc.wantKept)
				}
			}
		})
	}
}

// A delete that fails must report no reclaim, so the caller raises it rather than
// recording a cleanup that did not happen.
func TestReclaimPodsReportsADeleteFailure(t *testing.T) {
	ds := newOSRMDataset()
	wantErr := errors.New("boom")

	h := setupWithInterceptor(t, interceptor.Funcs{
		Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
			return wantErr
		},
	}, policyFailedJob(ds), failedJobPod(ds, "test-ds-compile-a", time.Now()))

	pending, err := h.ReclaimPods(context.Background(), ds)
	if !errors.Is(err, wantErr) {
		t.Fatalf("err = %v, want it to wrap %v", err, wantErr)
	}
	if pending {
		t.Error("pending = true after a failed delete, want false")
	}
}

// A pod already gone is a race, not a failure: the next pass re-lists.
func TestReclaimPodsToleratesAnAlreadyDeletedPod(t *testing.T) {
	ds := newOSRMDataset()

	h := setupWithInterceptor(t, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			// Delete twice: the second call is the NotFound the handler must tolerate.
			_ = c.Delete(ctx, obj, opts...)
			return c.Delete(ctx, obj, opts...)
		},
	}, policyFailedJob(ds), failedJobPod(ds, "test-ds-compile-a", time.Now()))

	pending, err := h.ReclaimPods(context.Background(), ds)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !pending {
		t.Error("pending = false, want true after asking a pod to go")
	}
	if err := h.k8s.client.Get(context.Background(),
		types.NamespacedName{Name: "test-ds-compile-a", Namespace: ds.Namespace}, &corev1.Pod{}); err == nil {
		t.Error("the pod should be gone")
	}
}

// A pod replaced under the same name between the list and the delete must survive:
// the delete is pinned to the UID that was ownership-checked. The fake client does
// not enforce UID preconditions, so the interceptor plays the API server's part.
func TestReclaimPodsSparesAPodReplacedUnderTheSameName(t *testing.T) {
	ds := newOSRMDataset()
	const replacementUID types.UID = "replacement-uid"

	h := setupWithInterceptor(t, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			replacement := failedJobPod(ds, obj.GetName(), time.Now())
			replacement.UID = replacementUID
			if err := c.Delete(ctx, obj); err != nil {
				return err
			}
			if err := c.Create(ctx, replacement); err != nil {
				return err
			}
			deleteOpts := &client.DeleteOptions{}
			deleteOpts.ApplyOptions(opts)
			if deleteOpts.Preconditions != nil && deleteOpts.Preconditions.UID != nil &&
				*deleteOpts.Preconditions.UID != replacement.UID {
				return apierrors.NewConflict(corev1.Resource("pods"), obj.GetName(),
					errors.New("UID precondition failed"))
			}
			return c.Delete(ctx, obj)
		},
	}, policyFailedJob(ds), failedJobPod(ds, "test-ds-compile-a", time.Now()))

	if _, err := h.ReclaimPods(context.Background(), ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	live := &corev1.Pod{}
	if err := h.k8s.client.Get(context.Background(),
		types.NamespacedName{Name: "test-ds-compile-a", Namespace: ds.Namespace}, live); err != nil {
		t.Fatalf("the replacement pod was deleted: %v", err)
	}
	if live.UID != replacementUID {
		t.Errorf("live pod UID = %q, want the replacement's %q", live.UID, replacementUID)
	}
}
