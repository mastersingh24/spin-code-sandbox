# Go sandbox feasibility: architect, round 1

**Verdict: FEASIBLE WITH CAVEATS.**

**Recommended approach:** embed **yaegi v2** (traefik/yaegi, v2.0.1, released 2026-11-27) in a guest built with **mainline Go 1.27 + componentize-go 0.5.4** (wasip1 core module + preview1 adapter -> component), exporting `sandbox:guard/executor@0.1.0`. It composes with the **unmodified** `guard` + `guard-io` using the same `wac` shape as `compose.wac`.

I built this end to end and ran it under Spin 4.3. Script mode, handler mode, stdout/stderr capture, scoped KV, egress through guard-io, and structured errors all work. The repo's own `check-imports` logic passes unchanged. With a Wizer snapshot a request takes about 150 ms.

**Runner-up:** compile user Go per request to wasip1 and run the result in a wasm interpreter embedded in the guest (wazero or wasmi). This one is only partly spiked: `cmd/compile` and `cmd/link` do build for wasip1. It gives full Go fidelity, but it is heavy and slow and needs an in-memory filesystem. I'd keep it as a fallback, not a plan. TinyGo works as a component toolchain but **cannot host an interpreter** (details below).

All scratch work is in `/tmp/go-sandbox-eval/architect/`. No tracked repo files were changed (`git status` is clean).

---

## 1. Platform facts (checked, not assumed)

| Fact | Evidence |
|---|---|
| Go 1.26.3 and Go 1.27.4 (current) both offer only `js/wasm` and `wasip1/wasm`. Mainline Go has no wasip2 target. | `go tool dist list` on both |
| Current releases are go1.27.4 and go1.26.11. The installed 1.26.3 is eight patch releases behind. | go.dev/dl JSON |
| componentize-go 0.5.4 builds components from **mainline** Go 1.27.1+ (wasip1 + `go:wasmexport` + the wasmtime preview1 reactor adapter). Its bindings use `runtime.Pinner`, which TinyGo lacks, so they are mainline-only. | built; the TinyGo build failed on `runtime.Pinner` |
| TinyGo 0.44.0 (Go 1.26.3, LLVM 22) targets wasip2 natively with `--wit-package/--wit-world`, using wit-bindgen-go/`cm` bindings. | built and ran (S3) |
| TinyGo `reflect.MakeFunc`, `StructOf`, and `FuncOf` are still `panic("unimplemented")`. | `tinygo/src/reflect/makefunc.go`, `internal/reflectlite/type.go` |
| yaegi v2 is a rewrite. It uses `go/parser` + `go/types` + `x/tools/go/ssa`, then compiles to a register bytecode VM. It supports Go 1.26 and 1.27 and has generics, iterators, and a "reflect twin" so that `json`/`fmt` see interpreted methods. It provides guard rails: `Budget`, `MaxMemory`, `MaxStack`, `MaxGoroutines`, `PanicOnFatal`, `GoPanic`, `Cancel`, restricted stdlib (`os.Exit` panics, `os/exec` mocked, `unsafe`/`syscall` refused). Its README says plainly that it is "not a sandbox". That is fine here: Wasm plus guard-io is the boundary, and yaegi provides correctness and resource limits. | module source, README, docs/SANDBOX.md |

## 2. Candidate approaches

### A. yaegi v2 inside a mainline-Go guest (recommended)
- **Component and imports:** the guest imports only `wasi:cli/*`, `wasi:clocks/*`, `wasi:io/*`, `wasi:filesystem/*`, `wasi:random/random`, `wasi:http/{types,outgoing-handler}@0.2.8`, and `fermyon:spin/key-value@2.0.0`. It exports only `sandbox:guard/executor`. There is no `wasi:sockets` import and no `sandbox:guard/context` import. The repo's `tests/check-imports.mjs` logic (copied, with paths changed) prints `ok`.
- **Invariant 1 (KV isolation):** KV goes through guard-io's scoped `fermyon:spin/key-value`. It is denied without `kvEnabled` (error tag 2, access-denied) and works with it. The namespacing is guard-io's existing code, so nothing new is needed.
- **Invariant 2 (egress):** user `http.Get` / `DefaultClient` uses an `http.RoundTripper` over `wasi:http/outgoing-handler` (vendored client half of `go.bytecodealliance.org/wasi/wasihttp`). I set it as the host's `http.DefaultTransport`, and yaegi gives each machine that transport.
  - Default-deny holds.
  - An allow-listed public host works (example.com returned 200).
  - Loopback and 169.254.169.254 are refused even when allow-listed.
  - `"*"` is rejected by guard with 400.
  - A hand-built `&http.Transport{}` cannot bypass the policy: it only reaches Go's **in-process fake network** on wasip1, because there is no socket import.
