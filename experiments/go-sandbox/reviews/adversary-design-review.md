# Adversarial review of `docs/design/go-sandbox.md`

Spot checks ran against the architect's latest build: `spinapp-w/go-sandbox.wasm`, built 13:30, sha256 `545ec03b…`. I copied it to `adversary/r3/app/` and ran it under Spin 4.3 with `--max-instance-memory 536870912` (the 512 MiB the design recommends). I also diffed the fork against pristine yaegi v2.0.1 and checked the toolchain pins. Probe programs are in `adversary/r3/progs/` (generator: `adversary/r3/gen.py`).

**Process hygiene.** None of my Spin processes are running (checked with `pgrep -x spin`, ports 3917–3920). I stopped the R2 runaways earlier with `kill -9`, and the R3 instance after testing.

## Round 2 conditions: status

| R2 condition | Status | Evidence |
|---|---|---|
| `MaxNest` about 200 | **Met** | `String()` recursion at depth 1000 now returns structured "stack overflow" (3.0 s); before it was an empty 500 |
| Reseed randomness after the snapshot | **Met** | Two requests gave different math/rand, map order and maphash. The linknamed layouts (`runtime.globalRand`, `chacha8rand.State`, `runtime.mutex`) match the Go 1.27.4 source |
| Eval import-alias bug | **Met** | `math/rand/v2` works |
| Script-mode goroutine panic | **Met** | `error` is set |
| `os.Args` leak | **Met** | `[main]` |
| Restricted refusals return 400 | **Met** | unsafe, syscall and `reflect.NewAt` all give 400 `compile_error` |
| Budget not marketed as a CPU limit | **Met** | §6 |
| Host deadline required | **Met** | §6.2. Spin `--help` confirms `--request-timeout` "only affects WASIp3", and reuse defaults to 1 for WASIp2 |
| KV surface chosen | **Met** | P3 implemented |
| Pinning | **Partly met** | Finding 3 |

## Findings, ranked

### 1. MUST-FIX: user source or ordinary data can still trap the instance through native recursion (§5.8, §6.3, §8 invariant 4, §9 smoke)

`MaxNest` only counts native-to-VM re-entries. Native code that recurses on its own still uses the wasm call stack, and no limit applies.

| Input | Size / depth | Result |
|---|---|---|
| Nested parentheses in the user's **source** | 2000 levels (about 4 KB) | **empty 500 in 34 ms** |
| Nested parentheses in source | 1000 levels | OK |
| Nested `[]` types | 20,000 levels | 500 |
| Nested `{}` blocks | 20,000 levels | 500 |
| `json.Unmarshal` of nested arrays | 3000 levels | **500 after 35 s** |
| `json.Unmarshal` of nested arrays | 6000 levels | 500 in 0.2 s |
| `json.Unmarshal` of nested arrays | 1000 levels | OK, but takes **10 s** |

- For the source cases, the trace shows `go/parser.parseOperand/parsePrimaryExpr…` ending in `call stack exhausted`. That is the guest's own `decls()` parse in §5.2 step 1, before yaegi's limits are in force.
- The JSON depths are well inside encoding/json's own 10,000 limit.
- go/parser's own nesting limit is 100,000, far beyond what the wasm stack can take.
- Fixes:
  - **Before any parsing**, run a cheap token scan that caps bracket and paren nesting (for example at 500) and returns `compile_error`.
  - Document data-nesting depth as a residual trap, or find a way to raise the wasm max stack.
  - Add smoke gates for nested source (400 at 2000) and for JSON depth.
- §8's claim "maps every error that ordinary or buggy code can cause" is overstated until this is fixed.

### 2. MUST-FIX: `MaxMemory` (1 GiB) is above the recommended 512 MiB host cap, so large allocations now trap (§3.4, §6.1, §6.2)

With the cap set as recommended, each of these returned **an empty 500**:
- `make([]byte, 600<<20)`;
- `strings.Repeat("x", 700<<20)`;
- 12 × 40 MB live slices.

`smallallocs` ended in a 500 after 5.2 s. The next request was fine.

The structured "memory quota exceeded" that §3.4 and §6.1 advertise can therefore never fire under the recommended deployment. Fix: set `MaxMemory` comfortably below cap minus the snapshot baseline (about 256 MiB at a 512 MiB cap), derive it from one constant, and add a smoke gate run under the cap.

Also, `--max-instance-memory` takes **bytes**. `512MiB` is rejected ("invalid digit found in string"), so §6.2 and the tests/limits script must use `536870912`.

### 3. MUST-FIX: the Wizer tool cannot be built with the pinned Rust 1.95 (§7.1, §7.3, §9)

- §7.1 pins wasmtime 51.0.0 for wizer, and §7.3 builds `crates/go-preinit` on `wasmtime-wizer` as a workspace member. But **wasmtime-wizer 50.x–51.x declares `rust_version = 1.97.0`** (49.x: 1.96; 48.0.x: 1.95, per crates.io).
- `cargo install wasmtime-cli@51.0.0` under 1.95 fails with "requires rustc 1.97.0" (I hit this in R1).
- Choose one:
  - pin `wasmtime-wizer` 48.0.x and re-spike the snapshot with it;
  - give `go-preinit` its own workspace or toolchain file, outside the guards' 1.95 pin.
