#!/usr/bin/env bash
set -euo pipefail
umask 077
if [[ $# != 0 || ${FLEET_TEST_POSTGRES:-} != 1 || ${TMPDIR:-} != /* || ${GOCACHE:-} != /* ]]; then
  printf '%s\n' 'Requires FLEET_TEST_POSTGRES=1, absolute private TMPDIR and GOCACHE' >&2
  exit 2
fi
here=$(cd "$(dirname "$0")" && pwd -P)
root=$(cd "$here/../../.." && pwd -P)
for src in managed/usage/delivery/delivery.go fleet/internal/accounting/usagehttp/handler.go fleet/go.mod go.mod; do
  test -s "$root/$src" || exit 2
done
scratch=$(mktemp -d "${TMPDIR%/}/usage-handoff.XXXXXXXX")
trap 'rm -rf -- "$scratch"' EXIT
export GO111MODULE=on GOENV=off GOFLAGS='' GOWORK=off GOPROXY=off GOTOOLCHAIN=local GOMAXPROCS=2 CGO_ENABLED=1
mkdir -p "$scratch/managed" "$scratch/tmp"
export TMPDIR="$scratch/tmp" GOTMPDIR="$scratch/tmp"
mkdir -p "$scratch/fleet/internal" "$scratch/fleet/migrations"
cp "$root/fleet/go.mod" "$root/fleet/go.sum" "$scratch/fleet/"
for pkg in managed/usage managed/usage/delivery fleet/internal/accounting fleet/internal/accounting/{pgstore,usagehttp,usagewire} fleet/migrations; do
  mkdir -p "$scratch/$pkg"
  for file in "$root/$pkg"/*.go; do
    [[ $file == *_test.go ]] || cp "$file" "$scratch/$pkg/"
  done
done
for dir in e02 e07 e08; do
  mkdir "$scratch/fleet/migrations/$dir"
  cp "$root/fleet/migrations/$dir"/*.sql "$scratch/fleet/migrations/$dir/"
done
cp "$root/go.mod" "$root/go.sum" "$scratch/"
cd "$scratch/fleet"
mkdir internal/usageprobe
cp "$here/testdata/transport_test.go" internal/usageprobe/
# Keep both module identities; production sources and module files stay untouched.
go mod edit -require=github.com/coinman-dev/3ax-ui/v2@v2.0.0 -replace=github.com/coinman-dev/3ax-ui/v2=.. -require=github.com/mattn/go-sqlite3@v1.14.44
grep '^github.com/mattn/go-sqlite3 v1\.14\.44\(/go.mod\)\? h1:' ../go.sum >> go.sum
test "$(grep -c '^github.com/mattn/go-sqlite3 ' go.sum)" = 2
test "$(go list -mod=readonly -m github.com/lib/pq)" = 'github.com/lib/pq v1.12.3'
test "$(go list -mod=readonly -m github.com/mattn/go-sqlite3)" = 'github.com/mattn/go-sqlite3 v1.14.44'
bin=$scratch/probe.test
go vet -buildvcs=false -mod=readonly -p 1 -tags=fleet_usage_handoff ./internal/usageprobe
go test -buildvcs=false -mod=readonly -race -p 1 -tags=fleet_usage_handoff -c -o "$bin" ./internal/usageprobe
chmod 755 "$bin"
cd "$scratch"
label="fleet.usage.handoff=$(basename "$scratch")"
dock(){ docker --host=unix:///var/run/docker.sock "$@"; }
owned(){ dock ps -aq --no-trunc --filter "label=$label"; }
initial=$(owned) || { printf 'Initial container list failed\n' >&2; exit 1; }
[[ -z $initial ]] || exit 1
image=sha256:8663c6099632b20b61322e6f9a0a6aa4034ed061bfec05949566f352b92dc5fa
actual=$(dock image inspect "$image" --format '{{.Id}}')
test "$actual" = "$image"
id=''
cidfile=$scratch/container.id
cleanup(){
  local found saved final
  found=$(owned) || return 1
  if [[ -n $found ]]; then
    # A short read of docker run's stdout is not authority to delete by label.
    [[ -f $cidfile && ! -L $cidfile ]] || return 1
    saved=$(<"$cidfile") || return 1
    [[ $saved =~ ^[0-9a-f]{64}$ && $found == "$saved" ]] || return 1
    [[ ! $id =~ ^[0-9a-f]{64}$ || $id == "$saved" ]] || return 1
    dock rm -f -v "$saved" >/dev/null || return 1
  fi
  final=$(owned) || return 1
  [[ -z $final ]] || return 1
  printf 'PG teardown confirmed\n'
}
finish(){
  local rc=$?
  trap - EXIT
  if ! cleanup; then
    printf 'PG teardown unconfirmed (fixture %s)\n' "$label" >&2
    rc=1
  fi
  cd "$root" || rc=1
  rm -rf -- "$scratch" || rc=1
  exit "$rc"
}
trap finish EXIT
id=$(dock run --rm --detach --cidfile "$cidfile" --pull=never --network=none --cpus=2 --memory=1g --label "$label" --tmpfs /var/lib/postgresql/data:rw,nosuid,nodev,size=256m -e PGDATA=/var/lib/postgresql/data/pgdata -e POSTGRES_HOST_AUTH_METHOD=trust "$image" -c listen_addresses= -c unix_socket_directories=/var/run/postgresql)
started=$(owned)
[[ $id =~ ^[0-9a-f]{64}$ && $started == "$id" && $(<"$cidfile") == "$id" ]]
run(){ dock exec --user postgres "$id" "$@"; }
ready=no
for i in {1..60};do if run sh -ec 'read -r name < /proc/1/comm; test "$name" = postgres; pg_isready -q -U postgres';then ready=yes;break;fi;sleep 0.3;done
test "$ready" = yes
check=$(run psql -X -w -At -d postgres -c "SELECT current_setting('server_version_num'),current_setting('listen_addresses'),inet_server_addr() IS NULL;")
test "$check" = '170005||t';printf 'postgres=17.5, unix socket only\n'
run createdb fleet_owner_test
dock cp "$bin" "$id:/tmp/pg-parent.test"
named=TestUsageTransportJoint
run env -i FLEET_USAGE_TEST_PG=yes /tmp/pg-parent.test -test.v -test.timeout=55s -test.run="^${named}$" |tee "$PWD/${named}.log"
grep -q "^--- PASS: ${named} " "$PWD/${named}.log"
test "$(run psql -X -w -At -d fleet_owner_test -c 'SELECT array_agg(version ORDER BY version) FROM fleet_core.schema_migrations;')" = '{1,2,3,4,5,200,201,202,203,300,301,302,303,304}'
printf 'Fourteen migration entries verified in separate session\n'
