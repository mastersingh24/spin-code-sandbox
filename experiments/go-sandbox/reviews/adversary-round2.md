# Go sandbox feasibility: adversary, round 2 (attacking the architect's yaegi v2 build)

**Target.** The architect's composed builds, copied unmodified into `/tmp/go-sandbox-eval/adversary/r2/`:

| Build | Copied from | sha256 prefix | Request time (hello) |
|---|---|---|---|
| Wizer snapshot, 125.6 MB | `architect/spinapp-w` | `d8e21620…` | about 150 ms |
| No snapshot, 92.8 MB | `architect/spinapp-y3` | `509e58a7…` | about 550 ms |

Both ran under Spin 4.3.0 on my scratch ports 3918/3919. I built a native yaegi v2 CLI from a copy of the architect's fork (`r2/yaegi2/`) for reproductions. Probe programs are in `r2/progs/` and Round 1's are in `work/progs*`.

## 1. Round 1 evidence rerun on v2

| Round 1 case | v0.16.3 result | v2 result |
|---|---|---|
| 12-program "typical Go" corpus | 3 wrong or failing | **11/12 correct.** errors.As, Stringer inside a slice, cmp.Ordered and generic Map are all fixed. The failure is math/rand/v2 (see 2.1) |
| slices / maps / iter / `strings.Lines` / range-over-func / range-over-int | fail | **all work** |
| fib(27) | 2.4 s | **0.28 s** |
| goroutine panic | instance trap, empty 500 | **contained**. But in script mode the result says `"error":null` and the panic appears only in stderr (guest glue bug; handler mode is handled) |
| recursion at 10k and 50k frames | trap at 10k | **works.** The original infinite-recursion case returns a structured "stack overflow" |
| deadlock | trap unless watchdog | structured "call canceled" error, after the full 10 s |
| concurrent map writes | OK | OK |
| reflect arbitrary memory read/write | succeeded | **refused**: `(reflect.Value).UnsafePointer is restricted`, `reflect.NewAt is restricted`. Unexported `Set` panics, `uintptr` to pointer is not convertible, `debug.SetGCPercent` is refused at call |
| unsafe / syscall imports | refused | refused, but reported as a runtime `error` rather than `compile_error` |
| `os.Exit`, `runtime.Goexit` | intercepted | structured errors |
| fs / net | no escape | no escape. Egress is default-denied (`failed to acquire handle to outbound request: {15}`) |

**Round 1 blockers #2 (fidelity), #4 (reflect) and #5 (speed) are largely gone. #1 (traps) survives in a new form.**

## 2. New findings against v2 and the architect's design

### 2.1 Aliased imports fail in `Session.Eval`
- **Status:** DEMONSTRATED in Spin and in native yaegi v2. MITIGABLE.
- **Bug:** in eval mode, any import whose local name differs from the last element of its path is rejected as `"X" imported as Y and not used`.
- **Affected imports:** `math/rand/v2`, `encoding/json/v2`, `str "strings"`, `mrand "math/rand"`.
- File-mode `yaegi file.go` works. The guest uses Eval because `RunMain` needs `os.Pipe`.
- The error is also misclassified: it comes back as a runtime `error` instead of a 400.
- **Fix:** an upstream fix, or a guest-side workaround.

### 2.2 The Wizer snapshot freezes all runtime randomness
- **Status:** DEMONSTRATED. MITIGABLE only via more runtime linkname hacks.
- **Evidence.** Three requests to the snapshot build returned identical:
  - `math/rand` values (`412342 9146392993458292381`);
  - map iteration order (`[0 1 2 … 7]`, every time);
  - `hash/maphash` value.
- The non-snapshot build varies on every request. `crypto/rand` stays fresh in both.
- **Consequences:**
  - "Random" IDs, shuffles and samples are identical for every request and every sandbox, so IDs stored in KV collide.
  - One tenant can predict another tenant's math/rand output.
  - Map-order bugs become deterministic.
- **Fix:** reseeding needs linkname into `runtime` internals, because `randinit` cannot run twice. That adds to an already hand-built pipeline (byte-renamed adapter import, data-segment rewrite, linkname into componentize-go). Also, `os.Args` shows the build-time argv `core-swapped.wasm`.

### 2.3 Recursion through native callbacks traps the whole instance
- **Status:** DEMONSTRATED. MITIGABLE with `MaxNest`, at a cost.
- **Trap threshold:**

  | Recursion path | Depth 300 | Depth 1000 |
  |---|---|---|
  | `String()` that calls `fmt.Sprint` | OK (4.7 s) | empty HTTP 500 after 23 s, `wasm trap: call stack exhausted` |
  | `MarshalJSON` that calls `json.Marshal` | OK (7.2 s) | 500 after 36 s |
  | `sort.Slice` callback that recurses | | 20,000 levels: 500 after 6 s |

  This breaks invariant 4.
- **Quadratic slowdown:** `String()` recursion takes 50 levels 0.35 s, 100 levels 0.78 s, 200 levels 2.3 s, 300 levels 4.7 s. Natively, depth 3000 takes 0.3 s.
- **Cause:** `DefaultMaxNest = 10000` is calibrated for linux/amd64's 1 GB goroutine stack (nest.go). The wasm call stack is exhausted below 1000.
- **Fix:** set `MaxNest` to about 200 in the guest (SUSPECTED to work). That still leaves multi-second requests and refuses legitimately deep trees.