- Also keep it out of the default `cargo test --workspace --locked` (README and CI). Otherwise every unit-test run compiles all of wasmtime, adding minutes of CI.

### 4. SHOULD-FIX: §13 Q5's "move the sandboxes to WASIp3" would quietly break invariant 3

Spin's help text says WASIp3 defaults to `--max-instance-reuse-count 128` and concurrent reuse 16. Instances would then carry guest state (globals, and the guard-io context or stdio buffers) across requests. Any WASIp3 move must pin both counts to 1, with a cross-request leak smoke test. Say so in §6.2 and §13.

### 5. SHOULD-FIX: KV surface cost and the shared-store scan (§5.6, §3.4)

- Each `kv.*` call opens and drops a store. 2000 `Set` calls took **16.5 s** (about 8 ms each). Cache one store per run.
- `kv.Keys()` maps to guard-io `get_keys`, which **scans the whole shared store across tenants** and filters by prefix (the `TODO` in `crates/guard-io/src/kv.rs`). The TS and Python sandboxes already expose the same surface, so this is not new, but it is an O(all tenants' keys) memory and DoS lever. Either note it or defer `Keys()`.
- **Security of P3: no hole found.**
  - The patch only resolves paths that have *both* registered host source and a native table, and only `spin/kv` is registered.
  - Importing the guest's own packages (`wit_component/fermyon_spin_key_value`, `wasihttpc`, the yaegi `vm`, `go.bytecodealliance.org/pkg/wit/runtime`, `export_sandbox_guard_executor`) is refused with "can only import packages of the standard library".
  - Reflection over `kv.Get` exposes only the function value.
  - No policy lives in the guest.
- Minor: P2 silences *every* "imported and not used" soft error, so unused imports become legal. That is more lenient than gc; document it.

### 6. SHOULD-FIX: the cost of nested runs is a cheap CPU lever (§5.8)

- At the cap, one request burns about 3 s, and a 1000-deep JSON decode takes 10 s, with nothing to stop it in the component.
- Combined with finding 1, recommend `MaxNest` 100 (as §5.8 already floats) unless real workloads need more.
- Note it in the capacity section.

### 7. SHOULD-FIX: patch-release lag and AOT fallback (§7.1)

- Go is pinned to exactly 1.27.4 because yaegi's AOT copies must match. Go security patches to stdlib code that user programs run natively (net/http, encoding/*, crypto) then wait on regenerated AOT data, and `StaleAOTFallback` silently switches to VM mode.
- Add a CI assertion that AOT mode is active, and a documented patch-bump procedure.

### 8. SHOULD-FIX: repo changes missing from §9

- `templates/sandbox-app` (the multi-sandbox template wires ts and py)
- `scripts/update-template-refs.sh` (it loops `ts-sandbox py-sandbox bundler` to pin digests)
- `examples/ai-code-executor` (`py_interpreter_url`, `Interpreter.python`, allowed hosts), if Go is to be offered to agents
- `SECURITY.md` (component list)
- `RELEASES.md`
- `sdk/README.md` and the SDK test fixtures (`interpreter-tool.json`, `tools.test.ts`)
- the `.gitignore` entry for `go-sandbox/build`

### 9. SHOULD-FIX: smoke gaps beyond findings 1–2 (§9)

Missing gates:
- source nesting;
- JSON nesting;
- an allocation between `MaxMemory` and the host cap, run under the cap;
- KV `Keys` and `Delete` isolation, not just get/set;
- a handler request carrying a forbidden `Host` header (should fail cleanly);
- an assertion that a pristine snapshot holds no request data (for example a known global unchanged).

Put `tests/limits/` in CI, not just documented.

### 10. Low risk, recorded

- **Monotonic-clock baseline across machines** (dropped from the design; it was architect R1 risk 1). I read the Go 1.27 `time.Now` source: a frozen `startNano` only shifts the monotonic reading, timers use `nanotime()` directly, and differences stay correct. Low risk. Still worth one test of resuming the snapshot on a host booted after the build.
- **Unseeded state** is limited to `hashkey` and per-map seeds of maps created during init. This is within one instance, so there is no cross-tenant effect.

## Factual checks

| Claim | Verdict |
|---|---|
| `--request-timeout` only affects WASIp3 | correct (Spin help) |
| WASIp2 reuse defaults to 1 and higher values have no effect | correct |
| Rust 1.100 guards fail to compose | not re-tested; consistent with my 1.95 results |
| Composed imports pass `COMPOSED` unchanged | consistent with my check-imports run in R1 |
| `512MiB` flag syntax | **wrong** (finding 2) |
| wizer on wasmtime 51 under Rust 1.95 | **not buildable** (finding 3) |
| §8 "every error that ordinary or buggy code can cause" | **overstated** (finding 1) |

## Verdict

**Sound to build from once findings 1–3 are fixed.** All three are cheap: a nesting pre-scan plus documentation, one constant, and a toolchain pin.

The security argument (§8) holds. I found no way through P3, the reseed or the transport to anything that guard-io does not mediate, and no policy lives in guest memory.

Milestone M1 (the no-snapshot guest) can start now. M2 should not start until finding 3 is resolved.
