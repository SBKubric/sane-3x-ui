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

here=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)
root=$(CDPATH= cd -- "$here/../../.." && pwd -P)

has_sources() {
    pkg=$1
    dir=$(CDPATH= cd -- "$root/$pkg" 2>/dev/null && pwd -P) || return 1
    # A joint export may not refer back to a live peer checkout by symlink.
    [ "$dir" = "$root/$pkg" ] || return 1
    found=0
    for src in "$dir/"*.go; do
        case "$src" in *_test.go) continue ;; esac
        [ ! -L "$src" ] || return 1
        [ -f "$src" ] && [ -r "$src" ] && found=1
    done
    [ "$found" -eq 1 ]
}

missing=0
# pgrepo is a completeness check on the joint source export only. This
# loopback harness uses no SQL, DB driver, or code from that package.
for pkg in fleet/internal/control/enrollment fleet/internal/control/enrollment/pgrepo \
           fleet/internal/control/heartbeat fleet/internal/control/neutralserver managed/neutral; do
    if ! has_sources "$pkg"; then
        printf 'neutral_handoff: missing or nonlocal production Go sources: %s\n' "$pkg" >&2
        missing=1
    fi
done
if [ "$missing" -ne 0 ]; then
    printf '%s\n' 'neutral_handoff: use the combined source export; no tests ran' >&2
    exit 2
fi
[ -f "$root/fleet/go.mod" ] && [ ! -L "$root/fleet/go.mod" ] || {
    printf '%s\n' 'neutral_handoff: missing or nonlocal fleet/go.mod' >&2
    exit 2
}

scratch=$(mktemp -d "${TMPDIR%/}/neutral-handoff.XXXXXXXX")
trap 'rm -rf -- "$scratch"' 0
trap 'exit 1' HUP INT TERM

export GO111MODULE=on GOENV=off GOFLAGS='' GOWORK=off GOPROXY=off GONOPROXY=none GOPRIVATE='' GOSUMDB=off GONOSUMDB='*' GOVCS='*:off' GOAUTH=off GOTOOLCHAIN=local GOMAXPROCS=2 CGO_ENABLED=1
export TMPDIR="$scratch/tmp" GOTMPDIR="$scratch/tmp" GOPATH="$scratch/gopath" GOMODCACHE="$scratch/modcache"
export XDG_CONFIG_HOME="$scratch/config" TEST_TELEMETRY_DIR="$scratch/telemetry"
module="$scratch/src"
mkdir -p "$TMPDIR" "$module/internal/neutralhandoff"

copy_package() {
    dest="$module/$2"
    mkdir -p "$dest"
    for src in "$root/$1/"*.go; do
        case "$src" in *_test.go) continue ;; esac
        cp "$src" "$dest/"
    done
}
copy_package fleet/internal/control/enrollment internal/control/enrollment
copy_package fleet/internal/control/heartbeat internal/control/heartbeat
copy_package fleet/internal/control/neutralserver internal/control/neutralserver
copy_package managed/neutral internal/localneutral
cp "$here/handoff_test.go" "$here/fixture_test.go" "$module/internal/neutralhandoff/"
awk '$1 == "module" { m++; print } $1 == "go" { g++; print } END { if (m != 1 || g != 1) exit 2 }' \
    "$root/fleet/go.mod" > "$module/go.mod"

cd "$module"
go test -mod=readonly -tags=fleet_neutral_handoff -race -p 1 -count=1 -timeout=90s -v ./...
go vet -p 1 -mod=readonly -tags=fleet_neutral_handoff ./...
