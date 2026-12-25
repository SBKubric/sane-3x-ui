#!/bin/sh
set -eu

here=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
root=$(CDPATH= cd -- "$here/../../.." && pwd)
: "${TMPDIR:?Set TMPDIR to private scratch}"
: "${GOCACHE:?Set GOCACHE to the offline Go build cache}"
scratch=$(mktemp -d "${TMPDIR%/}/descriptor-handoff.XXXXXXXX")
trap 'rm -rf -- "$scratch"' 0
trap 'exit 1' HUP INT TERM

export GO111MODULE=on GOENV=off GOFLAGS='' GOWORK=off GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local GOMAXPROCS=2 CGO_ENABLED=1
export TMPDIR="$scratch/tmp" GOTMPDIR="$scratch/tmp" GOPATH="$scratch/gopath" GOMODCACHE="$scratch/modcache"
export GOTELEMETRYDIR="$scratch/telemetry" HANDOFF_CONTRACTS_V1="$root/fleet/contracts/v1"
module="$scratch/src"
mkdir -p "$TMPDIR" "$module/fleet/internal/descriptorhandoff"
for pkg in fleet/internal/feed managed/profile; do
    mkdir -p "$module/$pkg"
    for src in "$root/$pkg/"*.go; do
        case "$src" in
            *_test.go) continue ;;
        esac
        cp "$src" "$module/$pkg/"
    done
done
cp "$here/"*_test.go "$module/fleet/internal/descriptorhandoff/"
printf 'module example.invalid/descriptor-handoff\n\ngo 1.26.2\n' > "$module/go.mod"

cd "$module"
go test -tags=fleet_descriptor_handoff -race -p 1 -count=1 -v ./...
go vet -tags=fleet_descriptor_handoff -p 1 ./...
