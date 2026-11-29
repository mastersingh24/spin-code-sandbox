package export_sandbox_guard_executor

// Reseeds the Go runtime's random state after a Wizer snapshot is restored.
// The snapshot freezes runtime.globalRand and the M's chacha8 state, so
// math/rand, map iteration order and hash/maphash seeds would be identical
// in every request. randinit cannot run twice, so this re-keys globalRand
// with fresh entropy (crypto/rand -> wasi:random) and re-derives the M state
// with mrandinit, as when the M was created.
//
// SPIKE: mirrors runtime layouts of Go 1.27 (runtime.mutex without lock
// ranking, internal/chacha8rand.State); a build-time test must check them.

import (
	"crypto/rand"
	"unsafe"
)

type chachaState struct {
	buf     [32]uint64
	seed    [4]uint64
	i, n, c uint32
}

type globalRandT struct {
	lock  struct{ key uintptr }
	seed  [32]byte
	state chachaState
	init  bool
}

//go:linkname runtimeGlobalRand runtime.globalRand
var runtimeGlobalRand globalRandT

//go:linkname chachaInit internal/chacha8rand.(*State).Init
func chachaInit(s *chachaState, seed [32]byte)

//go:linkname acquirem runtime.acquirem
func acquirem() unsafe.Pointer

//go:linkname releasem runtime.releasem
func releasem(mp unsafe.Pointer)

//go:linkname mrandinit runtime.mrandinit
func mrandinit(mp unsafe.Pointer)

func reseedRuntime() {
	var seed [32]byte
	if _, err := rand.Read(seed[:]); err != nil {
		panic(err)
	}
	chachaInit(&runtimeGlobalRand.state, seed)
	mp := acquirem()
	mrandinit(mp)
	releasem(mp)
}
