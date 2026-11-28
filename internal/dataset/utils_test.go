package dataset

import (
	"reflect"
	"regexp"
	"strings"
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// A deployment with no scheduling fields must keep producing the exact dataset
// name the pre-scheduling algorithm produced: the name is the dataset's identity,
// so a byte-level change here re-mints (and multi-hour rebuilds) every existing
// deployment's dataset on operator upgrade. The expected name is the literal the
// pre-scheduling algorithm emitted for this pinned tuple — never recompute it
// from the code under test.
func TestGetTargetDatasetNameStableWithoutScheduling(t *testing.T) {
	dep := stableNameDeployment()

	// sha256("europe/croatia|car|260711|v6.1.0")[:10] as of the pre-scheduling algorithm.
	const want = "croatia-routing-796e214268"
	if got := GetTargetDatasetName(dep); got != want {
		t.Errorf("GetTargetDatasetName = %q, want the pre-scheduling literal %q "+
			"(a change re-mints every fleet's dataset on upgrade)", got, want)
	}
}

// stableNameDeployment is the pinned identity tuple whose dataset name the
// upgrade-stability tests guard byte for byte.
func stableNameDeployment() *osrmv1alpha1.OSRMDeployment {
	return &osrmv1alpha1.OSRMDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "croatia-routing"},
		Spec: osrmv1alpha1.OSRMDeploymentSpec{
			Dataset: osrmv1alpha1.DatasetSpec{
				Region:         "europe/croatia",
				Profile:        "car",
				SourceDate:     "260711",
				BackendVersion: "v6.1.0",
			},
		},
	}
}

const (
	// poolLabelKey with buildPoolValue/servePoolValue form the representative
	// node-pool selectors the scheduling tests target.
	poolLabelKey   = "pool"
	buildPoolValue = "build"
	servePoolValue = "serve"
)

// schedulingToleration returns a representative dedicated-pool toleration
// targeting the given pool value.
func schedulingToleration(value string) corev1.Toleration {
	return corev1.Toleration{
		Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: value,
		Effect: corev1.TaintEffectNoSchedule,
	}
}

// The spec.dataset scheduling pair is part of the dataset identity: an edit must
// mint a new name (rebuild + swap), while equal content must always mint the same
// name regardless of map insertion order (canonical encoding).
func TestGetTargetDatasetNameSchedulingSensitivity(t *testing.T) {
	base := newDeployment()
	baseName := GetTargetDatasetName(base)

	withSelector := newDeployment()
	withSelector.Spec.Dataset.Job = &osrmv1alpha1.BuildJobSpec{
		NodeSelector: map[string]string{poolLabelKey: buildPoolValue, "zone": "a"},
	}
	selectorName := GetTargetDatasetName(withSelector)
	if selectorName == baseName {
		t.Error("adding a nodeSelector must change the dataset name")
	}

	// Same selector content inserted in the opposite order must hash identically.
	reordered := newDeployment()
	reordered.Spec.Dataset.Job = &osrmv1alpha1.BuildJobSpec{NodeSelector: map[string]string{}}
	reordered.Spec.Dataset.Job.NodeSelector["zone"] = "a"
	reordered.Spec.Dataset.Job.NodeSelector[poolLabelKey] = buildPoolValue
	if got := GetTargetDatasetName(reordered); got != selectorName {
		t.Errorf("equal selector content hashed differently: %q vs %q", got, selectorName)
	}

	withToleration := newDeployment()
	withToleration.Spec.Dataset.Job = &osrmv1alpha1.BuildJobSpec{
		Tolerations: []corev1.Toleration{schedulingToleration(buildPoolValue)},
	}
	tolerationName := GetTargetDatasetName(withToleration)
	if tolerationName == baseName {
		t.Error("adding a toleration must change the dataset name")
	}

	changed := newDeployment()
	changed.Spec.Dataset.Job = &osrmv1alpha1.BuildJobSpec{
		Tolerations: []corev1.Toleration{schedulingToleration(servePoolValue)},
	}
	if got := GetTargetDatasetName(changed); got == tolerationName {
		t.Error("different toleration content must change the dataset name")
	}

	timed := schedulingToleration(buildPoolValue)
	timed.Effect = corev1.TaintEffectNoExecute
	timed.TolerationSeconds = ptr.To(int64(30))
	seconds := newDeployment()
	seconds.Spec.Dataset.Job = &osrmv1alpha1.BuildJobSpec{Tolerations: []corev1.Toleration{timed}}
	if got := GetTargetDatasetName(seconds); got == tolerationName {
		t.Error("a toleration differing in effect/tolerationSeconds must change the dataset name")
	}
}

