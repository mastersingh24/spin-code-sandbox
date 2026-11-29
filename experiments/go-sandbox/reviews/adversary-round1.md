# Go sandbox feasibility: adversary, round 1

All scratch work is under `/tmp/go-sandbox-eval/adversary/`. No tracked repo files were modified.
Side effects outside scratch: `rustup target add wasm32-wasip2`, so that guard and guard-io could be built
with `CARGO_TARGET_DIR` set to scratch. One early TinyGo run also wrote to `~/.cache/tinygo` before I
redirected `XDG_CACHE_HOME`.

Tools used: Go 1.26.3 (local), Go 1.27.4 (downloaded; **Go 1.27 is the current stable release, not 1.26**),
TinyGo 0.44.0, wasm-tools 1.263, wac 0.12, wasmtime 38 (built from crates.io), Spin 4.3.0,
componentize-go v0.5.4, yaegi v0.16.3 (released 2026-11-05), jco.

## Strategies considered

| Strategy | Status | Evidence |
|---|---|---|
| yaegi + TinyGo (wasip2) | **DEAD** | Builds only after removing about 40 symbol files (7.9 MB component, imports OK), but **cannot run hello world**: `unimplemented: (reflect.Type).NumIn()`, `reflect.SliceOf()`, `(reflect.Type).MethodByName()` (`work/yaegi-tinygo`, TinyGo-native run) |
| yaegi + mainline Go 1.26 + wit-bindgen-go | **DEAD** | Generated code fails to compile: `go:wasmexport: unsupported result type *Outcome`, `unsupported parameter type *[2]string`, `go:wasmimport: unsupported parameter type *cm.Result[...]` (`work/gocomp`) |
| yaegi + Go 1.26 + hand-written ABI + stock preview1 reactor adapter | **DEAD** | Valid component (40 MB), composes with wac. Default mode: the adapter calls Go's `cabi_realloc` from inside a runtime WASI call, so it traps at init (`runtime.badsystemstack`). `--realloc-via-memory-grow` mode: hello works, but Go's `sbrk` (runtime/mem_wasm.go) ignores memory grown by the adapter, so **the Go heap and the adapter state overlap**. fib(27) crashes with `panic on system stack` in `runtime.wbBufFlush1` with a garbage bounds value (`work/gomanual`) |
| **yaegi + Go 1.27.4 + componentize-go v0.5.4** | **SURVIVES** | Works end to end in Spin 4.3, composed with the **unmodified** guard and guard-io via the existing `compose.wac` (`work/cgo`, `work/spinapp`) |
| Per-request compile on the host | DEAD (by design) | Spin cannot load a new component per request, and it puts a compiler fed untrusted input on the host |
| Per-request compile inside the sandbox (cmd/compile+link built for wasip1, then the output run in an embedded wasm interpreter such as wasmi) | SURVIVES ON PAPER, very costly | guard-io provides no preopens, so the compiler needs a virtual FS (a fork or a new component). The toolchain plus wasip1 stdlib archives would likely exceed 100 MB. Native compile+link of a JSON program with a warm cache takes 0.2 s, so expect at least 1 s per request in wasm. SUSPECTED; not spiked |
| GopherJS compiler running inside ts-sandbox | Likely dead | Latest GopherJS supports Go 1.21.13 only, and compiling in interpreted StarlingMonkey would be slow. SUSPECTED |

## What works (surviving path), DEMONSTRATED in Spin 4.3

- **Component fit.** The guest is 41.9 MB and the composed component 43.2 MB. It exports `sandbox:guard/executor`, imports only wasi cli/io/clocks/filesystem/random, and composes with guard and guard-io unchanged. **The repo's `tests/check-imports.mjs` logic, pointed at it, passes**: `ok: imports match the allowlists` (21 composed imports, 12 direct guest-to-host imports, all allowlisted). The guest never imports `sandbox:guard/context`.
- **KV.** With `kvEnabled:false`, open returns AccessDenied (tag 2). With it enabled, sandbox `a` writes and reads back its own value, and sandbox `b` reads `""` for the same key. Isolation holds because guard-io enforces it, not the guest.
- **Errors.** A syntax error returns 400 `compile_error`. A nil-map panic returns 200 with `error` set. `os.Exit` is intercepted by yaegi. A deadlock returns 200 `timeout: program blocked`, but only because my guest runs a 3 s watchdog.
- **Handler mode.** `func Handle(w http.ResponseWriter, r *http.Request)` via httptest returns 201, the custom header, and the body.
- **No filesystem or network escape.** `os.ReadFile("/etc/passwd")` fails with `Bad file number`. `net/http.Get` reaches only Go wasip1's in-process fake network and fails, so it cannot bypass egress control.
- **Latency.** Hello takes about 45–50 ms per request (fresh instance) in Spin. Go runtime init plus yaegi setup is about 12 ms. Precompiled `.cwasm` is 123 MB; RSS is 61 MB.

## Blockers and risks, ranked

