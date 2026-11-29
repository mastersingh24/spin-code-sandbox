package export_sandbox_guard_executor

// Memory limits, derived from one deployment number. The deployment must run
// the component with --max-instance-memory = hostMemoryCap (bytes); tests
// assert the structured quota error fires below it.

import "runtime/debug"

const (
	mib = 1 << 20
	// hostMemoryCap is the instance linear-memory cap the deployment sets
	// (spin up --max-instance-memory 536870912).
	hostMemoryCap = 512 * mib
	// maxMemory is yaegi's quota for large VM allocations: the cap minus the
	// snapshot baseline (about 80 MiB) and GC headroom.
	maxMemory = hostMemoryCap / 2
	// gcMemoryLimit makes the Go GC work harder before the heap reaches the
	// cap (a soft limit: it does not stop allocation).
	gcMemoryLimit = hostMemoryCap * 3 / 4
)

// GC policy: GOGC 100 (the default), plus a soft limit below the host cap.
// Both are set here, at init, so a pre-initialized snapshot already carries
// them: resume never calls SetGCPercent (which would force a GC over the
// ~70 MB session). With the GC off, garbage-heavy programs overshot the soft
// limit into the hard cap and trapped (adversary Q1 churn test).
func init() {
	debug.SetMemoryLimit(gcMemoryLimit)
}
