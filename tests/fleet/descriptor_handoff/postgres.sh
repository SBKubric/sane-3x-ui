#!/usr/bin/env bash
# PostgreSQL-to-list integration journey in a disposable, network-less PG 17.5.
# See POSTGRES.md. No caller-supplied database, DSN or target is accepted.
set -euo pipefail
umask 077
if [[ $# != 0 || ${FLEET_TEST_POSTGRES:-} != 1 || ${TMPDIR:-} != /* || ${GOCACHE:-} != /* ]]; then
  printf '%s\n' 'Requires FLEET_TEST_POSTGRES=1, absolute private TMPDIR and GOCACHE' >&2
  exit 2
fi
for private in "$TMPDIR" "$GOCACHE"; do
  [[ -d $private && ! -L ${private%/} && -O $private ]] || { printf '%s\n' 'TMPDIR and GOCACHE must be existing directories owned by the caller' >&2; exit 2; }
  case "$(stat -c %a -- "$private")" in
    ?00) ;;
    *) printf '%s\n' 'TMPDIR and GOCACHE must not be accessible to group or others' >&2; exit 2 ;;
  esac
done
# The pre-warmed module cache is resolved before the environment is pinned; no network is ever used.
modcache=${GOMODCACHE:-$(go env GOMODCACHE)}
[[ $modcache == /* && -d $modcache ]] || { printf '%s\n' 'Prewarmed absolute GOMODCACHE is required' >&2; exit 2; }

here=$(cd "$(dirname "$0")" && pwd -P)
root=$(cd "$here/../../.." && pwd -P)
for src in fleet/cmd/feed-lab/{main,database,main_test}.go tests/fleet/descriptor_handoff/testdata/feed_{roles,process}_test.go fleet/go.mod fleet/go.sum fleet/internal/feed/pgread/reader.go fleet/internal/feed/pgread/usage.go fleet/internal/feed/pgread/store.go fleet/internal/feed/pgread/quota.go fleet/internal/feed/pgpublish/record.go fleet/internal/feed/pgusage/read.go fleet/internal/feed/pgusage/coverage.go fleet/migrations/registered.go \
  fleet/migrations/e08/0300_published_projection.sql fleet/migrations/e08/0301_published_usage.sql tests/fleet/descriptor_handoff/testdata/publication_test.go tests/fleet/descriptor_handoff/testdata/usage_test.go tests/fleet/descriptor_handoff/testdata/reopen_test.go tests/fleet/descriptor_handoff/testdata/finite_test.go tests/fleet/descriptor_handoff/testdata/catalog_test.go tests/fleet/descriptor_handoff/testdata/catalog_feed_test.go tests/fleet/descriptor_handoff/testdata/catalog_journey_test.go fleet/internal/feed/pgread/catalog.go fleet/internal/control/catalog/store.go fleet/migrations/e02/0004_subscription_catalog.sql \
  fleet/contracts/v1/ct/fixtures/negotiation.json fleet/contracts/v1/cf/scenarios.golden.json \
  fleet/contracts/v1/cf/wire.golden.json fleet/contracts/v1/ce/entitlement.golden.json; do
  test -s "$root/$src" || { printf 'Missing input: %s\n' "$src" >&2; exit 2; }
done

scratch=$(mktemp -d "${TMPDIR%/}/descriptor-publication.XXXXXXXX")
trap 'rm -rf -- "$scratch"' EXIT
trap 'exit 1' HUP INT TERM
export GO111MODULE=on GOENV=off GOFLAGS='' GOWORK=off GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local GOMAXPROCS=2 CGO_ENABLED=1
mkdir -p "$scratch/tmp" "$scratch/gopath"
export TMPDIR="$scratch/tmp" GOTMPDIR="$scratch/tmp" GOPATH="$scratch/gopath" GOMODCACHE="$modcache"
export XDG_CONFIG_HOME="$scratch/config" TEST_TELEMETRY_DIR="$scratch/telemetry"
unset HANDOFF_CONTRACTS_V1 FLEET_PUBLICATION_TEST_PG

module=$scratch/fleet
mkdir -p "$module/internal/descriptorhandoff"
# Original module files, untouched: lib/pq and the module path come from the real go.mod/go.sum.
cp "$root/fleet/go.mod" "$root/fleet/go.sum" "$module/"
# Non-test production sources only (same set as run.sh, plus pgpublish, pgread, pgusage, pgstore and migrations).
for pkg in fleet/internal/accounting fleet/internal/accounting/pgstore fleet/internal/feed/pgusage fleet/internal/feed fleet/internal/feed/bearer fleet/internal/feed/delivery fleet/internal/feed/delivery/vlesslist \
  fleet/internal/feed/handoff fleet/internal/feed/pgread fleet/internal/feed/pgpublish fleet/internal/control/profileack fleet/internal/control/catalog fleet/internal/control/operations managed/profile fleet/migrations; do
  dest=$scratch/${pkg}
  [[ $pkg == fleet/* ]] && dest=$module/${pkg#fleet/}
  mkdir -p "$dest"
  for file in "$root/$pkg"/*.go; do
    [[ $file == *_test.go ]] || cp "$file" "$dest/"
  done
done
# The fleet module imports managed/profile as <module>/managed/profile.
mv "$scratch/managed" "$module/managed"
for dir in e02 e07 e08; do
  mkdir "$module/migrations/$dir"
  cp "$root/fleet/migrations/$dir"/*.sql "$module/migrations/$dir/"
done
# Six base test files plus the PostgreSQL journey, accounting, reopen, finite, catalog and catalog-feed cases, all in package descriptorhandoff_test.
tests=("$here"/*_test.go)
[[ ${#tests[@]} == 6 ]] || { printf '%s\n' 'Expected exactly six existing descriptor_handoff tests' >&2; exit 2; }
cp "${tests[@]}" "$here/testdata/publication_test.go" "$here/testdata/usage_test.go" "$here/testdata/reopen_test.go" "$here/testdata/finite_test.go" "$here/testdata/catalog_test.go" "$here/testdata/catalog_journey_test.go" "$here/testdata/catalog_feed_test.go" "$here/testdata/feed_roles_test.go" "$here/testdata/feed_process_test.go" "$module/internal/descriptorhandoff/"

cd "$module"
go list -mod=readonly -m github.com/lib/pq >/dev/null
tags=fleet_descriptor_handoff,fleet_publication_pg
go vet -buildvcs=false -mod=readonly -p 1 -tags=fleet_descriptor_handoff ./...
go vet -buildvcs=false -mod=readonly -p 1 -tags="$tags" ./...
bin=$scratch/publication.test
go test -buildvcs=false -mod=readonly -race -p 1 -tags="$tags" -c -o "$bin" ./internal/descriptorhandoff
# Only this isolated runner builds and installs the tagged command.
lab=$scratch/fleet-feed-lab
go vet -C "$root/fleet" -buildvcs=false -mod=readonly -p 1 -tags=fleet_feed_lab ./cmd/feed-lab
go test -C "$root/fleet" -buildvcs=false -mod=readonly -race -p 1 -count=1 -tags=fleet_feed_lab ./cmd/feed-lab
go build -C "$root/fleet" -buildvcs=false -trimpath -mod=readonly -race -p 1 -tags=fleet_feed_lab -o "$lab" ./cmd/feed-lab
chmod 755 "$bin" "$lab"

# Only four official synthetic fixtures, same relative paths, world-readable for the postgres user.
stage=$scratch/contracts
files=(ct/fixtures/negotiation.json cf/scenarios.golden.json cf/wire.golden.json ce/entitlement.golden.json)
install -d -m 755 "$stage"
for f in "${files[@]}"; do
  install -d -m 755 "$stage/$(dirname "$f")"
  install -m 644 "$root/fleet/contracts/v1/$f" "$stage/$f"
done
cd "$scratch"

name=fleet.publication.handoff
label="$name=$(basename "$scratch")"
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
start_cluster() {
  id=$(dock run --rm --detach --cidfile "$cidfile" --pull=never --network=none --cpus=2 --memory=1g --label "$label" --tmpfs /var/lib/postgresql/data:rw,nosuid,nodev,size=256m -e PGDATA=/var/lib/postgresql/data/pgdata -e POSTGRES_HOST_AUTH_METHOD=trust "$image" -c listen_addresses= -c unix_socket_directories=/var/run/postgresql)
  started=$(owned)
  [[ $id =~ ^[0-9a-f]{64}$ && $started == "$id" && $(<"$cidfile") == "$id" ]]
  # Independent verification of label, network isolation, no published ports and no bind mounts.
  test "$(dock inspect --format "{{index .Config.Labels \"$name\"}}" "$id")" = "$(basename "$scratch")"
  test "$(dock inspect --format '{{.HostConfig.NetworkMode}}' "$id")" = none
  test "$(dock inspect --format '{{len .NetworkSettings.Ports}}' "$id")" = 0
  mounts=$(dock inspect --format '{{range .Mounts}}{{.Type}} {{end}}' "$id")
  [[ $mounts != *bind* ]]
  run(){ dock exec --user postgres "$id" "$@"; }
  ready=no
  for i in {1..60};do if run sh -ec 'read -r name < /proc/1/comm; test "$name" = postgres; pg_isready -q -U postgres';then ready=yes;break;fi;sleep 0.3;done
  test "$ready" = yes
  check=$(run psql -X -w -At -d postgres -c "SELECT current_setting('server_version_num'),current_setting('listen_addresses'),inet_server_addr() IS NULL;")
  test "$check" = '170005||t';printf 'postgres=17.5, unix socket only\n'

  croot=/tmp/handoff-contracts
  run mkdir -m 755 "$croot"
  dock cp "$bin" "$id:/tmp/publication-parent.test"
  dock cp "$lab" "$id:/tmp/fleet-feed-lab"
  run test -x /tmp/fleet-feed-lab
  test "$(sha256sum "$lab" | cut -d' ' -f1)" = "$(run sha256sum /tmp/fleet-feed-lab | cut -d' ' -f1)"
  dock cp "$stage/." "$id:$croot"
  run test -x /tmp/publication-parent.test
  for f in "${files[@]}"; do run test -r "$croot/$f"; done
  test "$(run find "$croot" -type f | wc -l)" = 4
  printf 'Fixtures readable by the test user\n'

}
start_cluster
run createdb fleet_publication_test

run_case() {
  local named=$1
  timeout 180 docker --host=unix:///var/run/docker.sock exec --user postgres "$id" \
    env -i FLEET_PUBLICATION_TEST_PG=yes HANDOFF_CONTRACTS_V1="$croot" \
    /tmp/publication-parent.test -test.v -test.timeout=120s -test.run="^${named}\$" | tee "$scratch/${named}.log"
  grep -q "^--- PASS: ${named} " "$scratch/${named}.log"
  if grep -Eq '^\s*--- SKIP|^SKIP|\[no tests to run\]' "$scratch/${named}.log"; then
    printf '%s\n' 'Journey was skipped' >&2
    exit 1
  fi
}
named=TestPublicationPostgresJourney
run_case "$named"
grep -Eq "^[[:space:]]+--- PASS: ${named}/directional_usage " "$scratch/${named}.log"
grep -Eq "^[[:space:]]+--- PASS: ${named}/covered_feed " "$scratch/${named}.log"
grep -Eq "^[[:space:]]+--- PASS: ${named}/covered_feed/stored_feed " "$scratch/${named}.log"
grep -Eq "^[[:space:]]+--- PASS: ${named}/directional_usage/reporter_coverage " "$scratch/${named}.log"
# The first process has exited. No Go values or connections survive.
run_case TestStoredFeedReopen
run createdb fleet_finite_test
run_case TestFiniteFeedDebit
run createdb fleet_catalog_test
run_case TestCatalogCreate
run createdb fleet_catalog_feed_test
run_case TestCatalogFeed
test "$(run psql -X -w -At -d fleet_publication_test -c 'SELECT array_agg(version ORDER BY version) FROM fleet_core.schema_migrations;')" = '{1,2,3,4,5,200,201,202,203,300,301,302,303,304}'
test "$(run psql -X -w -At -d fleet_finite_test -c 'SELECT array_agg(version ORDER BY version) FROM fleet_core.schema_migrations;')" = '{1,2,3,4,5,200,201,202,203,300,301,302,303,304}'
test "$(run psql -X -w -At -d fleet_catalog_test -c 'SELECT array_agg(version ORDER BY version) FROM fleet_core.schema_migrations;')" = '{1,2,3,4,5,200,201,202,203,300,301,302,303,304}'
test "$(run psql -X -w -At -d fleet_catalog_feed_test -c 'SELECT array_agg(version ORDER BY version) FROM fleet_core.schema_migrations;')" = '{1,2,3,4,5,200,201,202,203,300,301,302,303,304}'
printf 'Fourteen migration entries verified in separate session\n'

# The authority and publisher roles are cluster-wide. Re-use the verified
# test executables, but never the first cluster or its container ID file.
cleanup
id=''
cidfile=$scratch/refresh.id
start_cluster
run createdb fleet_catalog_feed_test
run_case TestCatalogUsageRefresh
test "$(run psql -X -w -At -d fleet_catalog_feed_test -c 'SELECT array_agg(version ORDER BY version) FROM fleet_core.schema_migrations;')" = '{1,2,3,4,5,200,201,202,203,300,301,302,303,304}'
printf 'Usage refresh ledger verified in separate session\n'
