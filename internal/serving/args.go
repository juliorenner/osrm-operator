package serving

import (
	"strconv"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/resource"
)

const (
	threadsFlag      = "--threads"
	maxTableSizeFlag = "--max-table-size"
)

// The thread count derived from a CPU limit. Both values are provisional: not measured
// yet, and a load test may change them. More threads than CPUs add concurrency, not throughput:
// a short request or a health check does not queue behind a long table request,
// and the cost of an idle thread is a little memory. The floor keeps a small pod
// able to answer its probes while it serves a long request.
const (
	threadsPerLimitCPU = 2
	minDerivedThreads  = 4
)

// threadsArgs is the --threads flag of the serving command, or nothing when the
// spec sets no thread count and no CPU limit: osrm-routed then runs one thread per
// CPU of the node.
func threadsArgs(serving osrmv1alpha1.ServingSpec) []string {
	threads, ok := servingThreads(serving)
	if !ok {
		return nil
	}
	return []string{threadsFlag, strconv.FormatInt(threads, 10)}
}

func servingThreads(serving osrmv1alpha1.ServingSpec) (int64, bool) {
	if serving.Args.Threads != nil {
		return int64(*serving.Args.Threads), true
	}
	limit, ok := servingCPULimit(serving.Resources)
	if !ok {
		return 0, false
	}
	return threadsForCPULimit(limit), true
}

// servingCPULimit reads spec.serving.resources.limits.cpu. A limit of 0 counts as
// none: the kubelet sets no CPU quota for it.
func servingCPULimit(resources *osrmv1alpha1.ComputeResources) (resource.Quantity, bool) {
	if resources == nil || resources.Limits == nil || resources.Limits.CPU == nil || resources.Limits.CPU.IsZero() {
		return resource.Quantity{}, false
	}
	return *resources.Limits.CPU, true
}

// threadsForCPULimit is the CPU limit times threadsPerLimitCPU, rounded up, and at
// least minDerivedThreads. Integer math on millicores, so 2500m gives exactly 5.
func threadsForCPULimit(limit resource.Quantity) int64 {
	threads := ceilDiv(limit.MilliValue()*threadsPerLimitCPU, 1000)
	return max(threads, minDerivedThreads)
}

func ceilDiv(a, b int64) int64 {
	return (a + b - 1) / b
}

// extraFlags renders each spec.serving.args.extra entry as one token, in order.
// --name=value keeps the value bound to its flag, so a value that starts with a
// dash is never read as a flag of its own.
func extraFlags(extra []osrmv1alpha1.ServingExtraArg) []string {
	args := make([]string, 0, len(extra))
	for _, arg := range extra {
		args = append(args, extraArg(arg))
	}
	return args
}

func extraArg(arg osrmv1alpha1.ServingExtraArg) string {
	if arg.Value == "" {
		return "--" + arg.Name
	}
	return "--" + arg.Name + "=" + arg.Value
}

// maxTableSizeArgs is the --max-table-size flag of the serving command, or nothing
// when the spec does not set it: osrm-routed then keeps its own default.
func maxTableSizeArgs(args osrmv1alpha1.ServingArgsSpec) []string {
	if args.MaxTableSize == nil {
		return nil
	}
	return []string{maxTableSizeFlag, strconv.FormatInt(int64(*args.MaxTableSize), 10)}
}