- **Invariant 3 (no cross-request leak):** there is a fresh instance per request, as today, and the guest never imports `context`. The yaegi `Session` is created per request.
- **Invariant 4 (structured errors):** every case below returns JSON:
  - type error -> 400 `compile_error` with gc's message;
  - runtime panic -> `error`;
  - `os.Exit` -> error;
  - goroutine panic -> contained;
  - infinite recursion -> "stack overflow";
  - infinite loop -> "execution budget exhausted" after about 1.4 s;
  - memory bomb -> "memory quota exceeded";
  - handler panic -> 500 `handler_error`, after a fix described in §4.

  **Deadlock trapped the whole instance** (Go `checkdead` aborts, Spin returns an empty 500) until I changed the guest to run Eval on a goroutine while the export goroutine waits on a timer, with `Cancel` and a context deadline. After that it returns a structured "call canceled" error at the 10 s wall limit.

  Bonus: yaegi's `Budget` closes, for interpreted code, the CPU-time gap that AGENTS.md lists as a known gap.
- **Feature parity:**

  | Feature | Status |
  |---|---|
  | stdout/stderr | Yes, through guard-io capture (pass `os.Stdout`/`os.Stderr`, which are `*os.File`, so no pipes; wasip1 has no `os.Pipe`) |
  | Handler mode | Yes (`func Handle(http.ResponseWriter, *http.Request)`; body streamed via the `body-stream` resource) |
  | Fetch | Yes (`net/http`) |
  | KV | Native call works, but **user code cannot import a KV package yet**. `vm.Session` only imports stdlib (gap, §5) |
  | Structured errors | Yes |
- **Stdlib coverage:** the full gc stdlib runs natively. AOT copies cover json, xml, fmt, text/template, html/template, slog, and others, so reflection over interpreted types works. Verified generics, range-over-int, goroutines, channels, sync, `json.Marshal` calling an interpreted `MarshalJSON`, and `net/http/httptest`. Third-party modules are possible only if vendored into the guest (natsyms/AOT) or interpreted from source.
- **Size:** guest 90.6 MB stripped (16.4 MB gzip). Composed 92 MB. With the Wizer snapshot, guest 124 MB and composed 125.6 MB. Cranelift AOT compile of a module this size is about 7 s wall / 2 CPU-minutes, paid once and then cached by Spin.
- **Latency per request (Spin, warm compile cache, fresh instance):**

  | Build | Request time | Breakdown |
  |---|---|---|
  | No snapshot | 530–590 ms | about 40 ms instance + Go init; about 490 ms `vm.NewSession`, of which 380–450 ms is `stdtypes.Load` decoding export data for all 380 std packages; about 3 ms to evaluate the user code |
  | Wizer snapshot after `stdtypes.Load` | **about 150 ms** | 117 ms is still `NewSession` building SSA packages for all of std |

  Snapshotting the whole pristine Session, or lazy per-package loading, should get this under 50 ms. Not yet tried.
- **Maturity:** this is the main risk. yaegi v2 is labelled "experimental, API not stable" and is days old. componentize-go is 0.x (23 stars). I needed a **local yaegi fork** to add `wasip1/wasm` to its embedded stdtypes platforms (one line plus running `cmd/stdexport`). Upstream yaegi has no wasm data. The snapshot pipeline needed hand-made tooling (§3, S7).

