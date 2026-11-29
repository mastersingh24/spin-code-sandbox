# Go sandbox feasibility: architect, round 2 (answers to the adversary)

Context: the adversary tested **yaegi v0.16.3**, and I tested **yaegi v2.0.1**. Both of us found that the same shell survives: mainline Go 1.27 plus componentize-go, composed with the unmodified guard and guard-io. The disagreement is mostly about which interpreter goes inside that shell.

All new evidence comes from my final v2 build: Wizer snapshot, Spin 4.3, port 3026. It is `compose/yaegi-wizer.wasm`, built by `scripts/wizer-pipeline.sh`. I copied the adversary's programs into `architect/adv-progs/`. `scripts/compare.py` runs each program natively with `go run` (Go 1.27.4) and through the sandbox, then diffs stdout. No tracked repo files were changed.

## 1. Language fidelity: v2 passes the corpus that broke v0

**12-program "typical Go" corpus (adversary progs3):** **12/12 MATCH** native output on the final build.

| Programs | Result |
|---|---|
| bufioscan, deferrecover, embedding, errorsas, genericconstraint, genericmap, jsonmap, regexp, stringer, timefmt, workerpool | MATCH |
| mathrand | MATCH after a fix (below) |

On my first run, `mathrand.go` failed with `"math/rand/v2" imported as rand and not used`. The cause is a v2 `Session` bug. When a later input re-adds earlier imports, the soft-error filter matches only the string `imported and not used`. gc phrases the error differently, `imported as X and not used`, when the path's last element (`v2`) isn't the package name. File mode (`yaegi prog.go`) was never affected.

The fix is one line in my fork (`vm/eval.go`). This is a concession: v2 has its own bugs, even though this one was trivial.

**Feature programs (adversary progs):**

| Programs | Result |
|---|---|
| hello, generics, rangeint, **rangefunc**, **slices121**, **slicesmaps123**, **stringslines124**, json, goroutines, crossrequest, fib | **MATCH** |
| slices2 | Invalid Go. gc rejects it too, and v2 returns the same `cannot infer S` error as a 400 |
| panic | Same semantics as gc (structured error) |
| interpself | Differs only by platform string |

Each v0 failure the adversary cited works on v2: slices/maps, `cmp.Ordered` generics, `Map[T,U]` inference, range-over-func, `errors.As` with a custom error type, and `fmt` of a `[]Stringer`. stdlib coverage is current: `strings.Lines` and `slices.Sorted` work, since the symbol tables are generated for go1.26 and go1.27.

**Where the adversary is right:** on v0 these failures are real, and v0's fidelity is not acceptable for CodeAct. My recommendation depends on v2.

## 2. Crash paths (invariant 4)

| Case | v0 (adversary) | v2 (mine) |
|---|---|---|
| 10k-deep recursion | trap, empty 500 | **10000 and 50000 frames succeed**. The VM uses an explicit frame stack, so there is no Go recursion. Unbounded recursion gives JSON "stack overflow" |
| goroutine panic | trap, empty 500 | **contained** (`GoPanic`). The program continues, and handler mode reports it as a 500 `handler_error` |
| `os.Args[0]` indexing in yaegi init | trap until patched | **not present in v2**. I also set `os.Args = ["main"]` so the snapshot doesn't leak build-time argv |
| deadlock | trap without a watchdog | trap without the guest's timer-guard. With it (`Cancel` plus a context deadline), it returns JSON at the wall limit. **The guest must keep this guard** |
| concurrent map writes (`concurrentmap.go` plus my iterate-while-write `o2.go`) | (stated as a fatal) | **No trap.** wasm Go is single-threaded with cooperative scheduling, so a write can't be interrupted mid-`mapassign`. `PanicOnFatal` also covers plugin maps |
| OOM from large allocations (≥ 64 KiB, including native `strings.Repeat` results) | (trap) | JSON "memory quota exceeded" (`MaxMemory`) |
| **OOM from many small allocations (< 64 KiB each, `o3.go`)** | trap | **STILL TRAPS.** `runtime.throw` in `mallocgcLarge` gives an empty 500. **Conceded.** This is the same class as the AGENTS.md known gap for TS and Python, and the host memory cap still applies. A possible mitigation is a heap check at yaegi's budget checkpoints (fork patch, untested) |
| busy loop | hangs | JSON "execution budget exhausted" after about 1.5 s |

Residual traps on v2: Go runtime fatals that yaegi can't see before they happen. That means heap exhaustion through small allocations, and anything that bypasses the VM's accounting. **Conceded: v2 makes invariant 4 hold for ordinary and buggy code, not for an adversarial memory hog.** That matches TS and Python today.

## 3. reflect giving raw memory access: blocked in v2, and the design doesn't depend on that

- The adversary's `reflectpoke.go` is **refused at load time** on v2: `(reflect.Value).UnsafePointer is restricted`, `reflect.NewAt is restricted`, `an expression of type unsafe.Pointer is restricted`. The check is type-level, so any expression of type `unsafe.Pointer` anywhere is rejected.
- `unsafepoke.go` gets 400 `import "unsafe" is restricted`. `syscall` is also refused, and so is a `//go:linkname` file (it needs `unsafe`). `reflect.SliceAt` is unsupported and refused at load.
- `reflect.Value.Pointer()` and `UnsafeAddr()` still return a **uintptr**, which leaks a numeric address. There is no way back to a pointer without `unsafe`.
- Data races that forge interfaces need preemption mid-write, which wasm Go doesn't have.
- **Agreed design rule, and the design already satisfies it:** no security policy lives in guest memory.
  - KV namespacing and the kvEnabled check are in guard-io, a separate component with separate memory.
  - Egress filtering is in guard-io.
  - The only direct host imports from the guest are the allowlisted harmless ones; the `check-imports` logic passes.
  - yaegi's limits (Budget, MaxMemory, restricted stdlib) are robustness features. If an exploit broke them, the user could hang or crash their own instance, which breaks invariant 4, but could not break invariants 1–3.

