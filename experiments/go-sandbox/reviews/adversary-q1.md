# Adversary: attack on the Q1 build (pristine-session snapshot, GC off)

## Setup

| Build | Source | sha256 prefix | Copied to |
|---|---|---|---|
| Q1 | `architect/q1/out/go-q1.wasm` | `f31d7a86…` | `adversary/q1/app-q1/` |
| pre-Q1 (R3) | the R3 copy | `545ec03b…` | `adversary/q1/app-pre/` |

- Both ran under Spin 4.3 with `--max-instance-memory 536870912`, Q1 on port 3931 and pre-Q1 on 3932.
- Probes: `adversary/q1/progs/` (generator `adversary/q1/gen.py`). Interleaving harness: `adversary/q1/mix.py`.
- All my Spin processes are stopped.

## 1. Cross-request and cross-tenant leakage: none found (DEMONSTRATED negative)

- **Sequential A then B:**
  - Tenant A changed `http.DefaultClient.Timeout`, `DefaultTransport` and `DefaultClient.Transport`, `log.SetPrefix`/`SetFlags`, `os.Setenv`, `flag.String`, `os.Args`, and declared a global `Leak`.
  - Tenant B then saw defaults everywhere: timeout 0, `*wasihttpc.Transport`, empty log prefix, empty env, `args [main]`, no flag, and "undefined: Leak" (400).
  - Assigning `time.Local` is refused at load ("assigning the host variable time.Local is not allowed").
- **Concurrent:** 180 requests at 32-way concurrency mixed:
  - A: mutate, KV set, egress allow-listed;
  - B: observe, KV under another id, KV with `kvEnabled` off, egress with no `allowedHosts`, read A's global.

  **0 leaks.** B never saw A's KV value, never got egress, and never saw A's mutations.
- **KV:** `kvEnabled` off is denied; B sees `""` and `keys=[]`; A sees only its own key. sandboxId and the egress policy still come only from guard-io.
- **Why it holds:** each request is a fresh instance made from an immutable snapshot (WASIp2 reuse is 1). If an instance were ever reused, `templateSession` is nil and the code falls back to `newSession()`, so a session is never shared.

## 2. Fixed hash seed: low risk (SUSPECTED)

- yaegi's preinit maps carry seeds that are fixed and readable from the public wasm. Flooding them could inflate load time.
- But load time is already unbounded without any flooding: **60,000 top-level `var`s (1.1 MB of source) take 119 s on both Q1 and pre-Q1.**

  | Top-level vars | Time |
  |---|---|
  | 5k | 0.95 s |
  | 10k | 3.4 s |
  | 20k | 13 s |
  | 60k | 119 s |

  Growth is quadratic in eval mode. The native yaegi v2 CLI in file mode takes 0.8 s for 20k.
- The host's `LoadTimeout` (30 s) did not stop it.
- This is a pre-existing CPU lever, not a Q1 regression (SHOULD-FIX: cap top-level declarations or enforce a load deadline).
- **Nothing tenant-visible is deterministic:** user map order and std-map (`unicode.Scripts`) iteration order vary across requests.

## 3. GC off with a 384 MiB soft limit: MUST-FIX (DEMONSTRATED)

| Program | Concurrency | Q1 (GC off) | pre-Q1 (GC on) |
|---|---|---|---|
| json10k | 32 | +45 MB per request, p50 1.37 s | +59 MB per request, p50 2.16 s |
| churn (3M short-lived strings and maps, tiny live set) | 1 | **+370 MB per request** | +94 MB |
| churn | 8 | +370 MB per request, 5.2 GB peak | +94 MB per request, 1.2 GB peak |
| churn | 32 | **+374 MB per request, 12–14 GB peak, out-of-memory traps (empty 500) in both runs** | +94 MB per request, 3.5 GB peak, 0 traps |

- The churn traps are Go's out-of-memory throw: `runtime.throw` in `mcache.refill`, via `vm.ctx.callOutermost`. A *benign* program with a tiny live set now crashes nondeterministically under load. This regresses invariant 4.
- Likely cause: Go's memory limit is soft. Under limit pressure, the GC CPU limiter lets the heap overshoot 384 MiB into the 512 MiB hard cap.
- **With GC on** (the guest's `SPIKE_GCON` hook, i.e. `SetGCPercent(100)` per run), at 32 concurrent:

  | Program | Traps | RSS | p50 latency |
  |---|---|---|---|
  | churn | 0 | +86 MB per request | 34 s vs 29 s with GC off |
  | json10k | | +37 MB per request | 1.42 s vs 1.30 s |
  | hello | | | 0.66 s vs 0.49 s (the per-run `SetGCPercent` forces a GC over the 70 MB session) |

- **Memory quota:** on Q1 the structured "memory quota exceeded" fires (64 × 16 MB). `bigchurn` (3000 dropped 1 MB buffers) also runs fine (1.5 s). pre-Q1 traps on both, because of the old 1 GiB `MaxMemory`. So Q1's `maxMemory = cap/2` fix works.
- **Fix:** keep GC off below a much lower soft limit (the snapshot baseline plus about 128 MiB, roughly 200 MiB), or set a GC percent at pre-init so that resume does not force a GC. Then rerun churn at 32 with 0 traps as the gate. This fix is untested (SUSPECTED).

## 4. Randomness and time: OK (DEMONSTRATED)

Across 4 requests, all of these varied:
- math/rand v1 and v2;
- map order;
- std-map iteration;
- maphash;
- crypto/rand.

`time.Now` was current, and `time.Sleep(50ms)` measured 50 ms.

## 5. Regressions and new issues

- **No regressions in my spot checks:**
  - nesting pre-check returns 400 at 2000 and 50,000 levels;
  - `json.Unmarshal` at depth 3000 returns "exceeded max depth";
  - `String()` recursion at depth 1000 gives a structured stack overflow (0.9 s with `MaxNest` 100);
  - goroutine panic sets `error`;
  - stack overflow, syntax error, unsafe, goroutine bomb and hello are all correct;
  - `smallallocs` still gives a 500, the documented residual.
- **MUST-FIX before production: user code can toggle the guest's `SPIKE_*` hooks.** `Run` checks `strings.Contains(code, "SPIKE_…")`, so a comment in user code can:
  - leak heap and timing stats (`SPIKE_TIMING`);
  - write a `probe` key into the tenant's KV (`SPIKE_KV`; scoped, so not a cross-tenant leak);
  - switch encoding/json to native mode and bypass the template session (`SPIKE_JSONNATIVE`, `SPIKE_FRESHSESSION`; slower, different semantics);
  - change GC policy (`SPIKE_GCON`).

  Demonstrated with `spiketoggle.go`. Remove these or put them behind a build tag.

## Verdict

**Adopt Q1 (the pristine-session snapshot) as the default once two things change:**
1. Turn GC back on (or lower the soft limit to about 200 MiB), and gate it on churn at 32 concurrent with 0 traps and under 120 MB per request.
2. Strip the `SPIKE_*` hooks.

The snapshot design itself is sound: no cross-request or cross-tenant leakage under concurrency, and randomness and time are correct.
