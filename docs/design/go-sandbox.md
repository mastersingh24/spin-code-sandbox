# Design: Go sandbox (`go-sandbox`)

Status: proposed, revised after the adversary's design review and after the pre-built-session spike (Q1) and its review (§15). This design comes from a two-agent feasibility review: an architect and an adversary. Both reached the verdict *feasible with caveats*. Every number here comes from a spike run during that review, and §11 lists the sources. Nothing in this document is built in the repo yet.

## 1. Summary

Add a third sandbox that runs untrusted **Go** source over HTTP, next to `ts-sandbox` and `py-sandbox`.

Go is compiled, so the guest embeds an interpreter: **yaegi v2**, the rewrite that uses `go/parser`, `go/types` and `x/tools/go/ssa` plus a bytecode VM. The guest is built with **mainline Go 1.27 and componentize-go**. It composes with the **unchanged** `guard` and `guard-io` components through a new `compose-go.wac`, which has the same shape as `compose.wac`.

The security invariants still rest on `guard` and `guard-io`. This design never puts security policy in guest memory.

Main costs:
- a pinned fork of yaegi v2 with six small patches;
- a pre-initialization (Wizer) step, built with a small Rust tool, that snapshots a fully built interpreter session. It brings a hello request from about 630 ms to about 10 ms, on par with TS (7 ms) and Python (12 ms) (§10);
- a component of about 132 MB using about 14–22 MB RSS per in-flight request (TS and Python: 9–14 MB);
- JSON-heavy code that runs 2–7x slower than in TS and Python (§10);
- known gaps that only the host can close: CPU time and some memory-exhaustion and deep-data cases.

## 2. Goals and non-goals

**Goals:**
- `POST /go/...` with the same envelope, response shapes and security invariants as `/ts` and `/py`.
- Script mode and handler mode.
- Modern Go: generics, iterators, `slices`/`maps`, range-over-func, and the go1.27 standard library.
- Outbound HTTP through `net/http`, filtered by guard-io.
- Scoped KV through a small `spin/kv` package.
- Structured JSON for the error cases listed in §5.7, with the residual traps listed honestly in §6.3.
- Pinned, reproducible builds, wired into `spin build`, `check-imports`, `smoke.hurl`, the SDK, templates and CI.

**Non-goals:**
- **Full Go fidelity.** Third-party modules are out (stdlib plus `spin/kv` only). So are `unsafe`, `syscall`, cgo, assembly, `os/exec` and file system access.
- **Native-speed CPU work.** Interpreted Go is about 100x slower than native Go.
- **An in-component CPU or memory limit for hostile code.** This is the same known gap as for TS and Python (§6).
- **Per-request compilation of Go to Wasm.** That is the fallback in §12.

## 3. User-facing contract

### 3.1 Envelope

The envelope is unchanged (README §API). `POST /go/run` takes `code`, `sandboxId`, `allowedHosts`, `kvEnabled` and `input`. guard validates it exactly as for the other languages: the 256-byte `sandboxId` limit, allow-list syntax, `"*"` is rejected, and an oversized body gets 413 (`MAX_CODE` is 5 MiB).

### 3.2 Script mode

`code` is a complete Go file with `package main`, imports and declarations, and it defines `func main()`. `main` runs, and the response is guard's usual shape:

```json
{ "stdout": "42\n", "stderr": "", "error": null }
```

`print` and `println` write to stderr, as with gc.

### 3.3 Handler mode

If the file defines `func Handle(w http.ResponseWriter, r *http.Request)`, the sandbox builds an `*http.Request` from `input` and calls `Handle` with an `httptest.ResponseRecorder`. guard then returns the recorded status, headers and body directly, as it does for TS `fetch` and Python `handle_request`. If a file defines both `Handle` and `main`, `Handle` wins. Handler output is buffered, not streamed (§13 Q4).

### 3.4 What user code can use

- **Language:** the Go 1.27 language as type checked by `go/types`. Error messages are gc's. One known leniency: **unused imports are accepted.** In eval mode, imports from earlier inputs are re-added to later ones, so the Session's soft-error filter (fork patch P2) silences every "imported and not used" error.
- **Imports:** the standard library and `spin/kv`.
  - Refused at load (400): `unsafe`, `syscall`, `reflect.NewAt`, `(reflect.Value).UnsafePointer`, any expression of type `unsafe.Pointer`, and `reflect.SliceAt`.
  - `os/exec` loads but every `Run` returns an error (mocked).
- **Behaviour differences from `go run`:**
  - `os.Exit(n)` and `log.Fatal` end the run as in gc: deferred calls do not run, nothing can `recover` the exit, `os.Exit(0)` is success, and a non-zero code sets `error`.
  - The file system is empty and read-only: opening a missing path fails with `ENOENT` (`errors.Is(err, fs.ErrNotExist)` is true) and creating or writing fails with `EROFS`. No path ever reaches the host (§5.9).
  - The environment is empty, and `os.Args` is `["main"]`.
  - `runtime.GOOS`/`GOARCH` are `wasip1`/`wasm`.
- **Outbound HTTP:** `http.Get`, `http.DefaultClient` and `&http.Client{}` all go through guard-io's egress policy, including every redirect hop. A hand-built `&http.Transport{}` cannot reach the network: it only reaches Go's in-process fake network on wasip1.
- **Local servers:** requests to `localhost`, `127.0.0.0/8` and `::1` go to the in-process network, so a program can test against its own `httptest.NewServer`. They never leave the instance (§5.5).
- **KV:** `import "spin/kv"`, with `kv.Get(key) (string, error)`, `Set(key, value string) error`, `Delete(key) error`, `Exists(key) (bool, error)` and `Keys() ([]string, error)`. Each returns `kv: access denied (kvEnabled is false)` unless the request set `kvEnabled: true`.
  - Each write costs about 7 ms, because it is a transaction in Spin's SQLite-backed store. Store one JSON value rather than thousands of keys.
- **Limits user code may hit:**

  | Limit | Error |
  |---|---|
  | **Source nesting:** bracket depth over 256, or an expression or type chain over 512 elements | 400 `compile_error` |
  | **More than 2000 package-level declarations** (each spec in a grouped `var (...)`/`const (...)` counts) | 400 `compile_error` |
  | **JSON nesting** over 512 levels (`encoding/json` v1 and v2) | `exceeded max depth` |
  | Execution budget, a rate of VM steps (§6) | "execution budget exhausted" |
  | **256 MiB quota on large VM allocations** | "memory quota exceeded" |
  | 1000 goroutines | |
  | Recursion depth | "stack overflow" |
  | **100 nested runs through native callbacks** (`String()` called by `fmt`, `MarshalJSON` called by `json`, `sort.Slice` comparators, iterators) | "stack overflow" |
  | 10 s wall-clock limit while the program is *blocked* | "call canceled" |

### 3.5 Floating goroutines

This is the Go version of the JS "no floating promises" rule. Add it to AGENTS.md and to the SDK tool description:

> The Go sandbox returns when `main` (or `Handle`) returns, or the program calls `os.Exit`. Goroutines still running at that point are stopped and discarded without any output or error. Wait for every goroutine you start (`sync.WaitGroup`, channels) before returning.

The guest enforces this. On the goroutine that ends the run it freezes the outcome, ignores panics recorded afterwards, closes stdout and stderr, refuses further KV and HTTP calls, and calls yaegi's `Machine.Close()`. Cancelling the run context alone is not enough: yaegi applies the cancellation from a background goroutine, which a busy goroutine can outrun.

A panic in any goroutine fails the run:
- in script mode, `error` is set to `panic in goroutine: ...`;
- in handler mode, the response is a 500 `handler_error`.

## 4. Architecture

```
            guard (front)                 guard-io                     host (Spin)
HTTP --> envelope, size limits  --->  KV scoping, egress filter,  ---> key-value, outbound HTTP,
         set-request-context          stdio capture, stubs              stdio
              |  executor.run                ^
              v                              | wasi:http, fermyon:spin/key-value,
         go guest (this design) -------------+ wasi:cli/std*, wasi:filesystem (stub)
         yaegi v2 VM + glue
         direct to host (allowlisted): wasi:cli/environment|exit|terminal-*, clocks, random
```

### 4.1 WIT world (`wit/go-sandbox/world.wit`)

```wit
package go-sandbox:sandbox;

world go-executor {
    import wasi:http/outgoing-handler@0.2.8;   // -> guard-io (semver-wired to @0.2.10)
    import fermyon:spin/key-value@2.0.0;      // -> guard-io (scoped)
    export sandbox:guard/executor@0.1.0;
}
```

- The preview1 adapter adds the `wasi:cli/*`, `wasi:io/*`, `wasi:clocks/*`, `wasi:filesystem/*` and `wasi:random/random` imports. The adapter is embedded in componentize-go and imports these at `@0.2.12`.
- The `wasi-*-0.2.8` deps come from `go.bytecodealliance.org/wasi@v0.1.2`. `sandbox-guard` and the Spin KV deps come from `wit/`.
- The guest never imports `sandbox:guard/context`.

### 4.2 `crates/guard/compose-go.wac`

It has the same shape as `compose.wac`: `io` with `...`, the guest wired with `...io, ...`, and `front` taking `context` from `io` and `executor` from the guest. This was tested: it composes, and the composed component's imports pass the existing `COMPOSED` allowlist unchanged (21 imports).

## 5. Guest design (`go-sandbox/`)

### 5.1 Layout