// The scheduling encoding must be injective: distinct scheduling content must
// never collide into one dataset name, or two different scheduling intents would
// silently share a single dataset. Each pair below embeds the encoder's own
// delimiters inside a component, which makes plain delimiter concatenation
// collide.
func TestGetTargetDatasetNameSchedulingInjective(t *testing.T) {
	t.Run("nodeSelector value embedding the entry delimiters", func(t *testing.T) {
		// Plain "k=v" joined with "," renders both selectors as `a=b,c=d`.
		one := newDeployment()
		one.Spec.Dataset.Job = &osrmv1alpha1.BuildJobSpec{NodeSelector: map[string]string{"a": "b,c=d"}}
		two := newDeployment()
		two.Spec.Dataset.Job = &osrmv1alpha1.BuildJobSpec{NodeSelector: map[string]string{"a": "b", "c": "d"}}
		if GetTargetDatasetName(one) == GetTargetDatasetName(two) {
			t.Error("distinct nodeSelector content must not mint the same dataset name")
		}
	})

	t.Run("toleration value embedding the field delimiters", func(t *testing.T) {
		// Plain "/"-joined fields with ","-joined items render both lists as
		// `k/Equal/v/NoSchedule/,k2/Exists///`: one value carrying the
		// delimiters impersonates a whole second toleration.
		one := newDeployment()
		one.Spec.Dataset.Job = &osrmv1alpha1.BuildJobSpec{Tolerations: []corev1.Toleration{{
			Key: "k", Operator: corev1.TolerationOpEqual, Value: "v/NoSchedule/,k2/Exists/",
		}}}
		two := newDeployment()
		two.Spec.Dataset.Job = &osrmv1alpha1.BuildJobSpec{Tolerations: []corev1.Toleration{
			{
				Key: "k", Operator: corev1.TolerationOpEqual, Value: "v",
				Effect: corev1.TaintEffectNoSchedule,
			},
			{Key: "k2", Operator: corev1.TolerationOpExists},
		}}
		if GetTargetDatasetName(one) == GetTargetDatasetName(two) {
			t.Error("distinct toleration content must not mint the same dataset name")
		}
	})
}

// quantityPtr parses s into a *resource.Quantity for test literals.
func quantityPtr(t *testing.T, s string) *resource.Quantity {
	t.Helper()
	q, err := resource.ParseQuantity(s)
	if err != nil {
		t.Fatalf("bad quantity literal %q: %v", s, err)
	}
	return &q
}

