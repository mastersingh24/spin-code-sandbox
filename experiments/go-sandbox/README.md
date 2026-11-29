# Go sandbox prototype

Prototype for the Go sandbox described in [docs/design/go-sandbox.md](../../docs/design/go-sandbox.md). It is **not wired into `spin.toml` or CI**. It's the evidence behind the design: the guest source, the patches it needs, the pre-init tool, and the benchmark and differential-test harnesses.

The guest embeds the [yaegi v2](https://github.com/traefik/yaegi) interpreter (v2.0.1 plus the patches below). It's built with mainline Go 1.27.4 and componentize-go 0.5.4, pre-initialized with Wizer so every instance starts from a fully built interpreter session, and composed with the **unchanged** `crates/guard` and `crates/guard-io` using `compose/compose-go.wac`.

## Layout

| Path | What |
|---|---|
| `guest/` | Go guest source. `export_sandbox_guard_executor/` holds the executor: session hand-off, nesting/declaration pre-scan, limits, reseed, exit handling, KV host package, errno texts. `wasihttpc/` is the vendored `wasi:http` client, with the redirect/authority fix and in-process loopback routing. The `wasi_*`, `fermyon_*` and `sandbox_*` dirs are generated bindings |
| `patches/yaegi/` | Fork patches against yaegi v2.0.1: **P1** wasip1 platform data, **P2–P4** Session (aliased imports, host packages, `Machine()` for `MaxNest`), **P6** JSON max depth, **P8** Session package `main`, **P9** `Options.Exit` |
| `patches/go/` + `go-overlay/` | Go 1.27.4 `syscall/fs_wasip1.go` change, applied with `go build -overlay` to the guest only: paths outside every preopen fail with `ENOENT` (`EROFS` for creates) without calling the host |
| `tools/go-preinit/` | Wizer pre-init tool (`wasmtime-wizer` 48.0.10, builds with Rust 1.95). Builds the template session in `wizer_init`, renames `_initialize` to `wizer_resume` |
| `scripts/` | `build.sh` (the full pipeline) and `mergedata.py` (data-segment merge) |
| `compose/` | `compose-go.wac`, same shape as `crates/guard/compose.wac` |
| `bench/` | `bench.py` (latency, throughput, memory), `startup.py`, `churn.py` (garbage-heavy concurrency), `difftest.py` (differential test against native Go), `one.py`, and raw results |
| `reviews/` | Round-by-round feasibility and review reports referenced from the design doc's review history |

## Rebuilding

`scripts/build.sh` records the exact pipeline but still uses the scratch paths it ran from. To rebuild:

1. Get yaegi v2.0.1 and apply `patches/yaegi/P1…P9` in order. Regenerate the stdtypes data with `go run ./cmd/stdexport` (P1 adds the `wasip1/wasm` platform; the generated `.gz` files aren't committed). Point the `replace` in `guest/go.mod` at it.
2. Point `go-overlay` at your Go 1.27.4 `src/syscall/fs_wasip1.go` (see `patches/go/`).
3. Build `tools/go-preinit` (`cargo build --release`), and the guards from this repo (`cargo build --release --target wasm32-wasip2 -p guard-io -p guard`).
4. Run the steps in `scripts/build.sh` with your paths. You need `wasm-tools`, `wac`, and the wasmtime v46 preview1 reactor adapter.

## Results (one 32-core host, Spin 4.3)

| | TS | Python | Go (prototype) |
|---|---|---|---|
| hello p50 | 7 ms | 12 ms | 9–11 ms |
| fib(27) | 147 ms | 77 ms | 136–151 ms |
| JSON round-trip, 10k records | 36 ms | 109 ms | 252–266 ms |
| 32 concurrent, req/s | 749 | 616 | 640–780 |
| MB per in-flight request | 9–14 | 9–12 | 14–22 |

[kode-gopher](https://github.com/gke-demos/kode-gopher)'s 32-program differential corpus (`experiments/yaegi-poc/testdata/diff`) passes 32/32 through Spin:

```bash
python3 bench/difftest.py <spin> <go-sandbox.wasm> <kode-gopher>/experiments/yaegi-poc/testdata/diff
```
