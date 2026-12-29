package serving

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"
)

// An explicit spec.serving.args.threads wins. Without it, a CPU limit gives twice
// the limit, rounded up, and never fewer than the floor. Without a CPU limit no
// thread count is passed at all.
func TestThreadsArgs(t *testing.T) {
	for _, tc := range []struct {
		name      string
		threads   *int32
		resources *osrmv1alpha1.ComputeResources
		want      []string
	}{
		{name: "nothing set passes no thread count"},
		{name: "explicit value", threads: ptr.To[int32](6), want: []string{threadsFlag, "6"}},
		{name: "explicit value wins over the CPU limit", threads: ptr.To[int32](3),
			resources: cpuLimit("8"), want: []string{threadsFlag, "3"}},
		{name: "explicit value below the floor is kept", threads: ptr.To[int32](1),
			resources: cpuLimit("8"), want: []string{threadsFlag, "1"}},
		{name: "limit 3 gives 6", resources: cpuLimit("3"), want: []string{threadsFlag, "6"}},
		{name: "limit 250m gives the floor of 4", resources: cpuLimit("250m"), want: []string{threadsFlag, "4"}},
		{name: "limit 2500m gives 5", resources: cpuLimit("2500m"), want: []string{threadsFlag, "5"}},
		{name: "limit 1250m rounds 2.5 up to 3, then the floor gives 4", resources: cpuLimit("1250m"),
			want: []string{threadsFlag, "4"}},
		{name: "limit 2 gives exactly the floor", resources: cpuLimit("2"), want: []string{threadsFlag, "4"}},
		{name: "limit 3001m rounds 6.002 up to 7", resources: cpuLimit("3001m"), want: []string{threadsFlag, "7"}},
		{name: "a large limit of 96 gives 192", resources: cpuLimit("96"), want: []string{threadsFlag, "192"}},
		{name: "a CPU limit of 0 counts as no limit", resources: cpuLimit("0")},
		{name: "a CPU request without a limit passes no thread count", resources: &osrmv1alpha1.ComputeResources{
			Requests: &osrmv1alpha1.ComputeQuantities{CPU: ptr.To(resource.MustParse("4"))}}},
		{name: "a memory limit without a CPU limit passes no thread count", resources: &osrmv1alpha1.ComputeResources{
			Limits: &osrmv1alpha1.ComputeQuantities{Memory: ptr.To(resource.MustParse("4Gi"))}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serving := osrmv1alpha1.ServingSpec{Resources: tc.resources}
			serving.Args.Threads = tc.threads

			if got := threadsArgs(serving); !slices.Equal(got, tc.want) {
				t.Errorf("threadsArgs = %v, want %v", got, tc.want)
			}
		})
	}
}

// An explicit spec.serving.args.maxTableSize is passed as is. Unset, nothing is
// passed and osrm-routed keeps its own default of 100 coordinates.
func TestMaxTableSizeArgs(t *testing.T) {
	for _, tc := range []struct {
		name         string
		maxTableSize *int32
		want         []string
	}{
		{name: "unset passes nothing"},
		{name: "a set value", maxTableSize: ptr.To[int32](8000), want: []string{maxTableSizeFlag, "8000"}},
		{name: "the minimum of 1", maxTableSize: ptr.To[int32](1), want: []string{maxTableSizeFlag, "1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := osrmv1alpha1.ServingArgsSpec{MaxTableSize: tc.maxTableSize}
			if got := maxTableSizeArgs(args); !slices.Equal(got, tc.want) {
				t.Errorf("maxTableSizeArgs = %v, want %v", got, tc.want)
			}
		})
	}
}

// Each extra entry is one token, --name=value or a bare --name, in the order the
// spec lists them. One token keeps a value bound to its own flag: a value that
// starts with a dash is never read as a flag.
func TestExtraFlags(t *testing.T) {
	for _, tc := range []struct {
		name  string
		extra []osrmv1alpha1.ServingExtraArg
		want  []string
	}{
		{name: "none"},
		{name: "a flag with a value", extra: []osrmv1alpha1.ServingExtraArg{matchingSizeArg},
			want: []string{matchingSizeFlag}},
		{name: "a flag without a value", extra: []osrmv1alpha1.ServingExtraArg{{Name: "some-switch"}},
			want: []string{"--some-switch"}},
		{name: "a negative value stays on its flag",
			extra: []osrmv1alpha1.ServingExtraArg{{Name: "max-matching-radius", Value: "-1.0"}},
			want:  []string{"--max-matching-radius=-1.0"}},
		{name: "order is kept", extra: []osrmv1alpha1.ServingExtraArg{
			matchingSizeArg, {Name: "keepalive-timeout", Value: "10"}, {Name: "verbosity", Value: "WARNING"}},
			want: []string{matchingSizeFlag, "--keepalive-timeout=10", "--verbosity=WARNING"}},
		// A list flag takes one entry per value; both stay, in order.
		{name: "a repeated name renders twice", extra: []osrmv1alpha1.ServingExtraArg{
			{Name: featureDatasetName, Value: "ROUTE_STEPS"}, {Name: featureDatasetName, Value: "ROUTE_GEOMETRY"}},
			want: []string{"--disable-feature-dataset=ROUTE_STEPS", "--disable-feature-dataset=ROUTE_GEOMETRY"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := extraFlags(tc.extra); !slices.Equal(got, tc.want) {
				t.Errorf("extraFlags = %v, want %v", got, tc.want)
			}
		})
	}
}

// A drift guard for the four flags the code renders itself (--threads,
// --max-table-size, --algorithm, --mmap): each must have an admission rule on
// spec.serving.args.extra, or a user could set it twice. It does not check the
// names the operator only relies on (port, ip, base, ...); the envtest specs do.
func TestExtraArgRulesRejectEveryOperatorFlag(t *testing.T) {
	rules := strings.Join(extraArgRulesOfGeneratedCRD(t), "\n")
	for _, flag := range []string{threadsFlag, maxTableSizeFlag, algorithmFlag, mmapFlag} {
		name := strings.TrimPrefix(strings.SplitN(flag, "=", 2)[0], "--")
		if !strings.Contains(rules, fmt.Sprintf("'%s'", name)) {
			t.Errorf("no rule on spec.serving.args.extra items names %q (from %q)", name, flag)
		}
	}
}

// extraArgRulesOfGeneratedCRD returns the validation rules on the items of
// spec.serving.args.extra in the generated OSRMDeployment CRD.
func extraArgRulesOfGeneratedCRD(t *testing.T) []string {
	t.Helper()
	extra := servingSchemaOfGeneratedCRD(t, "args", "extra")
	if extra.Items == nil {
		t.Fatal("spec.serving.args.extra has no items schema")
	}
	rules := make([]string, 0, len(extra.Items.Validations))
	for _, v := range extra.Items.Validations {
		rules = append(rules, v.Rule)
	}
	return rules
}

// matchingSizeArg is the extra flag the tests use, and matchingSizeFlag how it renders.
var matchingSizeArg = osrmv1alpha1.ServingExtraArg{Name: "max-matching-size", Value: "1000"}

const matchingSizeFlag = "--max-matching-size=1000"

// featureDatasetName is a flag that takes a list of values.
const featureDatasetName = "disable-feature-dataset"

func cpuLimit(limit string) *osrmv1alpha1.ComputeResources {
	return &osrmv1alpha1.ComputeResources{
		Limits: &osrmv1alpha1.ComputeQuantities{CPU: ptr.To(resource.MustParse(limit))},
	}
}
