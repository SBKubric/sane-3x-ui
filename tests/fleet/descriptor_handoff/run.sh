#!/bin/sh
set -eu

: "${TMPDIR:?Set TMPDIR to private scratch}"
: "${GOCACHE:?Set GOCACHE to the offline Go build cache}"
case "$TMPDIR" in
    /*) ;;
    *) printf '%s\n' 'TMPDIR must be an absolute path' >&2; exit 2 ;;
esac
case "$GOCACHE" in
    /*) ;;
    *) printf '%s\n' 'GOCACHE must be an absolute path' >&2; exit 2 ;;
esac
here=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
root=$(CDPATH= cd -- "$here/../../.." && pwd)
scratch=$(mktemp -d "${TMPDIR%/}/descriptor-handoff.XXXXXXXX")
trap 'rm -rf -- "$scratch"' 0
trap 'exit 1' HUP INT TERM

export GO111MODULE=on GOENV=off GOFLAGS='' GOWORK=off GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local GOMAXPROCS=2 CGO_ENABLED=1
export TMPDIR="$scratch/tmp" GOTMPDIR="$scratch/tmp" GOPATH="$scratch/gopath" GOMODCACHE="$scratch/modcache"
# Keep Go's telemetry mode and counters isolated from the user's configuration.
export XDG_CONFIG_HOME="$scratch/config" TEST_TELEMETRY_DIR="$scratch/telemetry"
export HANDOFF_CONTRACTS_V1="$root/fleet/contracts/v1"
module="$scratch/src"
mkdir -p "$TMPDIR" "$module/internal/descriptorhandoff"
for pkg in fleet/internal/accounting fleet/internal/feed fleet/internal/feed/delivery fleet/internal/feed/delivery/vlesslist fleet/internal/feed/handoff fleet/internal/control/profileack managed/profile; do
    dest="$module/${pkg#fleet/}"
    mkdir -p "$dest"
    for src in "$root/$pkg/"*.go; do
        case "$src" in
            *_test.go) continue ;;
        esac
        cp "$src" "$dest/"
    done
done
cp "$here/"*_test.go "$module/internal/descriptorhandoff/"
awk '$1 == "module" || $1 == "go"' "$root/fleet/go.mod" > "$module/go.mod"

cd "$module"
go test -tags=fleet_descriptor_handoff -race -p 1 -count=1 -v ./...
go vet -tags=fleet_descriptor_handoff -p 1 ./...
