//! go-preinit (spike): Wizer pre-initialization of the go-sandbox core module
//! with wasmtime-wizer 48.0.x, buildable with Rust 1.95.
//!
//! usage: go-preinit IN.wasm OUT.wasm
//!
//! - WASI p1 is provided by wasmtime-wasi; componentize-go's extra adapter
//!   import `adapter_monotonic_clock_set_paused` is a no-op (it is only
//!   called from cabi_realloc, never during init);
//! - every other import (component imports: KV, wasi:http, executor
//!   resource intrinsics) traps if called: init never calls them;
//! - init function `wizer_init` (no-op), after the automatic `_initialize`;
//!   `_initialize` is renamed to `wizer_resume` in the output.

use anyhow::Context;
use wasmtime::{Config, Engine, Linker, Store};
use wasmtime_wasi::p1::WasiP1Ctx;
use wasmtime_wasi::WasiCtxBuilder;
use wasmtime_wizer::Wizer;

#[tokio::main(flavor = "current_thread")]
async fn main() -> anyhow::Result<()> {
    let args: Vec<String> = std::env::args().collect();
    anyhow::ensure!(args.len() == 3, "usage: go-preinit IN.wasm OUT.wasm");
    let wasm = std::fs::read(&args[1]).context("read input")?;

    let mut config = Config::new();
    config.async_support(true);
    let engine = Engine::new(&config)?;
    // Empty environment and no args: nothing from the build host lands in the snapshot.
    let wasi = WasiCtxBuilder::new().inherit_stdout().inherit_stderr().build_p1();
    let mut store: Store<WasiP1Ctx> = Store::new(&engine, wasi);

    let mut wizer = Wizer::new();
    wizer.init_func("wizer_init").func_rename("_initialize", "wizer_resume");

    let out = wizer
        .run(&mut store, &wasm, async |store, module| {
            let mut linker: Linker<WasiP1Ctx> = Linker::new(store.engine());
            wasmtime_wasi::p1::add_to_linker_async(&mut linker, |cx| cx)?;
            linker.func_wrap("wasi_snapshot_preview1", "adapter_monotonic_clock_set_paused", |_: i32| {})?;
            linker.define_unknown_imports_as_traps(module)?;
            linker.instantiate_async(store, module).await
        })
        .await?;
    std::fs::write(&args[2], out).context("write output")?;
    Ok(())
}