## 4. Host compatibility and toolchain pinning

- **Direct `@0.2.12` host imports work on old Spin.** The same composed component runs fully (script, handler, stdout/stderr) on **Spin 3.0.0** (Nov 2024), **3.4.1**, **4.0.0**, and 4.3.0. The full yaegi snapshot build also works on **Spin 3.0.0**: script, egress to example.com, KV, and handler.
  - Wasmtime links WASI 0.2.x imports to any definition in the same 0.2 semver bucket. The remaining risk is only if a guest imports a function added after the host's WASI version; the adapter uses long-standing functions.
  - SpinKube and containerd-shim-spin inherit this from the Spin runtime they embed, so shims based on Spin 3.0 or later should work. I did not test a shim directly.
- **This is not new.** The existing **TS guest**, which I built in scratch, also imports `wasi:*@0.2.12` straight from the host.
- **The Rust 1.100 failure is also pre-existing and not Go-specific.** The current TS guest fails to compose against Rust-1.100 guards with the identical `resource types are not the same` error, and works against Rust-1.95 guards. So guard-io's composability already depends on the Rust version.
- **Implications for CI:** CI pins 1.95 (`test.yml`), but the README tells local developers to use stable. The repo should add a `rust-toolchain.toml`, and CI should run a "compose all sandboxes" step on any Rust bump. A Go sandbox adds one more guest to that matrix and also pins Go 1.27.x, componentize-go, and the adapter.

## 5. CPU performance

Same machine, Spin 4.3, fresh instance per request:

| Program | v0.16.3 (adversary's guest, measured here) | v2.0.1 (mine) |
|---|---|---|
| hello (total) | **46 ms** | 125–150 ms (snapshot) |
| fib(25) | 0.95 s | 0.20 s total |
| **fib(27)** | **2.34 s** | **0.28 s total (about 0.13 s compute)**, roughly 18x faster |
| fib(30) | not run | 0.71 s |
| fib(32) | not run | 1.63 s (about 1.5 s compute) |

For reference, native yaegi v2 runs fib(32) in 0.50 s, so wasm costs it about 3–4x. Native Go runs fib(32) in 0.01 s.

**Concession:** on trivial programs v0 is faster, because its setup is about 12 ms against v2's about 117 ms remaining `NewSession` cost. Interpreted Go is still about 100x slower than native Go. I did not measure CPU against the Python sandbox.

## 6. Fallback if v2 stalls, and how much is interpreter-agnostic

**Interpreter-agnostic (the bulk of the work, and both of us built it independently):**
- componentize-go guest shell, the executor export, and the `body-stream` resource
- the `net/http` RoundTripper over `wasi:http` set as `DefaultTransport`
- native KV functions (`kvGet`, `kvSet`, ...)
- request building and handler recording (httptest)
- the timer-guard against deadlock
- the Wizer pre-init pipeline (generic for any Go guest)
- the compose file, spin.toml route, `check-imports` entry, smoke gates, examples, SDK `Language` and route mapping, template, and CI.

**Interpreter-specific:**
- about 150 lines of glue: Session creation, eval, error classification, and package registration
- the yaegi fork patches: wasip1 stdtypes data (generated, one line), Session host-packages (about 45 lines), and the unused-import fix (one line).

**Fallbacks, in order:**
1. **Fork or vendor yaegi v2.** It is Apache-2.0, has a conformance suite, and supports N-1/N Go releases. Tracking a new Go release mostly means regenerating data. The patches above are small and could be upstreamed.
2. **yaegi v0.16.3 in the same shell.** The adversary demonstrated it end to end. Its `Use()` makes host packages easy. It needs fork fixes (goroutine recover, a call-depth cap, `os.Args`) and accepts lower fidelity. I'd only ship this with a documented "Go subset" disclaimer.
3. **Per-request compile inside the sandbox** (`cmd/compile` and `cmd/link` for wasip1, plus a wasm interpreter). Full fidelity, but much heavier.

## New since round 1: KV for user code is solved on v2

Round-1 risk 3 is closed. I added `vm.RegisterHostPackageSource` to the fork (about 45 lines): `Session.Import` type-checks declaration-only source for a registered native package and creates a body-less SSA package. The guest also sets `Modes["spin/kv"] = ModeNative`. The adversary's `kvset.go`/`kvget.go` run unchanged:
- kvEnabled=false gives `access denied`;
- sandbox `a` writes and reads back its own value;
- sandbox `b` reads `""` for the same key.

Policy stays in guard-io.

Also fixed: restricted-import refusals now return 400 `compile_error`, and the snapshot argv leak is gone.

## Background work
- My Spin servers from round 1 are all stopped. The adversary-v0 test server on 3033 and the Spin 3.0 test server on 3032 are stopped.
- One server is left: v2 on **3026** (task `bh4yo53w4`), kept for round 3 and safe to stop.
- Processes on 3918 and 3919 belong to the adversary, and I did not touch them.

## Updated verdict: FEASIBLE WITH CAVEATS (unchanged; firmer on fidelity and security, clearer on the residuals)

Caveats:
- It depends on yaegi v2: experimental, with a small fork now carrying three patches.
- The Wizer pipeline is fragile, and latency is about 150 ms (about 550 ms without the snapshot).
- Small-allocation OOM still traps (the same known gap as TS and Python).
- The component is about 125 MB.
- Toolchain pinning is needed (shared with the existing sandboxes).