// The spec.dataset.job resources block is part of the dataset identity: an edit to
// any of its four leaves must mint a new name (rebuild + swap), while equal
// content spelled differently within one format family ("0.5" vs "500m") must
// mint the same name, and an unset/empty block must append nothing so existing
// deployments keep their pre-resources names on operator upgrade.
func TestGetTargetDatasetNameResourcesSensitivity(t *testing.T) {
	base := newDeployment()
	baseName := GetTargetDatasetName(base)

	leaves := []struct {
		name string
		res  *osrmv1alpha1.ComputeResources
	}{
		{"requests.cpu", &osrmv1alpha1.ComputeResources{
			Requests: &osrmv1alpha1.ComputeQuantities{CPU: quantityPtr(t, "500m")},
		}},
		{"requests.memory", &osrmv1alpha1.ComputeResources{
			Requests: &osrmv1alpha1.ComputeQuantities{Memory: quantityPtr(t, "1Gi")},
		}},
		{"limits.cpu", &osrmv1alpha1.ComputeResources{
			Limits: &osrmv1alpha1.ComputeQuantities{CPU: quantityPtr(t, "2")},
		}},
		{"limits.memory", &osrmv1alpha1.ComputeResources{
			Limits: &osrmv1alpha1.ComputeQuantities{Memory: quantityPtr(t, "8Gi")},
		}},
	}
	for _, tc := range leaves {
		t.Run("setting "+tc.name+" changes the name", func(t *testing.T) {
			dep := newDeployment()
			dep.Spec.Dataset.Job = &osrmv1alpha1.BuildJobSpec{Resources: tc.res}
			if GetTargetDatasetName(dep) == baseName {
				t.Errorf("setting %s must change the dataset name", tc.name)
			}
		})
	}

	t.Run("empty block appends nothing", func(t *testing.T) {
		dep := newDeployment()
		dep.Spec.Dataset.Job = &osrmv1alpha1.BuildJobSpec{Resources: &osrmv1alpha1.ComputeResources{}}
		if got := GetTargetDatasetName(dep); got != baseName {
			t.Errorf("an empty resources block must not change the dataset name: %q vs %q", got, baseName)
		}
	})

	t.Run("equal quantities in different spellings hash identically", func(t *testing.T) {
		fractional := newDeployment()
		fractional.Spec.Dataset.Job = &osrmv1alpha1.BuildJobSpec{Resources: &osrmv1alpha1.ComputeResources{
			Requests: &osrmv1alpha1.ComputeQuantities{CPU: quantityPtr(t, "0.5")},
		}}
		milli := newDeployment()
		milli.Spec.Dataset.Job = &osrmv1alpha1.BuildJobSpec{Resources: &osrmv1alpha1.ComputeResources{
			Requests: &osrmv1alpha1.ComputeQuantities{CPU: quantityPtr(t, "500m")},
		}}
		if got, want := GetTargetDatasetName(fractional), GetTargetDatasetName(milli); got != want {
			t.Errorf("0.5 and 500m are the same quantity and must mint the same name: %q vs %q", got, want)
		}
	})
}

// The resources encoding must be injective: distinct resources content must
// never collide into one dataset name. The pair below spans the requests/limits
// boundary — naively concatenating just the set leaf values (no labels, no
// delimiters) renders both blocks as "12" ("1"+"2" vs "12"), so the encoder's
// labeled, quoted leaves are what keep the names distinct.
func TestGetTargetDatasetNameResourcesInjective(t *testing.T) {
	one := newDeployment()
	one.Spec.Dataset.Job = &osrmv1alpha1.BuildJobSpec{Resources: &osrmv1alpha1.ComputeResources{
		Requests: &osrmv1alpha1.ComputeQuantities{Memory: quantityPtr(t, "1")},
		Limits:   &osrmv1alpha1.ComputeQuantities{CPU: quantityPtr(t, "2")},
	}}
	two := newDeployment()
	two.Spec.Dataset.Job = &osrmv1alpha1.BuildJobSpec{Resources: &osrmv1alpha1.ComputeResources{
		Requests: &osrmv1alpha1.ComputeQuantities{Memory: quantityPtr(t, "12")},
	}}
	if GetTargetDatasetName(one) == GetTargetDatasetName(two) {
		t.Error("distinct resources content must not mint the same dataset name")
	}
}

