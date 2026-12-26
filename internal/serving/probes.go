package serving

import (
	"k8s.io/utils/ptr"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
)

// probeTiming is the timing of one serving probe once its defaults are filled in.
type probeTiming struct {
	periodSeconds    int32
	timeoutSeconds   int32
	failureThreshold int32
}

var (
	// The 15-minute startup window must cover dataset load PLUS lazy snapshot
	// hydration: restored cloud disks pull blocks on first read at ~50-100 MB/s. The
	// period is short so a loaded server is noticed within seconds. The admission rule
	// on ServingProbesSpec.Startup repeats these three defaults.
	defaultStartupProbeTiming = probeTiming{periodSeconds: 2, timeoutSeconds: 1, failureThreshold: 450}

	// osrm-routed answers probes on its request threads, so a busy or cold pod
	// answers late. Readiness takes such a pod out of the Service after ~30s,
	// which sheds its load; 2s rather than 1s keeps a briefly busy pod in rotation.
	defaultReadinessProbeTiming = probeTiming{periodSeconds: 10, timeoutSeconds: 2, failureThreshold: 3}

	// Liveness kills only a pod silent for ~5 minutes (30 x 10s, 5s each to answer).
	// The old shared 1s x 3 probe killed healthy pods on a GKE cluster: cold mmap
	// pods at normal load and heap pods at their CPU limit, each kill a full reload.
	// A pod failing readiness is already out of the Service, so waiting costs
	// capacity, not errors, and a cold mmap pod was seen silent for minutes.
	defaultLivenessProbeTiming = probeTiming{periodSeconds: 10, timeoutSeconds: 5, failureThreshold: 30}
)

func startupProbeTiming(probes osrmv1alpha1.ServingProbesSpec) probeTiming {
	return defaultStartupProbeTiming.overriddenBy(probes.Startup)
}

func readinessProbeTiming(probes osrmv1alpha1.ServingProbesSpec) probeTiming {
	return defaultReadinessProbeTiming.overriddenBy(probes.Readiness)
}

func livenessProbeTiming(probes osrmv1alpha1.ServingProbesSpec) probeTiming {
	return defaultLivenessProbeTiming.overriddenBy(probes.Liveness)
}

// overriddenBy replaces each default the spec sets, field by field, so setting one
// field keeps the other two defaults.
func (defaults probeTiming) overriddenBy(spec *osrmv1alpha1.ServingProbeSpec) probeTiming {
	if spec == nil {
		return defaults
	}
	return probeTiming{
		periodSeconds:    ptr.Deref(spec.PeriodSeconds, defaults.periodSeconds),
		timeoutSeconds:   ptr.Deref(spec.TimeoutSeconds, defaults.timeoutSeconds),
		failureThreshold: ptr.Deref(spec.FailureThreshold, defaults.failureThreshold),
	}
}

// longestStartupWindowSeconds is the upper bound on how long startup checks can fail
// before the pod is restarted. While the dataset loads the port is closed, so each
// check is refused at once and the window is period x threshold. Only a check that
// hangs lasts its timeout, and the kubelet starts the next one right after it.
func longestStartupWindowSeconds(startup probeTiming) int32 {
	return max(startup.periodSeconds, startup.timeoutSeconds) * startup.failureThreshold
}
