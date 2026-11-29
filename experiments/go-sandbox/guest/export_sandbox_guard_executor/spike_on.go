//go:build gosandbox_spike

package export_sandbox_guard_executor

import "strings"

// Spike hooks (timing, KV probe, GC and session toggles), compiled in only with
// -tags gosandbox_spike. Never in a deployed build: user code controls them.
func spike(code, name string) bool { return strings.Contains(code, name) }