### 2.4 The budget and wall-clock limit do not bound CPU
- **Status:** DEMONSTRATED. This does not make things worse than the existing known gap, but the architect's claim that the budget closes it is false.
- **Native calls bypass the budget:**
  - `big.Int.Exp(3, 1<<24)`: 7.7 s in one native call.
  - `Exp(3, 1<<28)`: still running after 60 s.
  - `strings.Count` over 512 MB, three times: 28 s.
- **The budget is a rate limiter, not a cap.** A loop doing modest native work per iteration (`strings.Count` on 128 KB) ran past 60 s with no stop.
- **The 10 s context deadline never fires for CPU-bound code.** Wasm Go has no preemption, so the timer never runs. The deadline only helps when goroutines block.
- **Runaway instances keep burning after the client disconnects:**
  - one Spin process sat at 2.1 GB RSS and 110 % CPU;
  - it ignored SIGTERM, because graceful shutdown waits for in-flight requests, and needed `kill -9`.
- Host-level epoch or fuel deadlines remain mandatory.

### 2.5 Many small allocations exhaust memory and trap
- **Status:** DEMONSTRATED. MITIGABLE only at the host level.
- **Evidence:** a linked list of `&node{}` objects ran for 58 s, then Go threw `runtime.throw` in `mcache.refill` (out of memory), giving an empty 500.
- `MaxMemory` does stop large allocations, and it was better than the architect claimed:
  - `make([]byte, 3<<30)`, `strings.Repeat("x", 3<<30)` and 16 rounds of 64 MB `bytes.Repeat` all got a structured "memory quota exceeded".
- A map-insert bomb was still running at 60 s.
- Goroutine bombs are capped (`MaxGoroutines`).

### 2.6 Density
- **Status:** DEMONSTRATED.
- **Snapshot build in Spin (32-core host):**

  | Concurrency | RSS | p50 latency |
  |---|---|---|
  | 1 | +49 MB | 166 ms |
  | 32 | +41 MB per request, 1.6 GB peak | 1.09 s |

- **My 42 MB v0 build on the same host:**

  | Concurrency | RSS | p50 latency |
  |---|---|---|
  | 1 | +12 MB | 52 ms |
  | 32 | about +9 MB per request | 577 ms |

- So the v2 build costs about 4x the memory and 2–3x the latency. The component is 125.6 MB, and its AOT compile takes about 7 s.

### 2.7 WASI @0.2.12
- **Status:** largely resolved, now SUSPECTED and low risk.
- The architect's composed build still imports cli, clock and random `@0.2.12` from the host.
- Wasmtime 38 (which ships `@0.2.6`) ran a `@0.2.12` component through semver matching, so wasmtime-based hosts should be fine.

### 2.8 Maturity
- **Status:** DEMONSTRATED facts; the risk itself is MITIGABLE by pinning or vendoring.
- yaegi v2.0.1 was released 2026-11-27, yesterday, and is labelled experimental.
- It needs a fork for wasip1 stdtypes.
- Found within an hour of probing: the Eval import bug, the script-mode GoPanic gap, and a `MaxNest` default that is wrong for wasm.
- Plus componentize-go 0.5.x, and the Wizer pipeline described in 2.2.

## 3. Where the architect and I differ
- **Egress through wasi:http:** agree. It resolves my Round 1 #6. I confirmed default-deny; I did not re-test allow-listed hosts.
- **KV for user code unsolved:** agree for v2's `Session` (stdlib-only imports), but it is MITIGABLE without a fork. The guest's RoundTripper can map a reserved URL such as `http://kv.sandbox/<key>` to guard-io KV calls. In v0.16 it was trivial (`interp.Exports`).
- **Rust 1.100 guards fail to compose:** consistent with my results (Rust 1.95 guards compose with both the stock and componentize-go adapters). I did not test 1.100; plausible, and pinning already exists.
- **"Budget closes the CPU gap":** disagree; see 2.4.
- **"Infinite recursion -> structured":** true for direct recursion, false through native callbacks; see 2.3.
- **"Native allocations can trap":** partly true. Large ones are caught; many small ones trap (2.5).

## 4. Updated verdict: FEASIBLE WITH CAVEATS

v2 removes most of my Round 1 fidelity and safety objections. Security invariants 1–3 still rest on guard-io and hold. Invariant 4 has demonstrated holes (2.3, 2.5), and resource limits must stay at the host level.

**A technical design should proceed** on these conditions:
1. Pin yaegi v2, componentize-go, Go and Rust, and vendor them.
2. Set `MaxNest` to about 200, and add smoke tests for native-callback recursion, Stringer/JSON recursion and small-allocation bombs.
3. Either reseed runtime randomness after the snapshot (and test that it differs across requests), or ship without Wizer and accept about 550 ms per request.
4. Fix or work around the Eval import-alias bug and the script-mode GoPanic reporting.
5. Require a host epoch/fuel deadline and a memory cap; do not market the budget as a CPU limit.
6. Choose a KV surface (reserved URL or fork).
7. Budget for about 45 MB RSS per concurrent request.
