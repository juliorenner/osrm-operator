package serving

import (
	"math"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
)

// probeTimings is the timing of one serving probe once its defaults are filled in.
type probeTimings struct {
	periodSeconds    int32
	timeoutSeconds   int32
	failureThreshold int32
}

var (
	// The startup window (period x threshold, 15 minutes) must cover dataset load
	// PLUS lazy snapshot hydration: restored cloud disks pull blocks on first read
	// at ~50-100 MB/s. A larger region raises it through spec.serving.probes. The
	// period is short because the kubelet notices a started server only on the next
	// tick, and a tick costs one refused connection while the server is still
	// loading. The 1s answer timeout is the Kubernetes default, spelled out.
	// Liveness and readiness only run after startup passes. The admission rule on
	// ServingProbesSpec repeats the period and threshold.
	defaultStartupProbeTimings = probeTimings{periodSeconds: 2, timeoutSeconds: 1, failureThreshold: 450}

	// osrm-routed answers probes on its request threads, so a busy or cold pod
	// answers late. Readiness takes such a pod out of the Service after ~30s,
	// which sheds its load; 2s rather than 1s keeps a briefly busy pod in rotation.
	defaultReadinessProbeTimings = probeTimings{periodSeconds: 10, timeoutSeconds: 2, failureThreshold: 3}

	// Liveness kills only a pod silent for ~5 minutes (30 x 10s, 5s each to answer).
	// The old shared 1s x 3 probe killed healthy pods on a GKE cluster: cold mmap
	// pods at normal load and heap pods at their CPU limit, each kill a full reload.
	// A pod failing readiness is already out of the Service, so waiting costs
	// capacity, not errors, and a cold mmap pod was seen silent for minutes.
	defaultLivenessProbeTimings = probeTimings{periodSeconds: 10, timeoutSeconds: 5, failureThreshold: 30}
)

func startupProbeTimings(probes osrmv1alpha1.ServingProbesSpec) probeTimings {
	return defaultStartupProbeTimings.overriddenBy(probes.Startup)
}

func readinessProbeTimings(probes osrmv1alpha1.ServingProbesSpec) probeTimings {
	return defaultReadinessProbeTimings.overriddenBy(probes.Readiness)
}

func livenessProbeTimings(probes osrmv1alpha1.ServingProbesSpec) probeTimings {
	return defaultLivenessProbeTimings.overriddenBy(probes.Liveness)
}

// overriddenBy replaces each default the spec sets, field by field, so setting one
// field keeps the other two defaults.
func (t probeTimings) overriddenBy(spec *osrmv1alpha1.ServingProbeSpec) probeTimings {
	if spec == nil {
		return t
	}
	if spec.PeriodSeconds != nil {
		t.periodSeconds = *spec.PeriodSeconds
	}
	if spec.TimeoutSeconds != nil {
		t.timeoutSeconds = *spec.TimeoutSeconds
	}
	if spec.FailureThreshold != nil {
		t.failureThreshold = *spec.FailureThreshold
	}
	return t
}

// startupWindowTickSeconds is how far apart startup checks really run: the kubelet
// waits for a check to finish before the next tick, so an answer timeout longer
// than the period stretches every failed check to the timeout.
func startupWindowTickSeconds(startup probeTimings) int32 {
	return max(startup.periodSeconds, startup.timeoutSeconds)
}

// servingProgressDeadlineSeconds is the serving Deployment's progress deadline: the
// startup window plus a margin for the time before the probe starts counting.
// Derived from the startup probe so the two cannot drift. Admission bounds the
// window to a day; the cap keeps a value that skipped admission (a fake client, an
// older schema) from overflowing.
func servingProgressDeadlineSeconds(probes osrmv1alpha1.ServingProbesSpec) int32 {
	startup := startupProbeTimings(probes)
	tick := startupWindowTickSeconds(startup)
	if startup.failureThreshold > 0 &&
		tick > (math.MaxInt32-servingProgressDeadlineMarginSeconds)/startup.failureThreshold {
		return math.MaxInt32
	}
	return tick*startup.failureThreshold + servingProgressDeadlineMarginSeconds
}