// Editing spec.serving.resources is a serving-config change (in-place rollout),
// never a dataset-definition change: it must not move the dataset name, while
// the same block on spec.dataset must.
func TestGetTargetDatasetNameIgnoresServingResources(t *testing.T) {
	block := &osrmv1alpha1.ComputeResources{
		Requests: &osrmv1alpha1.ComputeQuantities{CPU: quantityPtr(t, "500m")},
		Limits:   &osrmv1alpha1.ComputeQuantities{Memory: quantityPtr(t, "8Gi")},
	}

	base := newDeployment()
	baseName := GetTargetDatasetName(base)

	servingEdit := newDeployment()
	servingEdit.Spec.Serving.Resources = block
	if got := GetTargetDatasetName(servingEdit); got != baseName {
		t.Errorf("a spec.serving resources edit must not change the dataset name: %q vs %q", got, baseName)
	}

	datasetEdit := newDeployment()
	datasetEdit.Spec.Dataset.Job = &osrmv1alpha1.BuildJobSpec{Resources: block}
	if got := GetTargetDatasetName(datasetEdit); got == baseName {
		t.Error("a spec.dataset.job resources edit must change the dataset name")
	}
}

// Editing the serving pair is a serving-config change (in-place rollout), never a
// dataset-definition change: it must not move the dataset name, while the same
// edit on spec.dataset must.
func TestGetTargetDatasetNameIgnoresServingScheduling(t *testing.T) {
	pairSelector := map[string]string{poolLabelKey: servePoolValue}
	pairTolerations := []corev1.Toleration{schedulingToleration(servePoolValue)}

	base := newDeployment()
	baseName := GetTargetDatasetName(base)

	servingEdit := newDeployment()
	servingEdit.Spec.Serving.NodeSelector = pairSelector
	servingEdit.Spec.Serving.Tolerations = pairTolerations
	if got := GetTargetDatasetName(servingEdit); got != baseName {
		t.Errorf("a spec.serving scheduling edit must not change the dataset name: %q vs %q", got, baseName)
	}

	datasetEdit := newDeployment()
	datasetEdit.Spec.Dataset.Job = &osrmv1alpha1.BuildJobSpec{
		NodeSelector: pairSelector,
		Tolerations:  pairTolerations,
	}
	if got := GetTargetDatasetName(datasetEdit); got == baseName {
		t.Error("a spec.dataset.job scheduling edit must change the dataset name")
	}
}