1. **Invariant 4 broken by ordinary Go code. DEMONSTRATED. MITIGABLE only with a yaegi fork, with residual risk.**
   - A panic inside a user goroutine (`go func(){ panic(...) }()`) returns **HTTP 500 with an empty body and no content type**. The trap kills the whole composed instance, so guard cannot produce JSON.
   - Recursion of 10,000 frames returns **HTTP 500 with an empty body** (`wasm trap: call stack exhausted`). 5,000 frames is fine. yaegi has no depth limit.
   - yaegi itself panics outside user-code recovery: `fixStdlib` indexes `os.Args[0]`, and Spin passes no args, so every request trapped until I patched it.
   - Without my watchdog, Go's `fatal error: all goroutines are asleep` also traps.
   - Go runtime fatals (concurrent map writes, OOM) are never recoverable.
   - By contrast, JS and Python surface recursion and async errors as catchable exceptions.
   - Fixes: recover in yaegi's goroutine trampoline, a per-goroutine call-depth cap, a top-level recover, and a deadlock watchdog. Runtime `fatal error`s still trap. The structural alternative, putting the guest behind service chaining so the front can turn a trap into JSON, changes the architecture.
2. **Language and stdlib fidelity. DEMONSTRATED. Mostly NOT mitigable.**
   - `slices` and `maps` are unusable, even `slices.Sort` and `slices.Max` (natively too).
   - Generic functions with a `cmp.Ordered` constraint fail with `undefined type for T`.
   - `Map[T,U]` inference fails.
   - Range-over-func makes the interpreter panic (`nil type`).
   - `errors.As` with a custom error type panics.
   - **`fmt.Println` of a slice of a type with `String()` silently prints the raw struct** (wrong output, no error).
   - The stdlib symbol tables stop at go1.22 (`strings.Lines` and `slices.Sorted` are missing), although yaegi was released this month.
   - On a 12-program "typical Go" corpus, 3 programs failed or printed wrong output, on top of every slices, maps or iter use.
   - Regenerating symbols with `yaegi extract` fixes the missing APIs, but not generics, iterators or method sets. For CodeAct, models write modern Go, so expect frequent failures.
3. **Toolchain maturity. DEMONSTRATED. MITIGABLE by pinning.**
   - The only working path needs Go **1.27.1+** plus componentize-go. componentize-go is about 6 weeks old (v0.5.x, 23 stars), builds with `-ldflags=-checklinkname=0` (linknames into runtime internals), and embeds a custom adapter (`adapter_monotonic_clock_set_paused`; swapping in the stock adapter fails).
   - The composed component imports wasi `@0.2.12` straight from the host. Spin 4.3 and wasmtime 38 resolve it; older Spin, SpinKube or cloud hosts may not (SUSPECTED).
4. **yaegi is not a security boundary. DEMONSTRATED. Not a blocker given this architecture.**
   - With only `stdlib.Symbols` and no `unsafe` import, `reflect.Value.UnsafePointer` plus `reflect.NewAt` gives arbitrary read and write of guest linear memory (verified in Spin).
   - This is harmless only because guard-io holds all scoping in a separate component's memory, and the guest's direct host imports are the harmless allowlist.
   - Rule: never put policy in the guest. Any capability the guest component imports is reachable by user code.
5. **CPU speed. DEMONSTRATED.**
   - fib(27) takes 2.4 s in the sandbox, against 0.40 s for native yaegi, 0.05 s for native CPython and 0.1 s for jitless node.
   - Compute-heavy code will be roughly 10x or more slower than the Python sandbox (ratio against Python-in-wasm not measured).
6. **Egress. SUSPECTED moderate work. MITIGABLE.** The guest needs an `http.RoundTripper` over `wasi:http` imported from guard-io, set as `http.DefaultTransport`. go.bytecodealliance.org/wasi's `wasihttp/roundtripper_p2.go` is a template, but its world adds exports and imports, so the bindings must be generated for our world. User code reassigning `DefaultTransport` only reaches the fake network, so it is not a bypass.
7. **No preemption or floating goroutines. DEMONSTRATED. Same as the existing known gaps.** A busy loop hangs, and the watchdog cannot fire because wasm Go has no preemption. Un-awaited goroutines are dropped, which matches the JS "no floating work" rule. A panicking goroutine is worse; see item 1.

## Provisional verdict: FEASIBLE WITH CAVEATS

- **Security invariants 1–3 hold** and are demonstrated (KV default-off and isolation, egress unbypassable, check-imports clean), because the guard design bounds a fully compromised guest.
- **Invariant 4 does not hold out of the box.** It needs a maintained yaegi fork and still has residual traps from Go runtime fatals.
- **The real risk is whether it is worth building**: yaegi's Go is a lossy subset, frozen at the go1.22 API, with silent-wrong-output cases. It depends on a weeks-old toolchain.
- If fidelity matters more than latency, the in-sandbox real-compiler design is the only full-fidelity option, at a much higher cost.
