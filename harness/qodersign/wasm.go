package qodersign

import (
	_ "embed"

	"ceraa/internal/gzembed"
)

// The module ships gzipped to keep the binary small and is decompressed once
// at startup, so a first sign never waits on a lazy read.
//
//go:embed qoder-auth-wasm.wasm.gz
var wasmGz []byte

// wasmBytes is the wasm-bindgen module, ready at startup.
var wasmBytes = gzembed.Decompress(wasmGz)

// importModule is the wasm-bindgen import namespace embedded in the module.
// The name must match byte for byte or instantiation fails on a missing
// import rather than on anything informative.
const importModule = "./qoder_auth_wasm_bg.js"