func TestGetTargetDatasetName(t *testing.T) {
	dep := newDeployment()

	name := GetTargetDatasetName(dep)
	if again := GetTargetDatasetName(dep); again != name {
		t.Errorf("name not deterministic: %q vs %q", name, again)
	}
	if !strings.HasPrefix(name, dep.Name+"-") {
		t.Errorf("name %q should be prefixed with the deployment name", name)
	}

	other := newDeployment()
	other.Spec.Dataset.BackendVersion = "v6.1.0"
	if GetTargetDatasetName(other) == name {
		t.Error("a different backendVersion must hash to a different dataset name")
	}

	long := newDeployment()
	long.Name = strings.Repeat("very-long-deployment-name-", 3)
	long.Spec.Dataset.Region = "north-america/us/california"
	got := GetTargetDatasetName(long)
	if len(got) > 53 {
		t.Errorf("name %q is %d chars, want <= 53", got, len(got))
	}
	if ok, _ := regexp.MatchString(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`, got); !ok {
		t.Errorf("name %q is not a valid DNS label", got)
	}
}

// The spec.dataset scheduling pair must land verbatim on the minted dataset —
// that copy is what actually places the compile Job's pod — and an empty pair
// must stay empty (nil), not materialize as empty collections.
func TestBuildTargetDatasetCopiesScheduling(t *testing.T) {
	dep := newDeployment()
	timed := schedulingToleration(buildPoolValue)
	timed.TolerationSeconds = ptr.To(int64(30))
	dep.Spec.Dataset.Job = &osrmv1alpha1.BuildJobSpec{
		NodeSelector: map[string]string{poolLabelKey: buildPoolValue},
		Tolerations:  []corev1.Toleration{timed},
	}

	ds, err := BuildTargetDataset(dep, GetTargetDatasetName(dep), buildScheme(t))
	if err != nil {
		t.Fatalf("BuildTargetDataset: %v", err)
	}
	if ds.Spec.Job == nil {
		t.Fatal("job block not copied to the minted dataset")
	}
	if !reflect.DeepEqual(ds.Spec.Job.NodeSelector, dep.Spec.Dataset.Job.NodeSelector) {
		t.Errorf("nodeSelector = %v, want %v", ds.Spec.Job.NodeSelector, dep.Spec.Dataset.Job.NodeSelector)
	}
	if !reflect.DeepEqual(ds.Spec.Job.Tolerations, dep.Spec.Dataset.Job.Tolerations) {
		t.Errorf("tolerations = %v, want %v", ds.Spec.Job.Tolerations, dep.Spec.Dataset.Job.Tolerations)
	}

	t.Run("unset job block stays nil", func(t *testing.T) {
		ds, err := BuildTargetDataset(newDeployment(), GetTargetDatasetName(newDeployment()), buildScheme(t))
		if err != nil {
			t.Fatalf("BuildTargetDataset: %v", err)
		}
		if ds.Spec.Job != nil {
			t.Errorf("job = %v, want nil", ds.Spec.Job)
		}
	})
}

// The spec.dataset.job resources block must land verbatim on the minted dataset —
// that copy is what actually sizes the compile Job's container. (An unset job
// block staying nil is covered by the scheduling copy test above.)
func TestBuildTargetDatasetCopiesResources(t *testing.T) {
	dep := newDeployment()
	dep.Spec.Dataset.Job = &osrmv1alpha1.BuildJobSpec{Resources: &osrmv1alpha1.ComputeResources{
		Requests: &osrmv1alpha1.ComputeQuantities{
			CPU: quantityPtr(t, "500m"), Memory: quantityPtr(t, "1Gi"),
		},
		Limits: &osrmv1alpha1.ComputeQuantities{
			CPU: quantityPtr(t, "2"), Memory: quantityPtr(t, "8Gi"),
		},
	}}

	ds, err := BuildTargetDataset(dep, GetTargetDatasetName(dep), buildScheme(t))
	if err != nil {
		t.Fatalf("BuildTargetDataset: %v", err)
	}
	if ds.Spec.Job == nil {
		t.Fatal("job block not copied to the minted dataset")
	}
	if !reflect.DeepEqual(ds.Spec.Job.Resources, dep.Spec.Dataset.Job.Resources) {
		t.Errorf("resources = %v, want %v", ds.Spec.Job.Resources, dep.Spec.Dataset.Job.Resources)
	}
}

func TestGetTargetDatasetNameTrimsTrailingHyphen(t *testing.T) {
	// A name whose truncation point lands exactly after a hyphen must not
	// produce "--" in the result.
	dep := newDeployment()
	// maxPrefix is 42 (53 - 10 - 1); build a name whose 42nd char is a hyphen.
	dep.Name = strings.Repeat("a", 41) + "-suffix"
	got := GetTargetDatasetName(dep)
	if strings.Contains(got, "--") {
		t.Errorf("name %q must not contain a double hyphen", got)
	}
	if len(got) > 53 {
		t.Errorf("name %q is %d chars, want <= 53", got, len(got))
	}
}

// The effective date is the pin when set. Without a pin it is the later of the
// tracked and the served date, so a tracked date can never move serving backwards.
func TestEffectiveSourceDate(t *testing.T) {
	for _, tc := range []struct {
		name, pin, tracked, served, want string
	}{
		{"pin only", "260701", "", "", "260701"},
		{"pin wins over both status dates", "260701", "260910", "260905", "260701"},
		{"tracked only", "", "260910", "", "260910"},
		{"served only", "", "", "260905", "260905"},
		{"tracked newer than served", "", "260910", "260905", "260910"},
		{"served newer than tracked", "", "260901", "260905", "260905"},
		{"nothing known", "", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dep := newDeployment()
			dep.Spec.Dataset.SourceDate = tc.pin
			dep.Status.Upgrade.SourceDate = tc.tracked
			dep.Status.Served.SourceDate = tc.served
			if got := EffectiveSourceDate(dep); got != tc.want {
				t.Errorf("EffectiveSourceDate = %q, want %q", got, tc.want)
			}
		})
	}
}

// An unpinned deployment hashes the tracked date exactly as a pinned one hashes
// its pin, so the two name the same dataset for the same date.
func TestGetTargetDatasetNameUsesTheEffectiveDate(t *testing.T) {
	pinned := newDeployment()
	pinned.Spec.Dataset.SourceDate = "260910"

	tracked := newDeployment()
	tracked.Spec.Dataset.SourceDate = ""
	tracked.Status.Upgrade.SourceDate = "260910"

	if got, want := GetTargetDatasetName(tracked), GetTargetDatasetName(pinned); got != want {
		t.Errorf("tracked name %q, want the pinned name %q for the same date", got, want)
	}

	tracked.Status.Upgrade.SourceDate = "260911"
	if GetTargetDatasetName(tracked) == GetTargetDatasetName(pinned) {
		t.Error("a different tracked date must hash to a different dataset name")
	}
}

func TestBuildTargetDatasetCopiesTheEffectiveDate(t *testing.T) {
	tracked := newDeployment()
	tracked.Spec.Dataset.SourceDate = ""
	tracked.Status.Upgrade.SourceDate = "260910"
	ds, err := BuildTargetDataset(tracked, "tracked", buildScheme(t))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ds.Spec.SourceDate != "260910" {
		t.Errorf("tracked dataset sourceDate = %q, want the tracked date", ds.Spec.SourceDate)
	}

	pinned := newDeployment()
	pinned.Spec.Dataset.SourceDate = "260701"
	pinned.Status.Upgrade.SourceDate = "260910"
	ds, err = BuildTargetDataset(pinned, "pinned", buildScheme(t))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ds.Spec.SourceDate != "260701" {
		t.Errorf("pinned dataset sourceDate = %q, want the pin", ds.Spec.SourceDate)
	}
}

// The default algorithm must contribute nothing to the dataset identity: a
// deployment that never set the field, and one that set it to "ch", both keep
// the byte-identical name the pre-algorithm code produced. The expected name is
// the same pinned literal TestGetTargetDatasetNameStableWithoutScheduling
// guards — never recompute it from the code under test.
func TestGetTargetDatasetNameStableOnDefaultAlgorithm(t *testing.T) {
	const want = "croatia-routing-796e214268"
	for _, algorithm := range []string{"", osrmv1alpha1.AlgorithmCH} {
		dep := stableNameDeployment()
		dep.Spec.Dataset.Algorithm = algorithm
		if got := GetTargetDatasetName(dep); got != want {
			t.Errorf("algorithm %q: GetTargetDatasetName = %q, want the pre-algorithm literal %q",
				algorithm, got, want)
		}
	}
}

// MLD data is a different artifact, so it must mint a different (and stable) name.
func TestGetTargetDatasetNameChangesOnMLD(t *testing.T) {
	ch := newDeployment()
	mld := newDeployment()
	mld.Spec.Dataset.Algorithm = osrmv1alpha1.AlgorithmMLD

	if GetTargetDatasetName(mld) == GetTargetDatasetName(ch) {
		t.Error("algorithm mld must mint a different dataset name than ch")
	}
	again := newDeployment()
	again.Spec.Dataset.Algorithm = osrmv1alpha1.AlgorithmMLD
	if GetTargetDatasetName(mld) != GetTargetDatasetName(again) {
		t.Error("equal mld content must mint the same dataset name")
	}
}

// The algorithm must land on the minted dataset: that copy is what the compile
// Job and the serving command read.
func TestBuildTargetDatasetCopiesAlgorithm(t *testing.T) {
	dep := newDeployment()
	dep.Spec.Dataset.Algorithm = osrmv1alpha1.AlgorithmMLD

	ds, err := BuildTargetDataset(dep, GetTargetDatasetName(dep), buildScheme(t))
	if err != nil {
		t.Fatalf("BuildTargetDataset: %v", err)
	}
	if ds.Spec.Algorithm != osrmv1alpha1.AlgorithmMLD {
		t.Errorf("algorithm = %q, want %q", ds.Spec.Algorithm, osrmv1alpha1.AlgorithmMLD)
	}
}
