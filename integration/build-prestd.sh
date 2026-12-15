#!/usr/bin/env bash
# Builds prestd once per integration stack, so every prestd service runs the
# same binary instead of compiling it with `go run` on its own.
#
# PRESTD_OUT        directory that receives the binary (required)
# PRESTD_PLUGINS=1  also build lib/hello.so and lib/middlewares/hello.so
#
# -buildvcs=false: the container runs as root over a checkout owned by another
# user, so git refuses the VCS stamp and `go build` would fail.
set -euo pipefail
export PATH="/usr/local/go/bin:/go/bin:${PATH}"

: "${PRESTD_OUT:?PRESTD_OUT must name the output directory}"

MOD_FLAGS=()
if [ -d ./vendor ]; then
    MOD_FLAGS=(-mod=vendor)
else
    echo -e "\n\n.:: GOLANG: DOWNLOAD MODULES"
    go mod download
fi

echo -e "\n\n.:: PRESTD: BUILD BINARY"
mkdir -p "$PRESTD_OUT"
go build "${MOD_FLAGS[@]}" -buildvcs=false -o "$PRESTD_OUT/prestd" ./cmd/prestd

if [ "${PRESTD_PLUGINS:-0}" = "1" ]; then
    echo -e "\n\n.:: PRESTD: PLUGIN BUILD"
    # Built with flags that differ from the binary's; the plugins suite
    # expects this one to fail to load (404).
    go build "${MOD_FLAGS[@]}" -buildvcs=false -buildmode=plugin -trimpath -ldflags "-s -w" \
        -o ./lib/hello.so ./lib/src/hello.go
    # Must share the binary's toolchain and compile flags, or Go refuses to
    # load it. Never add -trimpath here without adding it to the binary too.
    mkdir -p ./lib/middlewares
    go build "${MOD_FLAGS[@]}" -buildvcs=false -buildmode=plugin \
        -o ./lib/middlewares/hello.so ./lib/src/middlewares/hello.go
fi
