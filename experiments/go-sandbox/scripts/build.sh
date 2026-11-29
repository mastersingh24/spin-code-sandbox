#!/usr/bin/env bash
# Round-2 build (from pipeline-c.sh): build the yaegi guest core module from
# guestd (yaegi fork at /tmp/go-sandbox-eval/fix/yaegi-fork = v2.0.1 + P1-P6
# + P8/P9, see go.mod replace) with the Go overlay go-overlay/overlay.json
# (syscall/fs_wasip1.go: paths outside every preopen fail with ENOENT/EROFS
# without calling the host), pre-initialize it with go-preinit
# (wasmtime-wizer 48.0.10, Rust 1.95), merge data segments, componentize and
# compose with the UNMODIFIED guard and guard-io (target195: built by the
# architect from the unmodified worktree, the same binaries as go-q1b).
set -euo pipefail
A=/tmp/go-sandbox-eval/architect
F=/tmp/go-sandbox-eval/fix
W=$A/bin
T=$A/target195/wasm32-wasip2/release
cd "$F/guestd"
GOOS=wasip1 GOARCH=wasm GOTOOLCHAIN=local $A/bin/go127 build -overlay "$F/go-overlay/overlay.json" -buildmode=c-shared -ldflags=-checklinkname=0 -o core-reactor.wasm .
$A/go-preinit/target/release/go-preinit core-reactor.wasm core-preinit.wasm
python3 -I $A/scripts/mergedata.py core-preinit.wasm core-preinit-m.wasm 4096 drop-passive
$W/wasm-tools validate core-preinit-m.wasm
$W/wasm-tools component embed wit --world go-executor core-preinit-m.wasm -o core-preinit-embed.wasm
$W/wasm-tools component new core-preinit-embed.wasm --adapt wasi_snapshot_preview1=$A/dl-adapter-v46/reactor.wasm -o yguest-preinit.wasm
mkdir -p $F/out
$W/wac compose -d guard:io=$T/guard_io.wasm -d go-sandbox:sandbox=yguest-preinit.wasm -d guard:front=$T/guard.wasm -o $F/out/go-q1d.wasm $A/compose/compose-go.wac
ls -la yguest-preinit.wasm $F/out/go-q1d.wasm
