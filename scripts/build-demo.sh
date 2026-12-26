#!/bin/sh
# Builds the browser demo into dist-demo/.
set -eu
cd "$(dirname "$0")/.."
rm -rf dist-demo
mkdir -p dist-demo/dashboard/static
GOOS=js GOARCH=wasm go build -trimpath -ldflags="-s -w" -o dist-demo/demo.wasm ./cmd/demo
# Compressed here and unpacked by demo.js, because the host serves WebAssembly uncompressed.
gzip -9n dist-demo/demo.wasm
mv dist-demo/demo.wasm.gz dist-demo/demo.bin
cp "$(go env GOROOT)/lib/wasm/wasm_exec.js" web/index.html web/demo.js web/og.png dist-demo/
cp internal/dashboard/ui/static/app.css dist-demo/dashboard/static/
cp api/openapi.yaml dist-demo/