```
go-sandbox/
  build-composed.sh        # cargo guards -> go build -> go-preinit -> componentize -> wac
  go.mod / go.sum          # pins yaegi fork, go.bytecodealliance.org/{pkg,wasi}
  wit/ (generated deps)    # see 4.1
  executor/                # Run, BodyStream, request/response, errors, nesting scan (about 380 lines)
  kv/                      # spin/kv native table + declarations (about 130 lines)
  wasihttpc/               # client half of go.bytecodealliance.org/wasi wasihttp (vendored, 3 files)
  preinit/                 # wizer_init / wizer_resume hooks, runtime reseed, memory limits
  yaegi-patches/*.patch    # the exact fork patches, reviewed in this repo
  tests/                   # go test (host build) for glue logic, nesting scan, layout checks
tools/go-preinit/          # Rust pre-init tool, its own Cargo workspace (7.3)
```

### 5.2 Session: built at pre-init, consumed once per request

**At pre-init** (`wizer_init`, §7.3), the guest builds one complete **template session**, `newSession()`:
- Build the options with `host.Options()`, which gives AOT mode, the restricted stdlib, `PanicOnFatal`, `MaxGoroutines` and the budget. Then set:
  - `StaleAOTFallback = false` (§7.5);
  - `MaxMemory = maxMemory` (256 MiB, §6.1);
  - `Stdout`/`Stderr` to `os.Stdout`/`os.Stderr`. These must be the `*os.File` values, because any other writer makes yaegi create an `os.Pipe`, which wasip1 does not have. File descriptors 1 and 2 are bound to guard-io's capture by the adapter in each new instance, so nothing request-specific is captured in the snapshot.
  - `Cancel = true`;
  - `GoPanic` to a recorder;
  - `Modes["spin/kv"] = ModeNative`.
- Create a `vm.NewSession(opts)`, which builds SSA for the std packages, and set `s.Machine().MaxNest = 100` (fork patch P4).
- Keep it in `templateSession`, then run `runtime.GC()` so the snapshot holds live data only.
- A `newSession` error panics, which fails the build (for example stale AOT copies).

**Per request**, `Run(code, input)` does the following, in order.

1. **Source pre-scan** (`checkNesting`). An iterative `go/scanner` pass that rejects source with a 400 `compile_error` before anything recursive or quadratic touches it:
   - syntax trees that could exhaust the wasm stack (§5.8);
   - more than 2000 package-level declarations. yaegi's load time is quadratic in their number (20,000 `var`s took 13 s, 60,000 took 119 s), and its 30 s `LoadTimeout` does not stop it. **Tested:** 1990 `var`s load in 0.23 s and 1990 funcs in 0.52 s; every larger probe is rejected in about 30 ms; none of 168 corpus and probe files is affected.
2. Parse with `go/parser` to find `main` and `Handle`. A syntax error becomes `compile-error`.
3. **Take the template session and clear it** (`s, templateSession = templateSession, nil`), so no session ever serves two runs. If there is none (the no-snapshot build, or an instance that was somehow reused), build a fresh one with `newSession()`. Per-run state is created here, never in the snapshot: the goroutine-panic record, the deadline, and the KV store (§5.6). Randomness was already reseeded on resume (§7.3).
4. Evaluate the file. Then, depending on what the file defines:
   - script mode: `s.Eval("main()")`;
   - handler mode: `s.Eval("Handle")` -> `Object.Interface()` -> `func(http.ResponseWriter, *http.Request)`.
5. Every evaluation runs through **`eval()`**. `eval()` runs `Session.Eval` on its own goroutine, with a context deadline, while the export goroutine waits on a timer.
   - Without that pending timer, a blocked program makes the Go runtime abort with "all goroutines are asleep". That abort traps the whole composed instance. This was demonstrated, and the timer guard fixes it.
6. Wrap `Run` in `defer recover()` (glue bugs become outcomes) and `defer closeRunStore()` (the KV store, §5.6).

**No debug hooks in the shipped guest.** The Q1 spike had `SPIKE_*` switches (timing output, a KV probe, GC and session toggles) triggered by `strings.Contains(code, "SPIKE_…")`. User code could flip them with a comment, so the adversary flagged them as MUST-FIX. The production guest has no such hooks. If profiling hooks are kept for development, they live behind the `gosandbox_spike` build tag (off by default, so the call sites compile away), and CI asserts the release binary contains no `SPIKE_` string (§9).

**Why `vm.Session` and not `vm.Load`?** `Load` reads a module from disk through `os.OpenRoot`, and the guest has no file system. `Session` evaluates source held in memory. `RunMain` needs `os.Pipe`.

### 5.3 Restricted stdlib

yaegi's restricted level stays on (`host.Options()`). `UseUnsafe` is never set. `Exec = ExecMock`. The environment is empty.

None of this is relied on for security (§8). It exists so that ordinary programs fail with clear errors instead of traps.

### 5.4 stdout and stderr

Output goes `*os.File` -> preview1 adapter `fd_write` -> `wasi:cli/stdout|stderr`, which guard-io captures, and guard reads it with `take-captured-output`. There is nothing Go-specific in guard. In handler mode, stdout and stderr are discarded, as for the other languages.

### 5.5 HTTP transport

`init()` sets `http.DefaultTransport` to `wasihttpc.DefaultTransport`. This is the client half of `go.bytecodealliance.org/wasi@v0.1.2` `wasihttp` (roundtripper, streams, header and method helpers), vendored because that package's server half adds an `incoming-handler` export.

yaegi gives each machine its own `DefaultTransport`. When the host's value is not an `*http.Transport`, it starts as the host's, so user `http.Get` and `DefaultClient` go through `wasi:http/outgoing-handler` and then through guard-io's egress filter.

The guest makes no policy decision here. Tested results:

| Case | Result |
|---|---|
| No `allowedHosts` | denied |
| Allow-listed `https://example.com` | 200 |
| Loopback and `169.254.169.254`, even when allow-listed | refused |

**Authority and redirects.** Upstream `wasihttp` takes the `wasi:http` authority from `req.Host`, which `net/http` leaves empty on redirects, so every redirect was denied. It also sent the decoded `URL.Path`. The vendored client now:
- always uses `req.URL.Host` as the authority, which is what guard-io checks and the host connects to;
- returns an error if `req.Host` is set and differs, so a request can't reach one host while presenting another;
- sends `URL.EscapedPath()` plus `RawQuery`;
- leaves redirect following to `http.Client`, so guard-io re-checks every hop.

**Tested:** a same-host relative redirect returns 200; a redirect to a host that isn't allow-listed is denied at that hop; a mismatched `Host` is an error.

**Loopback routing.** Requests whose URL host is `localhost`, in `127.0.0.0/8`, or `::1` go to Go's in-process wasip1 network, where `httptest.NewServer` listens. Everything else goes to `wasi:http`. Loopback literals the guest doesn't classify (octal, hex, IPv4-mapped IPv6 and so on) fall through to `wasi:http`, and guard-io refuses them.

**Tested (adversarial review):** with real listeners on the host's 127.0.0.1, every loopback spelling, custom `http.Transport`, `net.Dial`, proxy, `Host` mismatch and redirect-to-loopback produced **0 host connections**. A redirect from an allowed host to loopback reaches only the program's own in-process server, as in native Go.

**DNS names that resolve to private addresses** (e.g. `localtest.me`, `127.0.0.1.nip.io`) are not something guard-io can see, because it checks names, not resolved IPs. The deployment must refuse them; Spin can do this itself (§6.2).

### 5.6 KV surface (decision)

Two options were weighed.

| | A: `import "spin/kv"` (fork patch P3) | B: reserved URL through the transport (`http://kv.sandbox/<key>`) |
|---|---|---|
| Fork needed | yes, about 45 lines in `vm/eval.go` | no |
| Type checked | yes: misuse is a 400 with gc's message | no: string protocol, errors are HTTP statuses |
| Parity with TS/Py | close (`@spinframework/spin-kv`, `spin_sdk.key_value`) | weak |
| Security | policy stays in guard-io. Review: P3 only resolves paths that have both registered source and a native table. The guest's own packages (`wasihttpc`, bindings, `vm`) are refused as non-stdlib | policy stays in guard-io, but it still needs a test that `kv.sandbox` never reaches `outgoing-handler` |
| Status | **tested**: denied without kvEnabled; sandbox `a` reads back its own value; sandbox `b` reads `""` for the same key | not built |

**Decision: A.** We need a fork anyway (patches P1, P2, P4 and P6), so A adds little. Its API is typed and matches the other languages.

P3 is generic ("host packages for Session inputs"), and we will offer it upstream. If upstream refuses and the fork becomes a burden, B is the fallback. The native functions (§5.1 `kv/`) are reused unchanged in B.