### B. TinyGo wasip2 guest + interpreter (rejected)
TinyGo builds a clean wasip2 component for the executor world. It is 907 KB, imports `@0.2.0`, composes, and runs under Spin. However:
- yaegi v2 fails to build under TinyGo. TinyGo's reduced `net/http` lacks cgi, fcgi, and cookiejar, which both `stdsyms` and `vm` import.
- More fundamentally, yaegi uses `reflect.MakeFunc` 44 times and `FuncOf`/`StructOf`/`ArrayOf`/`MapOf` 39 times. All of these panic in TinyGo.
- yaegi v0 has the same dependency.

TinyGo is fine for a precompiled guest but not for interpreting user source.

### C. Per-request compile to wasm (runner-up, not built)
- `cmd/compile` (53 MB) and `cmd/link` (12 MB) build for wasip1.
- Spin cannot instantiate a new component per request, so the compiled user module would have to run in a wasm interpreter inside the guest (wazero in Go, or wasmi), with a WASI-p1 shim forwarding to guard-io's imports.
- The compiler needs files (source, importcfg, about 70 MB of std archives), but guard-io stubs the filesystem, so an in-memory FS shim inside the guest would be required.
- Expect seconds of compile time per request and a guest well over 150 MB.
- The alternative, compiling in a separate native service, adds a new trust boundary: `go build` on untrusted source needs its own sandbox, as the Go Playground uses gVisor. It also breaks the Spin-only deployment model.

### D. Precompiled-module model
Users submit code ahead of time and it is deployed as a component. This doesn't fit CodeAct (per-request agent code), so it is out of scope as "the Go sandbox". It could be offered separately.

### E. Go -> JS (GopherJS) inside the existing ts-sandbox
GopherJS's compiler runs in JS and has a playground. But it lags Go releases, and I did not spike it. I mention it only for completeness.

## 3. Spikes run

| # | Spike | Result |
|---|---|---|
| S1 | yaegi v2 CLI built for wasip1 (Go 1.26.3) | Builds (97 MB). At run time: "no standard library types for wasip1/wasm" |
| S2 | Forked yaegi, added `wasip1/wasm` to `gorelease.Platforms`, ran `cmd/stdexport` (1.26 and 1.27) | `yaegi -e 'strings.ToUpper("yaegi")'` prints `YAEGI` under wasmtime. `RunMain`'s restricted mode fails on wasip1 (`os.Pipe` unimplemented). The Session API with `*os.File` stdio avoids this |
| S3 | Minimal executor guest via componentize-go (Go 1.27.4) | 2.6 MB. Composed with Rust 1.95 guards, ran in Spin: main, handler (201 plus streamed body), `main(error)`, and `compile-error` (400) all correct. About 5 ms per request |
| S4 | Composition version skew | Guards built with **Rust 1.100** import WASI `@0.2.12` for io/error and io/poll, and composition then fails with a resource identity mismatch, even after I byte-patched the adapter to `@0.2.10`. Guards built with **Rust 1.95 (the CI pin)** import `@0.2.10` and compose fine with the stock `@0.2.12` adapter. Wasmtime adapters jump from `@0.2.6` (v36–v44) to `@0.2.12` (v46+), and componentize-go needs v46+ (`adapter_monotonic_clock_set_paused`). |
| S5 | TinyGo wasip2 guest (wit-bindgen-go `cm` bindings, `include wasi:cli/imports@0.2.0`) | 907 KB. Composes and runs in Spin |
| S6 | yaegi under TinyGo | Fails (missing `net/http/{cgi,fcgi,cookiejar}`). The static audit shows it needs MakeFunc, FuncOf, and StructOf, all unimplemented in TinyGo |
| S7 | yaegi guest end to end in Spin (`spinapp-y*`, `progs/*.go`) | All results in §2A. The adapted `check-imports` passes for all four Go builds |
| S8 | Wizer pre-init (`wasmtime wizer`) of the yaegi guest | Works after four fixes:<br>(a) a temporary same-length rename of the `adapter_monotonic_clock_set_paused` import, plus generated stub modules for the component imports;<br>(b) snapshot via a no-op `wizer_init` and `-r _initialize=wizer_resume`, because wasmtime auto-runs `_initialize` and running it twice is fatal ("randinit twice");<br>(c) merge data segments, because wizer emits 110,000 and the limit is 100,000. The Go linker already emits exactly 100,000; I dropped the dead passive copies;<br>(d) the resume hook clears componentize-go's `useGCAllocations` (via linkname) while the adapter initializes. Otherwise the adapter's first call re-enters itself through `cabi_realloc` and traps.<br>Result: about 150 ms per request, with the full test set passing (timers, budget, context deadline, egress, KV, handler) |
| S9 | `cmd/compile` and `cmd/link` for wasip1 | Both build (53 MB / 12 MB). Not run |

