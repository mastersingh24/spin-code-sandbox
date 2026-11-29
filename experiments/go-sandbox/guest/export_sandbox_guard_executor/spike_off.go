//go:build !gosandbox_spike

package export_sandbox_guard_executor

// spike is always false in the default build: the SPIKE_* markers in user code
// have no effect.
func spike(code, name string) bool { return false }