Implementation notes from the review:
- **One store per run.** The first `kv.*` call opens `default`, and `closeRunStore` drops it when `Run` returns.
  - Measured: 2000 `Set` calls take 14.4 s with a cached store. The adversary measured 16.5 s with a store per call, on another host. So the cost is mostly the write itself (about 7 ms each, a SQLite transaction in Spin's KV), not the open.
  - Document batching (§3.4).
- **`Keys()` cost.** It maps to guard-io's `get-keys`, which scans the *whole shared store* across tenants and filters by prefix (the `TODO` in `crates/guard-io/src/kv.rs`, because Spin KV has no prefix scan). TS and Python expose the same call today, so the Go sandbox adds no new lever.
  - Keep `Keys()` for parity.
  - Document it as O(all keys in the store).
  - Track a guard-io fix: an index key per sandbox, or a store per tenant.

### 5.7 Error mapping to guard's kinds

| Cause | executor outcome | guard response |
|---|---|---|
| **Nesting pre-scan rejection**; syntax error (`go/parser`); type error (`*vm.LoadError`); construct the VM cannot run (`*vm.PreflightError`, `*vm.CompileError`); restricted-stdlib refusal at load (`... is restricted: ...`); malformed `input`; `Handle` with the wrong signature | `compile-error` | 400 `compile_error` |
| Runtime panic, `os.Exit`, `runtime.Goexit`, budget, memory quota, stack overflow (`MaxDepth`/`MaxStack`/`MaxNest`), wall-clock cancel; goroutine panic seen by `GoPanic` | `main(Some(msg))` | 200 with `error` |
| JSON deeper than 512 | ordinary Go error value returned to user code (`exceeded max depth`) | as the program handles it |
| `Handle` panics, including a goroutine panic during `Handle` | `handler-error` | 500 `handler_error` |
| Success | `main(None)` / `handler-response` | 200 / the handler's response |
| **Trap** (§6.3) | none: the instance dies | Spin returns an empty 500 |

Glue bugs found in review, all fixed and covered by smoke gates:
- a goroutine panic in script mode reported `error: null`;
- restricted-import refusals came back as runtime errors;
- the snapshot leaked the build-time `os.Args`;
- aliased imports were wrongly rejected (fork patch P2).

### 5.8 Panic, deadlock and recursion handling

- **Goroutine panics:** contained by yaegi and recorded through `GoPanic`. In script mode the error is set, and in handler mode it becomes a `handler-error`.
- **Deadlock:** the `eval()` timer guard (§5.2). The error is "call canceled (context done)" after the 10 s wall limit.
- **Direct interpreted recursion:** interpreted calls use an explicit frame stack. 10,000 and 50,000 frames succeed, and unbounded recursion gives a structured "stack overflow".
- **Recursion that uses the wasm call stack.** Every Go function call in a wasm build is a wasm call. The wasm stack, Spin's default, runs out long before the limits that were tuned for gc's 1 GB goroutine stacks. There are three sources:
  1. **Source nesting.** `go/parser`, `go/types`, `go/ssa` and yaegi's compiler recurse once per nesting level. go/parser's own limit is 100,000. Before the fix, 2000 nested parentheses trapped in 34 ms with an empty 500, and so did 20,000 nested `[]` types, blocks, `*` types, unary operators, `func()` types, else-if arms or binary operators. All of them trapped in under 200 ms.
     - **Fix:** the §5.2 step 1 pre-scan bounds the depth of *any* syntax tree the source can produce, with two measures:
       - bracket depth of 256 or less;
       - chain length of 512 or less. A chain is the number of operators, `.`, keywords and closed bracket groups in one expression segment, reset at `,`, `;`, `:` and assignments. `if` and `else` are not counted, because each else-if arm already contributes its closing brace.
     - It is iterative, so it cannot trap itself.
     - **Tested** in Spin:
       - all ten 20,000-deep shapes and parentheses at 1000, 2000 and 50,000 now return a **400 in about 30 ms**;
       - at-limit programs (255 parentheses, 510-element chains, a 250-arm else-if, 255 nested blocks) run normally;
       - 126 corpus and probe programs pass with no false positives.
     - **Accepted cost:** 1000 nested parentheses, which used to work, are refused.
  2. **Native callbacks into the VM** (`String()` via `fmt`, `MarshalJSON` via `json`, `sort.Slice`, iterators, `text/template` methods). Each callback starts a nested interpreter run on the wasm stack.
     - Before the fix these trapped at about 1000 levels.
     - **Fix: `MaxNest = 100`.** This was 200 in the previous revision; the review asked for 100.
     - **Tested:** `String()` at depth 1000 stops in 0.97 s, `MarshalJSON` at depth 1000 in 1.28 s, and recursive `sort.Slice` in 0.40 s, all with a structured "stack overflow". At 200 they took about 3–4 s.
     - The cost grows quadratically, because wasm has no assembly `getg`: yaegi walks `runtime.Stack` to find the goroutine. Depth 50 takes 0.36 s and depth 100 takes 0.78 s.
  3. **Native code recursing over user *data*.** Examples: `encoding/json` on deeply nested input (3000 levels trapped after 35 s, inside json's own 10,000 limit), and `encoding/xml`/`gob`, `fmt` of deeply nested values, `regexp` on deeply nested patterns, `text/template`.
     - **JSON is gated** by fork patch P6, which lowers `jsontext.maxNestingDepth` from 10,000 to 512 in yaegi's AOT copy of `encoding/json`. **Tested:** depth 500 decodes; depths 1000 and 3000 return `exceeded max depth` in about 0.16 s.
     - **The other native recursions are documented as residual traps (§6.3).** They need adversarial data, either user-built or fetched. Gating every recursive stdlib routine is not practical, and the host memory and deadline limits still apply.

### 5.9 File system: errors without host calls

The guest has no preopened directories, and guard-io's filesystem stub exposes none, as for TS and Python. Stock Go on wasip1 then passes `dirfd -1` to the host for any path and gets `EBADF` ("Bad file number"). That breaks `errors.Is(err, fs.ErrNotExist)`, which ordinary Go code relies on.

**Fix:** a `go build -overlay` of Go 1.27.4's `syscall/fs_wasip1.go`, for the guest only. A path under no preopen fails with `ENOENT`, or `EROFS` for creates and writes, **without calling the host**. The guest also uses the Linux errno texts ("no such file or directory"), which differ in case from Go's wasip1 table.

**Rejected:** giving guard-io an empty read-only preopened `/`. With a preopen present, a path that isn't valid UTF-8 (`os.Stat("/\xff\xfe")` in Go, `os.stat(b"/\xff\xfe")` in Python) traps the whole instance. The preview1 adapter fails to build the WIT `string` before guard-io runs. The overlay keeps every path inside the guest, so bad UTF-8, NUL bytes, 2 MiB paths and `..` all return `ENOENT`.

## 6. Resource limits

**Correction to earlier claims in the review.** yaegi's `Budget` does **not** close the CPU-time gap.
- It counts VM steps (calls and backward jumps) as a *rate*, not a total.
- It never sees time spent inside native calls. `big.Int.Exp` ran for more than 60 s in one call.
- A loop that does moderate native work per iteration ran for more than 60 s.
- The 10 s context deadline only fires when the program blocks. Wasm Go has no preemption, so CPU-bound code never yields to the timer.

### 6.1 In-guest limits (best effort, against buggy code)

All memory numbers derive from **one constant**, `hostMemoryCap` (`preinit/limits.go`), and the deployment must set the matching host cap (§6.2):

| Constant | Value | Use |
|---|---|---|
| `hostMemoryCap` | 512 MiB (536870912 bytes) | the deployment's `--max-instance-memory` |
| `maxMemory = hostMemoryCap/2` | 256 MiB | yaegi `MaxMemory`: the cap minus the snapshot baseline (about 80 MiB) and GC headroom |
| `gcMemoryLimit = hostMemoryCap*3/4` | 384 MiB | `debug.SetMemoryLimit`, so GC works harder before the heap reaches the cap |

**GC policy: GC on at `GOGC` 100 (the default), plus the 384 MiB soft limit.** Both are set in package `init`, so the snapshot already carries them and resume never calls `SetGCPercent`. A per-run call forces a collection over the ~70 MB session, which is what made an earlier GC-on variant slow. The snapshot is taken right after a GC, so the first collection only comes after about 20 MB of new allocation. A hello request runs no GC at all.

**GC off was tried and rejected.** For hello, fib(27) and json10k the difference between GC off and GC on was within run-to-run noise. But the soft limit does not stop allocation, so garbage-heavy programs overshot it into the hard cap. The adversary's churn test (3 million short-lived strings and maps, little kept live), under the 536870912-byte cap:

| Build | Concurrent | Traps (empty 500) | Memory per request | Peak RSS | p50 |
|---|---|---|---|---|---|
| GC off | 32 | **2** | about 374 MB | 12.3 GB | 26.7 s |
| GC on (adopted) | 32 | **0** | about 87–88 MB | 3.1 GB | 32.5–33.3 s |

GC on costs about 22% on churn. The churn test at 32 concurrent with zero traps is a CI gate (§9).

| Mechanism | Stops | Does not stop |
|---|---|---|
| `Budget`/`BudgetRate` | pure interpreted busy loops (about 1.5 s) | native CPU work; loops mixing VM and native work |
| `MaxMemory` (256 MiB) | large allocations ≥ 64 KiB, *below the host cap*. Tested under a 536870912-byte cap: 200 MiB succeeds; `make([]byte, 300<<20)`, 12×40 MiB live chunks and `strings.Repeat("x", 700<<20)` all return "memory quota exceeded" (previously each was an empty 500, because the 1 GiB quota was above the cap) | many small allocations (linked lists, map bombs) |
| `MaxGoroutines` (1000) | goroutine bombs | |
| `MaxDepth`/`MaxStack`/`MaxNest` (100) | recursion, direct and through callbacks | |
| nesting pre-scan, JSON depth 512 | deep source; deep JSON | other native recursion over deep data |
| timer guard + `Cancel` | blocked programs (deadlock, waits) | CPU-bound code |

### 6.2 Host-level limits (required for production)

- **Memory cap:** `spin up --max-instance-memory 536870912` (the flag takes **bytes**; `512MiB` is rejected), or the platform equivalent, set to `hostMemoryCap`.
  - Tested: small-allocation bombs end in 0.6–6 s instead of running for about 58 s and growing RSS without bound, and the next request is unaffected.
  - The `tests/limits/` suite runs under this cap in CI and fails if a memory-quota case returns anything other than the structured error (§9).
- **Block private networks after DNS resolution:** run Spin with a runtime config that refuses private and loopback destinations, so allow-listed names that resolve to them are refused. Without it, `localtest.me` and `127.0.0.1.nip.io` reach host services today, in every sandbox.

  ```toml
  # spin up --runtime-config-file runtime-config.toml
  [outbound_networking]
  block_networks = ["private"]
  ```

  `"private"` blocks every address that isn't globally routable: loopback, RFC 1918, link-local (`169.254/16`), CGNAT (`100.64/10`), IPv6 ULA and link-local, and IPv4-mapped forms. It uses the same `ip_network` `is_global()` check guard-io applies to literals (Spin `crates/outbound-networking-config/src/blocked_networks.rs`, whose own tests cover each range). No explicit CIDR list is needed.

  **Tested** on the Go, TS and Python sandboxes: these names get `destination-IP-prohibited`, the host listener saw 0 connections, and `example.com` still works.

  The setting applies to the whole app and has no exceptions. A deployment that must reach one private range has to list every *other* non-global range as CIDRs instead of `"private"`, or enforce egress at the network layer (for example a Kubernetes NetworkPolicy). Even then, guard-io still refuses private IP *literals*, so sandbox code can reach that range only through an allow-listed DNS name.

  This applies to every sandbox, not just Go. It's proposed for the repo in [spinframework/spin-code-sandbox#91](https://github.com/spinframework/spin-code-sandbox/issues/91): a checked-in `runtime-config.toml`, and a CI gate (`tests/egress-dns.hurl`).
- **CPU and wall-clock deadline:** Spin 4.3's `--request-timeout` **only affects WASIp3 components**, and the sandboxes are WASIp2. The deployment must therefore provide a deadline itself: Wasmtime epoch interruption or fuel in the embedding, or the platform's request timeout.
  - Without one, a runaway request keeps burning CPU after the client leaves, and it blocks graceful shutdown. The review observed 2.1 GB RSS and 110 % CPU, ignoring SIGTERM until `kill -9`.
  - **This applies equally to `ts-sandbox` and `py-sandbox`.** The README, AGENTS.md and SECURITY.md "known gap" text must say so explicitly, and must not describe the yaegi budget as a CPU limit.
- **Instance reuse:** invariant 3 needs a fresh instance per request. Spin 4.3 defaults `--max-instance-reuse-count` to 1 for WASIp2, and higher values have no effect on WASIp2 yet. Deployment docs must say never to raise it for the sandboxes.
- **A move to WASIp3 is not free.** Spin's WASIp3 defaults are reuse 128 and concurrent reuse 16. Instances would then carry guest globals, guard-io's request context and its stdio buffers across requests, which breaks invariant 3. Any move to WASIp3, for this or any sandbox, must:
  - pin `--max-instance-reuse-count 1` and `--max-instance-concurrent-reuse-count 1` (or the manifest equivalents), and document them as security settings;
  - add a cross-request leak smoke gate first.

### 6.3 Known gaps (residual traps)

All of these end in an **empty 500** from Spin, because guard is in the same instance and dies with it:
- heap exhaustion through small allocations (tested: still traps; ends within seconds under the host cap);
- **native stdlib recursion over adversarially deep data** other than JSON: xml, gob, fmt of nested values, regexp, template;
- any other Go runtime `fatal error` that yaegi cannot see before it happens;
- reaching the host memory cap.

Concurrent map writes do **not** trap. Wasm Go runs one thread with cooperative scheduling, and `PanicOnFatal` covers plugin maps.

Mitigation for clients: the SDK treats an empty 500 from a sandbox route as a structured `{error: "sandbox_crashed"}` (§9). A candidate fork patch, P7 (not yet tested), would sample heap use at budget checkpoints and raise `ErrMemory` (§13 Q3).

## 7. Build pipeline

### 7.1 Pinned versions

| Tool | Version | Why |
|---|---|---|
| Go | **1.27.4** exactly | componentize-go needs ≥ 1.27.1. yaegi v2.0.1's AOT copies are generated from go1.27.4 (66 packages tagged `go1.26.10`/`go1.27.4`) |
| componentize-go | **0.5.4** (sha256 of the release binary pinned) | builds a component from mainline Go: wasip1 + `go:wasmexport` + its embedded preview1 adapter (needs `adapter_monotonic_clock_set_paused`, wasmtime ≥ v46 adapters) |
| go.bytecodealliance.org/pkg, /wasi | v0.4.1, v0.1.2 (go.sum) | runtime and bindings, wasi:http client |
| yaegi | fork of **v2.0.1** under the spinframework org, pinned by pseudo-version and go.sum | §7.2 |
| Rust | **1.95** in a new `rust-toolchain.toml` (with `wasm32-wasip2`) | guards built with Rust 1.100 import `wasi:io/error|poll@0.2.12` and **fail to compose with every guest, including the existing TS guest** (tested). CI already pins 1.95, but local builds follow stable |
| wasmtime-wizer / wasmtime / wasmtime-wasi | **=48.0.10** (crates, in `tools/go-preinit/Cargo.lock`) | the last release line whose MSRV is 1.95 (49.x needs 1.96; 50–51 need 1.97). **Tested:** builds with Rust 1.95 and produces a working snapshot (§7.3) |
| wasm-tools / wac | 1.246.1 / 0.12.0 (as CI) | tested with 1.263 / 0.12.0 |

Hermetic builds use `GOFLAGS=-mod=readonly`, `GOTOOLCHAIN=local` and checksums from `go.sum`. The 72 MB yaegi fork is not vendored into this repo. Its patches are (§5.1 `yaegi-patches/`), and CI checks that the pinned fork commit equals upstream v2.0.1 plus those patches.

### 7.2 The yaegi fork (exact patches)

| # | Patch | Size | Upstream |
|---|---|---|---|
| P1 | Add `"wasip1/wasm"` to `internal/gorelease.Platforms` and commit the generated `stdtypes/go1_27_std_wasip1_wasm.gz` (+ `go1_27_data_wasip1_wasm.go`) from `go run ./cmd/stdexport` | 1 line + about 1.1 MB data | propose |
| P2 | `vm/eval.go`: the Session soft-error filter accepts gc's `"X" imported as Y and not used` as well as `imported and not used`. Fixes every aliased import in eval mode: `math/rand/v2`, `encoding/json/v2`, `str "strings"`, `mrand "math/rand"` (all tested). Side effect: unused imports are legal (§3.4). Tighten later: suppress only imports re-added from earlier inputs | 1 line | propose (bug) |
| P3 | `vm/eval.go`: `RegisterHostPackageSource(path, src)`. `Session.Import` type-checks declaration-only source for a registered native package and creates a body-less SSA package, so calls go to the `RegisterNativePackage` table | about 45 lines | propose |
| P4 | `vm/eval.go`: `func (s *Session) Machine() *Machine`, used to set `MaxNest` | 1 line | propose (or an `Options.MaxNest`) |
| P6 | `aot/go1_27/encoding/json/jsontext/state.go`: `maxNestingDepth` from 10000 to 512 | 1 line | propose as a wasm-specific option (`Options.JSONMaxDepth`) |
| P8 | `vm/eval.go`: a Session's packages are package `main` (import path `main`), not `repl`, so `%T`, `%#v`, `reflect` and panic messages name user types `main.T` as gc does | small | propose (bug) |
| P9 | `Options.Exit`: in a restricted machine, `os.Exit`, `log.Fatal*`, `flag.ExitOnError` and the AOT exits call the hook on the exiting goroutine instead of panicking. The panic ran deferred calls and could be recovered (`stdsyms/restricted.go`, `vm/exit.go`, `vm/plugin.go`, `vm/compile.go`) | about 150 lines with tests | propose (bug) |
| P7 (optional, later) | heap sampling at budget checkpoints -> `ErrMemory` | about 30 lines | after testing |

The guest also carries one **Go standard-library change**: the `syscall/fs_wasip1.go` overlay (§5.9). All patches are in `experiments/go-sandbox/patches/`.

### 7.3 Pre-initialization: snapshot a built session, and reseed randomness

Without a snapshot, each request builds a session: about 630 ms for hello on the benchmark host. Snapshotting only the decoded stdlib type data (`stdtypes.Load`, run in `_initialize`) cut that to about 210 ms; most of the rest was `vm.NewSession` building SSA for the std packages. **Snapshotting the fully built template session (§5.2) cuts hello to about 10 ms** (§10).

**Decision: use Wizer to snapshot a fully built session, and reseed the runtime's randomness on resume.** A no-snapshot build stays available as a fallback (`GO_SANDBOX_PREINIT=0`) and is tested in CI.

**What is in the snapshot:** the Go runtime; the decoded stdlib type data; one complete template session with its options (restricted stdlib, AOT mode, SSA for every std package, the `spin/kv` host package, `MaxMemory`, `MaxNest` 100); the GC policy (§6.1); `http.DefaultTransport` set to the guest transport; `os.Args = ["main"]`. It is taken at build time with an empty environment, no args and no secrets.

**What is never in the snapshot**, and is created per request: the request context (it lives in guard-io), stdout/stderr capture (guard-io, bound by the adapter per instance), random state (reseeded), deadlines, the goroutine-panic record and the KV store. Each run consumes the template session (§5.2 step 3).

**Isolation evidence (adversary Q1 review, DEMONSTRATED):**
- Tenant A mutated `http.DefaultClient`/`DefaultTransport`, the `log` prefix and flags, the environment, `flag`, `os.Args`, and declared a global; tenant B saw defaults every time. Assigning `time.Local` is refused.
- 180 interleaved requests at 32 concurrent, with different sandbox IDs, `kvEnabled` and `allowedHosts`: 0 leaks of KV, egress, globals or mutations. The sandbox ID and egress policy still come only from guard-io.
- yaegi's internal maps keep a fixed hash seed, but that state is per instance, so there is no cross-tenant effect.

**GKE pod snapshots are not a substitute.** They restore a running Spin with the component already compiled, which removes pod cold start (Spin startup and the AOT compile, 1–10 s). They do not help per-request init: Spin creates a fresh instance per request from the component's initial memory, so the pre-built session has to be *in* that initial memory, which is what Wizer does. Any pod-snapshot clone also starts with identical random state, so it needs the same kind of reseeding.

**Randomness.** A snapshot freezes `runtime.globalRand` and the M's chacha8 state. The adversary showed that `math/rand`, map iteration order and `hash/maphash` were then identical across requests and tenants. The fix runs on resume:
1. read 32 bytes from `crypto/rand` (`wasi:random`, fresh per instance);
2. re-key `runtime.globalRand.state` (`internal/chacha8rand.(*State).Init`, via linkname);
3. call `runtime.mrandinit(acquirem())`.

**Tested:** consecutive requests from one snapshot gave different `math/rand` v1 and v2 values, map orders and maphash values.

What this does not reseed: the runtime's `hashkey` (memhash seed), which is fixed at `schedinit`. Each new map still draws a fresh random seed, so hash-flooding resistance is per map, as in Go. The linknames mirror Go 1.27 layouts (`runtime.mutex` without lock ranking, `chacha8rand.State`); the review confirmed they match the 1.27.4 source. A build-time test checks them on every Go bump, and CI asserts that randomness differs across requests.

**`tools/go-preinit`** is a Rust tool on `wasmtime-wizer` 48.0.10 (about 50 lines, **spiked and working**). It replaces the earlier ad-hoc scripts, and the byte-rename and stub-module hacks are gone:
1. **Input:** the core module from `go build -buildmode=c-shared -ldflags=-checklinkname=0` (componentize-go's flags).
2. **Linker:** WASI p1 from `wasmtime-wasi` with an empty environment and no args. `wasi_snapshot_preview1::adapter_monotonic_clock_set_paused` is a no-op; only `cabi_realloc` calls it, never init. `define_unknown_imports_as_traps` covers every component import (KV, wasi:http, executor resource intrinsics), which init never calls.
3. **Init:** wizer runs `_initialize` automatically (the runtime and package `init`s, including `stdtypes.Load` and the GC policy). Then it calls `wizer_init`, which builds the template session and runs a GC (§5.2). Running `_initialize` twice is fatal ("randinit twice"), so it is renamed to `wizer_resume` in the output.
4. **Resume hook** (`preinit/`, Go). `wizer_resume`:
   - clears componentize-go's `useGCAllocations` (via linkname), so that the adapter's first call goes through the import-free `cabi_realloc` path;
   - calls `time.Now()` to initialize the adapter;
   - sets `useGCAllocations` again;
   - reseeds randomness;
   - sets `os.Args = ["main"]`.
5. **Data segments.** Go already emits exactly 100,000 segments, and the snapshot adds about 10,000 more, which passes the validator's 100,000 limit. The tool drops the dead passive copies (there is no `memory.init`) and merges active segments with gaps of 4 KiB or less: 110,000 become about 515. This step is ported from the spike's script into the tool with `wasmparser`/`wasm-encoder`.

**Workspace isolation.** `tools/go-preinit` has its own `[workspace]` and `Cargo.lock`, and the root `Cargo.toml` adds `exclude = ["tools/go-preinit"]`. So `cargo test --workspace --locked` (README and CI unit job) never compiles wasmtime. It still uses the repo's `rust-toolchain.toml` (1.95), which the 48.0.x line supports.

### 7.4 `go-sandbox/build-composed.sh`

```bash
cargo build --release --target wasm32-wasip2 -p guard-io -p guard      # Rust from rust-toolchain.toml
componentize-go -d wit -w go-executor --ignore-toml-files bindings     # generated, committed
GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -ldflags=-checklinkname=0 -o build/core.wasm .
cargo run --release --manifest-path tools/go-preinit/Cargo.toml -- build/core.wasm build/core-preinit.wasm  # skipped if GO_SANDBOX_PREINIT=0
wasm-tools strip ... ; wasm-tools component embed wit -w go-executor ... ; wasm-tools component new --adapt ...
wac compose -d guard:io=... -d go-sandbox:sandbox=go-sandbox/go-sandbox.wasm -d guard:front=... \
  -o dist/go-sandbox.wasm crates/guard/compose-go.wac
```

### 7.5 AOT mode and the Go patch-bump procedure

- **AOT must be active.** yaegi's AOT copies only run when the host's Go patch release matches the one they were generated from.
  - The guest sets `StaleAOTFallback = false`.
  - Its `init` calls `vm.CheckAOT(false)` and panics on error. `init` runs during pre-init, so **a stale build fails in `go-preinit`, at build time**, instead of silently switching to VM mode.
  - A smoke gate checks an AOT-only behaviour: `json.Marshal` of an interpreted type with `MarshalJSON` prints the method's output.
- **Bump procedure** (Go security patch, for example 1.27.5):
  1. wait for, or regenerate, yaegi's AOT copies (`cmd/aotgen`) and stdtypes (`cmd/stdexport`, which includes P1's wasip1 data) for the new patch release;
  2. update the fork, rebase P1–P6, and refresh `yaegi-patches/`;
  3. bump the pins in CI and in the build script docs;
  4. rerun the layout test for the reseed linknames;
  5. run the full smoke, examples and limits suites.

  Until that is done, the sandbox stays on the old patch release. User programs run stdlib code natively, so record this lag in SECURITY.md.

### 7.6 `spin.toml`

```toml
[[trigger.http]]
route = "/go/..."
component = "go-sandbox"

[component.go-sandbox]
source = "dist/go-sandbox.wasm"
key_value_stores = ["default"]
allowed_outbound_hosts = ["https://*:*", "http://*:*"]
[component.go-sandbox.variables]
log_level = "{{log_level}}"
[component.go-sandbox.build]
command = "bash build-composed.sh"
workdir = "go-sandbox"
watch = ["crates/guard-io/src/**/*.rs", "crates/guard/src/**/*.rs", "crates/guard/compose-go.wac",
         "wit/**/*.wit", "go-sandbox/**/*.go", "go-sandbox/go.mod", "tools/go-preinit/src/**/*.rs"]
```

## 8. Security invariants

The design rule is that **nothing that enforces policy lives in guest memory**. yaegi is not a security boundary: its README says "not a sandbox". v2 does block the known raw-memory routes (§3.4), but the design assumes that a fully compromised guest can call **every import the guest component has, with any arguments**. The invariants therefore follow from what those imports are. The adversary's design review found no way through P3, the reseed or the transport to anything that guard-io does not mediate.

1. **Per-sandbox KV isolation, default-off.**
   - The guest's only KV path is `fermyon:spin/key-value` *from guard-io*. guard-io applies the `"{len}:{sandboxId}:{key}"` namespace and the `kvEnabled` check.
   - The `spin/kv` package is a thin native wrapper and holds no policy.
   - Tested: denied without `kvEnabled`; `a` and `b` see different values for the same key.
   - New smoke gates mirror the TS/Py collision gates, and add `Keys`/`Delete` isolation (§9).
2. **Egress default-deny.**
   - The guest's only network path is `wasi:http/outgoing-handler` *from guard-io*.
   - The guest imports no `wasi:sockets`, and `check-imports` asserts that.
   - `net.Dial` and custom transports reach only Go's in-process fake network.
   - Tested: denied by default; loopback and link-local refused even when allow-listed; `"*"` rejected by guard.
3. **No cross-request leak.**
   - guard sets the context in guard-io. The guest never imports `sandbox:guard/context`, and `check-imports` asserts that.
   - Every request gets a fresh instance: Spin's WASIp2 default. §6.2 says never to change it, and what a WASIp3 move requires.
   - The Wizer snapshot is the *same* pristine state for every instance, including the pre-built template session. It is taken at build time with an empty environment, no args and no secrets, so it contains no request data. Each run consumes its instance's session, and randomness is reseeded per instance (§7.3).
   - The adversary's Q1 review found no leakage between requests or tenants through the shared snapshot (§7.3). Smoke gates check pristine globals and the cross-tenant mutation probes (§9).
4. **Bounded input, structured errors.** What holds:
   - guard bounds input (413) and shapes errors.
   - The guest maps to a structured outcome every error case found in review: syntax, type and restriction errors; deep source nesting; deep JSON; runtime and goroutine panics; `os.Exit` and `Goexit`; deadlock; interpreted busy loops; direct and callback recursion; and large allocations below the host cap. Each case has a smoke gate (§9).

   What does not hold:
   - **The residual traps in §6.3 give an empty 500:** small-allocation heap exhaustion, native recursion over adversarially deep non-JSON data, and other Go runtime fatals.
   - Native CPU loops are only stopped by a host deadline.

   This is the same class as TS/Python out-of-memory. It is documented, and the SDK reports it as `sandbox_crashed`.

**Must stay outside guest memory:**
- KV scoping and the kvEnabled flag;
- the egress allow-list and SSRF backstop;
- `sandboxId`;
- captured stdio buffers (guard-io);
- request deadlines and memory caps (host).

Guest-side mechanisms (yaegi restrictions, budget, `MaxMemory`, `MaxNest`, the nesting scan, the JSON cap, the `DefaultTransport` swap) are robustness features only.

## 9. Repo changes

| Area | Change |
|---|---|
| `spin.toml` | `go-sandbox` component and route (§7.6) |
| `crates/guard/compose-go.wac` | new (§4.2) |
| `wit/go-sandbox/` | world + deps (§4.1) |
| `go-sandbox/` | guest, build script, fork patches (§5.1) |
| `tools/go-preinit/` | Wizer tool, its own workspace (§7.3). Root `Cargo.toml` gets `exclude = ["tools/go-preinit"]` |
| `rust-toolchain.toml` | `channel = "1.95"`, `targets = ["wasm32-wasip2"]` |
| `.gitignore` | `tests/bodies/*.go.json` (generated by `gen-bodies.sh`). `go-sandbox/build/` and `*.wasm` are already covered by the existing `build/` and `*.wasm` entries |
| `tests/check-imports.mjs` | add a `go-sandbox` entry (`guest: go-sandbox/go-sandbox.wasm`). **No allowlist change is needed:** the guest's direct-to-host imports (12) are all in `GUEST_TO_HOST`, and the composed imports (21) are all in `COMPOSED` (tested with the existing script logic) |
| `tests/smoke.hurl` (Go section) | see the gate list below |
| `tests/limits/` (new, **run in CI**) | the cases that need the host cap, concurrency, or that trap by design, run against `spin up --max-instance-memory 536870912`. It asserts the structured quota error for 300 MiB, 12×40 MiB and `strings.Repeat` 700 MiB, and a 200 MiB allocation succeeds. It asserts that the small-allocation bomb ends within 30 s and that the next request is healthy. **Churn gate:** the garbage-heavy churn program at 32 concurrent returns 32/32 successes with zero empty 500s (§6.1). Native CPU loops are only run with a host deadline configured |
| `tests/examples/` | `N.go` examples (script, handler, KV, fetch, generics, JSON). `tests/lib.sh detect_lang`: return `go` when the file matches `^package main`; check this before the TS heuristic. `input_for` and `kv_enabled_for` entries |
| `scripts/update-template-refs.sh` | add `go-sandbox` to the `for comp in ts-sandbox py-sandbox bundler` loop |
| `templates/sandbox-go` | same as `sandbox-py`, with `go-sandbox.wasm` from releases |
| `templates/sandbox-app` | add the `go-sandbox` private component and the `http://go-sandbox.spin.internal` host to its comments and wiring |
| `examples/ai-code-executor` | a `go_interpreter_url` variable, a `go-sandbox` component (release URL + digest), its host in `allowed_outbound_hosts`, and `Interpreter.go()` in the agent's interpreter map. This is how the agent is offered Go |
| SDK | `Language = "python" \| "javascript" \| "go"`; `langToRoute` returns `"go"`; `Interpreter.go()`; `tools.ts` describes Go script/handler shapes and the floating-goroutine rule; the bundler and `dependencies` are rejected for Go; an empty 500 maps to `sandbox_crashed`. `sdk/README.md` documents Go. Fixtures: update `test/fixtures/interpreter-tool.json` and `test/tools.test.ts` for the new language enum and descriptions |
| `README.md` | Go in the overview, API table, envelope examples, included packages ("stdlib + `spin/kv`"), the user-visible subset (§3.4), and the known gaps (CPU and memory are host-level, for all sandboxes; `--max-instance-memory` in bytes) |
| `AGENTS.md` | build line for go-sandbox, module layout, the floating-goroutine rule, "the Go budget is not a CPU limit", the pinned toolchain, "never raise instance reuse (and pin reuse to 1 on any WASIp3 move)", and the shared memory constant |
| `SECURITY.md` | add `go-sandbox` to the component list. Extend the out-of-scope resource-exhaustion item with the Go residual traps (§6.3). Note the Go patch-release lag (§7.5) |
| `RELEASES.md` | the `sandboxes` job now covers Go; the new `tests/limits` step; the `go-sandbox.wasm` release asset; the Go patch-bump procedure (link to §7.5) |
| CI `test.yml` | install Go 1.27.4 and componentize-go 0.5.4 (sha256-checked); `go test ./go-sandbox/...` (includes nesting-scan, declaration-cap and reseed layout tests); `spin build` builds all four; validate `dist/go-sandbox.wasm`; **assert the release guest contains no `SPIKE_` string**; `check-imports`; `smoke.hurl`; `run-examples.sh`; `tests/limits` under the cap; a matrix job with `GO_SANDBOX_PREINIT=0`; a "compose every sandbox" step; the fork-equals-upstream-plus-patches check. `cargo test --workspace` is unchanged, because go-preinit is excluded |
| CI `release.yml` | add `go-sandbox.wasm` to the release assets |

**Smoke gates (`tests/smoke.hurl`, Go):**
- **Shapes:** main shape; handler shape.
- **KV:**
  - default-deny;
  - the `iso-a`/`iso-a-b` collision gate for get/set;
  - `Keys` and `Delete` isolation: `a`'s `Keys()` never lists `b`'s keys, and `a`'s `Delete` of `b`'s key name leaves `b`'s value intact.
- **Egress:**
  - default-deny;
  - a wildcard grants nothing;
  - an allow-listed internal target is refused;
  - an allow-listed public host succeeds;
  - **a handler request whose `input.headers` carries a forbidden `Host` header fails cleanly** (structured 400 or 500 JSON, not a trap).
- **Errors:**
  - syntax error (400) and type error (400);
  - `unsafe` import (400);
  - **source nesting:** 2000 parentheses, 20,000 `[]`, a 20,000-arm else-if, and a 20,000-term binary chain each get a 400 `compile_error`; the at-limit variants succeed;
  - **declaration cap:** 5000 top-level `var`s, and a 5000-spec `var (...)` group, each get a 400 `compile_error` in under 1 s; 1990 declarations succeed;
  - runtime panic and `os.Exit`;
  - goroutine panic in script mode (`error` set);
  - handler panic (500);
  - deadlock (bounded duration);
  - busy loop (budget);
  - direct recursion (50k frames OK; unbounded gives stack overflow);
  - `String()`/`MarshalJSON`/`sort.Slice` recursion at depth 1000 gives stack overflow, not 500;
  - **JSON nesting:** depth 500 decodes; depth 3000 returns `exceeded max depth`.
- **Behaviour and state:**
  - aliased imports (`str "strings"`, `math/rand/v2`);
  - AOT active (interpreted `MarshalJSON` honoured);
  - randomness differs across two requests;
  - `os.Args == ["main"]`;
  - **pristine snapshot**: a request that mutates a package-level variable is followed by one that reads the initial value;
  - **cross-tenant mutation probes** (adversary Q1): tenant A mutates `http.DefaultClient`/`DefaultTransport`, `log` prefix and flags, env, `flag`, `os.Args` and declares a global; tenant B, with a different `sandboxId`, `kvEnabled` and `allowedHosts`, sees defaults and its own policy. Run interleaved, and at 32 concurrent in `tests/limits`;
  - **debug markers are inert:** a program containing every `SPIKE_` marker in comments prints only its own output, with no timing lines and no KV write.
- **Go semantics (differential corpus):** CI runs [kode-gopher](https://github.com/gke-demos/kode-gopher)'s 32-program corpus (`experiments/yaegi-poc/testdata/diff`) through the built sandbox with `experiments/go-sandbox/bench/difftest.py`, against native Go as the oracle, and requires **32/32**. Specific gates:
  - `%T` of a user type prints `main.T`;
  - `os.Exit(3)` skips defers and can't be recovered, and `os.Exit(0)` is success;
  - nothing printed by a leftover goroutine after `main` returns or `os.Exit` appears in the output, and a later goroutine panic doesn't change the outcome.
- **File system:** `os.Stat` of a missing path, `"/\xff\xfe"`, a NUL path and `..` each return `ErrNotExist`, never a trap; `os.Create` returns `EROFS`.
- **Network:**
  - a program's own `httptest.NewServer` is reachable;
  - with a listener on the host's 127.0.0.1, loopback spellings and redirects to loopback produce 0 host connections;
  - a same-host redirect succeeds, and a redirect to a host that isn't allow-listed is denied;
  - with `block_networks` set, an allow-listed `localtest.me` is refused (all sandboxes).

## 10. Performance and capacity

### 10.1 Comparison with the TS and Python sandboxes

**Method.** One host (32 cores, 125 GB RAM), Spin 4.3.0, one `spin up` process per sandbox, warm compile cache. TS and Python were built from this repo at `98bb7ae`. The Go builds are the review's spike builds: "Go, type-data snapshot" is the earlier design (only `stdtypes.Load` snapshotted), "Go, no snapshot" is the fallback, and **"Go, adopted"** is go-q1b (built session snapshotted, GC on, §7.3 and §6.1). Each program is run sequentially (hello 30 times, fib 5, json 10) after 3 warm-up requests; concurrency runs 10 hello requests per worker. Memory per in-flight request is (peak − baseline process RSS) / concurrency. Ranges for the adopted build span two independent runs (two independent runs); everything else is one run. Scripts: `experiments/go-sandbox/bench/{bench,startup,churn}.py`.

| Metric | TS | Python | **Go, adopted** | Go, type-data snapshot | Go, no snapshot |
|---|---|---|---|---|---|
| Composed component size | 36.0 MB | 99.4 MB | **132.2 MB** | 125.7 MB | 92.8 MB |
| First-load AOT compile (cold cache, once per host) | 2.6 s | 10.7 s | not measured | about 7 s | 9.7 s |
| Startup, warm cache | 0.39 s | 0.92 s | **0.96 s** | 0.96 s | 0.91 s |
| Idle RSS of the Spin process | 126 MB | 265 MB | **286 MB** | 280 MB | 243 MB |
| First request on a new Spin process | 37–68 ms | 63 ms | **200–235 ms** | 216–239 ms | 742–801 ms |
| hello, p50 | 7 ms | 12 ms | **9–11 ms** | 211 ms | 631 ms |
| fib(27) recursive, p50 | 147 ms | 77 ms | **143–151 ms** | 312 ms | 754 ms |
| JSON round-trip of 10k records, p50 | 36 ms | 109 ms | **252–256 ms** | 529 ms | 973 ms |
| 8 concurrent: p50 / requests per second | 16 ms / 461 | 20 ms / 360 | **19 ms / 375** | 322 ms / 23 | 715 ms / 11 |
| 32 concurrent: p50 / requests per second | 37 ms / 749 | 43 ms / 616 | **34–38 ms / 734–780** | 654 ms / 47 | 1623 ms / 19 |
| Memory per in-flight request (8 / 32 concurrent) | 14 / 9 MB | 12 / 9 MB | **17–22 / 14–15 MB** | 49 / 42 MB | 56 / 52 MB |

**Reading it:**
- For typical requests the adopted build is **on par with TS and Python**: per-request latency, throughput under load and plain compute (fib) are in the same range.
- **JSON-heavy code is the remaining gap:** 2–7x slower, because the time goes into yaegi's reflection layer. A large case (the adversary's jsonchurn, 80,000 records with maps through JSON) completes but takes about 264 s.
- **Memory per in-flight request is about 1.5x** TS and Python.
- **The first request on a new Spin process takes about 200 ms**, against about 10 ms afterwards. The cause is not yet profiled; the likely one is Wasmtime building the 132 MB initial memory image on first use. Only scale-out pays it; a pod snapshot taken after the process has served one request would likely hide it (untested).
- **Without a snapshot the sandbox is 50–60x slower** than with one, so the no-snapshot build is a fallback for debugging the pre-init step, not a deployable default.

### 10.2 Other measurements

| Metric | Value | Source |
|---|---|---|
| Nesting or declaration-cap rejection | about 30 ms per request | design review spike; Q1 review fixes |
| Callback recursion at the `MaxNest` 100 cap | 0.4–1.3 s per request (3–4 s at 200) | design review spike |
| KV `Set` | about 7 ms each (2000 in 14.4 s) | design review spike; adversary design review |
| Churn (garbage-heavy) at 32 concurrent, under the cap | 0 traps, about 88 MB per request, 3.1 GB peak, p50 about 33 s | §6.1 |
| Typical-Go corpus | 23/23 valid programs match `go run` output (re-run on the adopted build) | architect R2, Q1 spikes |
| Native Go, for scale | fib(32) in 0.01 s; the sandbox takes about 1.5 s | architect R2 |

### 10.3 Capacity planning

- Plan **about 20 MB RAM per in-flight typical request**, and up to about 90 MB for garbage-heavy ones, plus about 290 MB per Spin process. The host cap stays 512 MiB per instance.
- **Throughput for small scripts** is roughly that of TS and Python: about 750 hello requests per second at 32 concurrent on the benchmark host.
- **Cheap CPU levers** exist in the component, and only a host deadline stops them:
  - a request can burn about 1 s at the `MaxNest` cap, or about 2 s decoding JSON 500 deep;
  - a native CPU loop can burn unbounded time.

  Size the deadline (for example 10–30 s) and per-tenant rate limits accordingly.
- Compute-heavy code is about 100x slower than native Go, and JSON-heavy code 2–7x slower than TS and Python. Advertise the Go sandbox for glue, data shaping and HTTP work, not number crunching or bulk JSON processing.

## 11. Evidence

- Architect: `architect-round1.md`, `architect-round2.md` (spikes S1–S9; v2 corpus; Spin 3.0.0–4.3 host compatibility; `spin/kv`).
- Adversary: `adversary-round1.md` (v0 baseline), `adversary-round2.md` (callback recursion, frozen randomness, CPU and memory, density), `adversary-design-review.md` (source and data nesting traps, the quota/cap mismatch, the wizer MSRV, the WASIp3 reuse defaults, KV cost).
- Architect R3 spikes:
  - `MaxNest` contains callback recursion;
  - reseed works;
  - the alias fix works;
  - script-mode panic reporting works;
  - the 512 MiB cap stops small-allocation bombs;
  - `--request-timeout` is WASIp3-only.
- Design review spikes (architect):
  - nesting pre-scan: all source bombs give 400, at-limit programs pass, 126 files with no false positives;
  - P6: JSON at depth 1000 and 3000 gives a structured error;
  - `MaxMemory` 256 MiB under a 536870912-byte cap gives structured quota errors;
  - `MaxNest` 100 timings;
  - cached KV store timing;
  - `go-preinit` on wasmtime-wizer 48.0.10 builds with Rust 1.95 and its snapshot passes the corpus and probes.

  The prototype sources, patches and tools are in `experiments/go-sandbox/`.
- Benchmark comparison: `experiments/go-sandbox/bench/` (scripts, and `results/` with the raw runs).
- Q1 spike: the GC-off build (go-q1) and the adopted build (go-q1b); the final guest source is `experiments/go-sandbox/guest/`.
- Q1 review (adversary): `adversary-q1.md` (no cross-request or cross-tenant leakage; GC-off churn traps; reachable `SPIKE_*` hooks; quadratic load time).

## 12. Risks and fallback

**Risks**, most important first:
1. **yaegi v2 maturity.** It is experimental, was released 2026-11-27, comes from one vendor, and three bugs were found within hours. Mitigation:
   - pinned fork plus in-repo patches;
   - the smoke, limits and corpus tests;
   - upstream the patches;
   - track N-1/N Go releases (§7.5).
2. **The pre-init step** relies on linknames into runtime and componentize-go internals, and performance now depends on it: without it the sandbox is 50–60x slower (§10.1). Mitigation:
   - the `go-preinit` tool (now on a crate that builds with the pinned Rust);
   - layout tests;
   - the CI no-snapshot job, which keeps the fallback working for debugging;
   - CI gates that the snapshot carries a template session (hello p50 regression check) and that it leaks nothing across requests (§9).
3. **Residual traps and missing host deadlines** (§6). This is shared with TS/Py and documented. The SDK reports a trap as `sandbox_crashed`.
4. **Go patch-release lag** (§7.5). Stdlib security fixes reach the Go sandbox only after the AOT data is regenerated.
5. **Toolchain coupling:** Rust version, adapter version, componentize-go 0.5.x, wasmtime-wizer 48.0.x (stuck on that line until the repo moves past Rust 1.95). Mitigation: pins plus a CI compose step.
6. **Performance gaps that remain** after the pre-built session (§10.1), with the next levers, in order of expected payoff:
   - **JSON-heavy code is 2–7x slower** than TS and Python. The cost is in yaegi's reflection layer; switching `encoding/json` to native mode was slower (344 ms vs 222 ms of run time). Next: profile the guest, likely followed by upstream work.
   - **Import cost:** type-checking and compiling imports takes about 3 ms for hello and 16 ms for a program importing `encoding/json` and `strconv`. Next: warm yaegi's global caches at pre-init with a throwaway session, keeping the user-visible session clean.
   - **Memory per in-flight request is about 1.5x** TS and Python. Next: build std SSA packages only when imported, for a smaller snapshot and fewer dirtied pages.
   - **The first request on a new process takes about 200 ms**, and instantiate plus resume is about 4 ms. Next: profile, and trim the snapshot size.

**Interpreter-agnostic parts** (kept if the interpreter changes):
- componentize-go shell, executor export, `BodyStream`;
- `wasihttpc` transport;
- KV native functions;
- request and handler plumbing;
- timer guard;
- the nesting pre-scan (it protects go/parser, which any Go-source path uses);
- `go-preinit`;
- WIT and compose files;
- every repo change in §9.

The interpreter-specific part is about 150 lines of glue plus the fork patches.

**Fallbacks, in order:**
1. Keep the v2 fork (Apache-2.0) ourselves.
2. yaegi v0.16.3 in the same shell. The adversary built and ran it. It has `Use()` for host packages, but needs fork fixes (goroutine recover, a call-depth cap, `os.Args`) and gives lower fidelity (3/12 corpus failures and no go1.23+ stdlib), so it would ship as a documented "Go subset".
3. Compile per request inside the sandbox: `cmd/compile` (53 MB) and `cmd/link` (12 MB) build for wasip1, then run the result in an embedded wasm interpreter with an in-memory file system. This is full fidelity, but seconds per request and over 150 MB.

**Upstream status.** Each patch or workaround we carry has an upstream issue. When one is fixed upstream, the matching patch can be dropped.

| What we carry | Upstream |
|---|---|
| P2: aliased imports in `Session.Eval` | [traefik/yaegi#1764](https://github.com/traefik/yaegi/issues/1764) (bug) |
| P8: Session package `main`, not `repl` | [traefik/yaegi#1765](https://github.com/traefik/yaegi/issues/1765) (bug) |
| P9: `Options.Exit` for restricted `os.Exit`/`log.Fatal` | [traefik/yaegi#1766](https://github.com/traefik/yaegi/issues/1766) (feature) |
| P1: wasip1/wasm stdtypes data | [traefik/yaegi#1767](https://github.com/traefik/yaegi/issues/1767) (feature) |
| P3, P4: host packages and `MaxNest` for Session | [traefik/yaegi#1768](https://github.com/traefik/yaegi/issues/1768) (feature) |
| P6: JSON max nesting depth | [traefik/yaegi#1769](https://github.com/traefik/yaegi/issues/1769) (feature) |
| `fs_wasip1.go` overlay (`ENOENT` outside preopens) | [golang/go#60732](https://github.com/golang/go/issues/60732) (existing; we added a comment) |
| Vendored `wasihttp` redirect/authority fix | [bytecodealliance/go-wasi#5](https://github.com/bytecodealliance/go-wasi/issues/5) |
| Zero preopens, avoiding the adapter's non-UTF-8 path trap | [bytecodealliance/wasmtime#15426](https://github.com/bytecodealliance/wasmtime/issues/15426) (existing; we added a comment) |
| Host-level CPU deadline for WASIp2 (all sandboxes) | [spinframework/spin#3611](https://github.com/spinframework/spin/issues/3611) (existing; we added a comment) |
| `block_networks` in the repo's config and CI (all sandboxes) | [spinframework/spin-code-sandbox#91](https://github.com/spinframework/spin-code-sandbox/issues/91) |

## 13. Open questions

1. ~~Can the snapshot include a pristine `Session`, safely across requests?~~ **Resolved and adopted.** Hello went from about 210 ms to about 10 ms, and the adversary's Q1 review found no leakage between requests or tenants (§7.3, §10.1).
2. Can the quadratic nested-run cost (the `runtime.Stack` walk for `getg` on wasm) be fixed upstream, for example with a goroutine-local key, so that `MaxNest` can go back up?
3. Does heap sampling at budget checkpoints (P7) turn small-allocation bombs into structured errors without a measurable slowdown?
4. Should handler mode stream (`http.Flusher` to `body-stream`) instead of buffering the recorder?
5. Which deployments (SpinKube shim, Fermyon platforms) provide a per-request CPU deadline for WASIp2 today? If the repo moves to WASIp3 so that Spin's `--request-timeout` applies, reuse and concurrent reuse must be pinned to 1 (§6.2).
6. Will yaegi upstream accept P1–P4 and P6, and in what API shape (an `Options.MaxNest`, an `Options.JSONMaxDepth`, a host-package API)? If P3 is refused, do we switch to the reserved-URL KV surface (§5.6 B)?
7. Can Spin's wasm stack size be raised per component? That would relax the nesting scan, `MaxNest` and the residual deep-data traps.
8. Should guard-io get a per-sandbox key index so that `Keys()` stops scanning every tenant's keys (§5.6)?
9. Why does the first request on a new Spin process take about 200 ms (§10.1)? Is it the memory image being built, and does a GKE pod snapshot taken after one request hide it?
10. Where does JSON time go inside yaegi's reflection layer, and can it be cut without forking more of yaegi (§12 risk 6)?

## 14. Milestones

| Phase | Deliverable | Exit criteria |
|---|---|---|
| **M0: pins and fork** | `rust-toolchain.toml`; spinframework yaegi fork with P1–P4 and P6; `yaegi-patches/`; patches proposed upstream | fork builds for wasip1; the fork equals upstream plus patches in CI |
| **M1: guest without snapshot** (can start now) | `go-sandbox/` guest with the nesting scan, memory constants, `MaxNest` 100, KV store cache; `compose-go.wac`, `spin.toml`, `check-imports` entry, smoke gates, `tests/limits`, examples, `detect_lang` | every gate in §9 passes with `GO_SANDBOX_PREINIT=0`; check-imports ok; limits suite ok under the cap |
| **M2: pre-init** | `tools/go-preinit` (wasmtime-wizer 48.0.10, own workspace) with segment merge; template session built in `wizer_init`; GC policy set in `init`; reseed with layout tests; `CheckAOT` at init | hello p50 ≤ 20 ms on the benchmark method of §10.1; churn at 32 concurrent with 0 traps; randomness, pristine-snapshot, cross-tenant mutation, `SPIKE_`-free binary and AOT gates pass; the no-snapshot CI job also passes; `cargo test --workspace` does not build wasmtime |
| **M3: SDK, templates, docs** | SDK `go` language and fixtures, `sdk/README`, `templates/sandbox-go`, `templates/sandbox-app`, `update-template-refs.sh`, `examples/ai-code-executor`, README, AGENTS.md, SECURITY.md, RELEASES.md, release asset | SDK tests; templates render; `spin build` from a clean checkout |
| **M4: hardening and performance (optional)** | P7 heap sampling; JSON profiling; import-cache warming; lazy std SSA; first-request profiling; streaming handlers; guard-io key index | each behind tests; §10.1 re-measured |

## 15. Review history

This design went through an adversarial review. An **architect** role proposed and built; an **adversary** role independently tried to show the idea could not work, then attacked each build. Every claim below was checked by a spike. The reports are in `experiments/go-sandbox/reviews/`.

| Round | What happened | Reports |
|---|---|---|
| 1: independent verdicts | The architect evaluated **yaegi v2** and the adversary evaluated **yaegi v0.16.3**, both inside mainline Go 1.27 + componentize-go. Both reached *feasible with caveats* and independently found the same working shell, composed with the unchanged guard/guard-io. TinyGo was ruled out as an interpreter host (no `reflect.MakeFunc`/`FuncOf`/`StructOf`) | `architect-round1.md`, `adversary-round1.md` |
| 2: cross-examination | Each side reran the other's evidence. v2 passed the corpus that broke v0, ran fib(27) 18x faster than v0, and blocked `reflect` raw-memory access. The adversary then found new holes in v2. The architect conceded the budget is not a CPU limit and that small-allocation OOM still traps | `architect-round2.md`, `adversary-round2.md` |
| 3: design and design review | The architect wrote this design (with spikes). The adversary reviewed it against the built component, found three MUST-FIX items and six SHOULD-FIX items, and confirmed no security hole. The following revision fixed all of them | `adversary-design-review.md` |
| 4: benchmark against TS and Python | We built `ts-sandbox` and `py-sandbox` from the repo and benchmarked all sandboxes the same way. The Go build of round 3 matched them on size and startup but took about 210 ms per request (TS 7 ms, Python 12 ms), had 1/15 of their throughput at 32 concurrent, and used about 4x their memory per request. The design's own figure for hello (125–160 ms) was optimistic | `experiments/go-sandbox/bench/` |
| 5: Q1 spike and review | The architect snapshotted a fully built session: hello about 11 ms. The adversary attacked it: no leakage between requests or tenants, but GC off trapped garbage-heavy programs at 32 concurrent, the `SPIKE_*` debug hooks were reachable from user code, and load time was quadratic in top-level declarations (pre-existing). The architect fixed all three (go-q1b), and the numbers were re-measured independently. The design adopts go-q1b | `adversary-q1.md`, `architect/q1/` |
| 6: differential corpus | kode-gopher had shelved yaegi v0 after its 32-program corpus found 16 failures, 7 of them silent. Its own run of yaegi v2 on a native host passed 32/32. Through the Spin build it passed 28/32. The four gaps were: `repl.T` type names, defers running after `os.Exit`, `EBADF` for missing files, and no access to a local `httptest` server | `bench/results/difftest-q1b.txt` |
| 7: gap fixes and review | P8, P9, a guard-io empty read-only root, and loopback routing gave 32/32. A fresh adversarial review then found that the guard-io root traps the instance on non-UTF-8 paths (in Python too), and that goroutines still ran after exit. The root was replaced by the guest-only `fs_wasip1.go` overlay (§5.9); end-of-run shutdown (§3.5) and the redirect fix (§5.5) were added. Spin's `block_networks` was found to close the DNS-to-private gap for every sandbox (§6.2). The final build (go-q1d) passes 32/32, verified independently | `experiments/go-sandbox/` |

**Findings that changed the design:**
- **v0 to v2** (R1–R2). v0 failed 3/12 typical programs, trapped at 10k recursion and on goroutine panics, and exposed `reflect` raw memory. v2 fixed all of these.
- **The deadlock trap** (R1) led to the `eval()` timer guard.
- **The handler-panic false 200** (R1) led to the `GoPanic` recorder.
- **Composition depends on the Rust version** (R1, confirmed for the TS guest in R2) led to `rust-toolchain.toml`.
- **Callback recursion traps** (adversary R2) led to `MaxNest`, then lowered to 100 after the design review.
- **The snapshot froze randomness** (adversary R2) led to the reseed on resume.
- **The aliased-import bug and the script-mode panic `error: null`** (adversary R2) led to P2 and the glue fix.
- **The budget is not a CPU limit; Spin's `--request-timeout` is WASIp3-only** (adversary R2, architect R3) led to host-level deadlines as a requirement, for all sandboxes.
- **Source nesting and deep JSON trap the wasm stack** (design review) led to the nesting pre-scan and P6.
- **The 1 GiB quota sat above the 512 MiB cap; the flag takes bytes** (design review) led to one shared memory constant and `--max-instance-memory 536870912`.
- **wasmtime-wizer 50–51 needs Rust 1.97** (design review) led to `tools/go-preinit` on wasmtime-wizer 48.0.10, in its own workspace.
- **WASIp3 reuse defaults** (design review) led to the reuse pinning rule in §6.2.
- **KV per-call store, `Keys()` cross-tenant scan, the P2 leniency, AOT fallback, and missing repo changes and gates** (design review) were addressed in §5.6, §3.4, §7.5 and §9.
- **About 210 ms per request and 4x memory against TS/Python** (benchmark) led to snapshotting the fully built template session (§5.2, §7.3) and the measured comparison in §10.1.
- **GC off trapped garbage-heavy programs** (Q1 review) led to the GC-on policy set before the snapshot, and the churn gate (§6.1, §9).
- **User-reachable `SPIKE_*` hooks** (Q1 review) led to no hooks in the shipped guest, the build tag and the `SPIKE_`-free binary check (§5.2, §9).
- **Quadratic load time in top-level declarations** (Q1 review) led to the 2000-declaration cap in the pre-scan (§3.4, §5.2).
- **GKE pod snapshots** were considered (user suggestion) and kept as a deployment-level aid for pod cold start; they cannot replace the in-Wasm snapshot for per-request init (§7.3).
