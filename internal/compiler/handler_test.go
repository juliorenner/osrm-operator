package compiler

import (
	"context"
	"errors"
	"strings"
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/storage"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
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
			Region:         "europe/croatia",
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
	assertFetchesTheCanonicalExtractURL(t, dl.Command[2])
}

// assertFetchesTheCanonicalExtractURL pins the upstream path: the dated file inside the
// region's own directory. The flat path beside that directory only redirects there, and
// the redirect answers 503 or hangs often enough to fail a build.
func assertFetchesTheCanonicalExtractURL(t *testing.T, script string) {
	t.Helper()
	for _, want := range []string{
		`fetch "` + GeofabrikBaseURL + `/${REGION}/${BASENAME}.osm.pbf"`,
		`fetch "` + GeofabrikBaseURL + `/${REGION}/${BASENAME}.osm.pbf.md5"`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("download script missing %s\nscript:\n%s", want, script)
		}
	}
	if strings.Contains(script, `/${REGION}-${SOURCE_DATE}.osm.pbf`) {
		t.Error("download script still fetches the flat path, which only redirects")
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