## 4. Changes I had to make to the guest (all inside the guest; none in guard or guard-io)
- Pass `opts.Stdout/Stderr = os.Stdout/os.Stderr` (the `*os.File` values) so yaegi does not create a pipe.
- Run Eval on a goroutine and wait on a timer, and set `Cancel` with a context deadline. This prevents the Go runtime's deadlock abort.
- Set `GoPanic` to a recorder. Panics from interpreted handlers called through a converted func otherwise go to the `GoPanic` sink and the handler "succeeds" (h3 and h4 returned 200 before the fix).
- `http.DefaultTransport = wasi:http RoundTripper` in `init`.

## 5. Gaps and what adding a language touches
- **KV for user code.** `vm.Session.Import` accepts only stdlib. Exposing a `spin/kv`-style package needs either an upstream yaegi feature or a small fork patch: embed export data for extra packages plus `RegisterNativePackage`, or load from an in-memory overlay instead of `os.OpenRoot`. KV works natively; only the import mechanism for user code is missing.
- **Repo touch points:**
  - `spin.toml` (component and route `/go/...`)
  - `crates/guard/compose-go.wac`
  - a `go-sandbox/` dir with `build-composed.sh` (Go 1.27 + componentize-go + wizer step)
  - `tests/check-imports.mjs` SANDBOXES
  - `tests/smoke.hurl` Go gates (KV isolation, egress)
  - `tests/examples/*.go`, and `tests/lib.sh detect_lang` (content-based; add `package main`)
  - `sdk/src/core/types.ts` (`Language`), `core/index.ts` (`langToRoute` assumes two languages), `interpreter/index.ts`, `tools.ts` (tool descriptions)
  - `templates/sandbox-go`
  - README / AGENTS.md
  - CI (Go 1.27 + componentize-go + wasmtime-for-wizer).
- Minor issues: restricted-import refusals (`unsafe`, `syscall`) come back as runtime errors rather than `compile_error`, and `os.Args` exposes the build-time argv after a snapshot.

## 6. Open risks (least certain first)
1. **The Wizer pipeline is fragile and novel.** It uses a byte-level import rename, a data-segment rewrite, and a linkname into componentize-go's runtime internals. The snapshot also freezes Go's monotonic-clock baseline. Timers worked in tests on one host, but behaviour after moving a snapshot to another machine is unverified. Without the snapshot, latency is about 550 ms per request.
2. **yaegi v2 maturity.** It is experimental and days old, and a wasip1 platform fork is required until upstream adds the data. It is a single-vendor dependency (Traefik). Also, AOT copies refuse to run when the Go patch release doesn't match; `StaleAOTFallback` is on, and I did not check whether the AOT copies were active or fell back with 1.27.4.
3. **Resource limits are approximate.** `MaxMemory` counts only large VM allocations. Native allocations (for example `strings.Repeat` with a huge count, or `io.ReadAll`) can still exhaust memory and trap, which is the same known gap as for TS and Python. `Budget` does not bound native calls. The deadlock fix depends on the timer-guard pattern holding for every way a program can block.
4. **Toolchain coupling.** Composition depends on the Rust version used for guard-io (S4) and on adapter versions. This already applies to TS and Python, but a third guest raises the pressure to pin.
5. **Size and density.** A 92 to 125 MB component and roughly 75 MB+ of initial linear memory per instance is much heavier than the 2.6 MB minimal Go guest. I did not measure concurrency under load, or compare with TS/Py latency and size.

## 7. Side effects outside scratch
- Two early commands used the default GOPATH and added yaegi and `go.bytecodealliance.org/pkg` to `~/go/pkg/mod`.
- TinyGo populated `~/.cache/tinygo`.
- All of these are cache-only.
- Nothing in the repo was modified.
