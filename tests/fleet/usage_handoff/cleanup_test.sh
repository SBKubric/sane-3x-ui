#!/usr/bin/env bash
# Fault injection for run.sh. A fake Docker CLI never touches a daemon.
set -euo pipefail
umask 077
here=$(cd "$(dirname "$0")" && pwd -P)
: "${TMPDIR:?}" "${GOCACHE:?}"
[[ $TMPDIR == /* && $GOCACHE == /* ]] || exit 2
fixture=$(mktemp -d "${TMPDIR%/}/usage-cleanup-test.XXXXXXXX")
trap 'rm -rf -- "$fixture"' EXIT
export fixture
mkdir "$fixture/bin"
cat >"$fixture/bin/docker" <<'FAKE'
#!/usr/bin/env bash
set -eu
[[ $1 == --host=unix:///var/run/docker.sock ]] || exit 80
shift
printf -v id '%064d' 1
case $1 in
  image) printf '%s\n' "$3" ;;
  ps)
    if [[ ! -e $fixture/started ]]; then
      [[ $fault != initial-list ]] || exit 81
    elif [[ ! -e $fixture/removed ]]; then
      if [[ -e $fixture/listed && $fault == cleanup-list ]]; then exit 82; fi
      touch "$fixture/listed"
      if [[ $fault == ambiguous ]]; then printf '%064d\n' 2; fi
      printf '%s\n' "$id"
    else
      case $fault in final-list) exit 83 ;; remain) printf '%s\n' "$id" ;; esac
    fi ;;
  run)
    touch "$fixture/started"
    while [[ $# -gt 0 ]]; do
      if [[ $1 == --cidfile ]]; then printf '%s\n' "$id" >"$2"; fi
      shift
    done
    [[ $fault != lost-output ]] || exit 84
    printf '%s\n' "$id" ;;
  rm)
    [[ ${!#} == "$id" ]] || exit 85
    [[ $fault != rm-error ]] || exit 86
    touch "$fixture/removed" ;;
  exec)
    case $* in
      *server_version_num*) printf '170005||t\n' ;;
      *array_agg*) printf '{1,2,3,4,5,200,201,202,203,300,301,302,303,304}\n' ;;
      *-test.run=*) printf '%s\n' '--- PASS: TestUsageTransportJoint (fixture)' ;;
    esac ;;
  cp) : ;;
  *) exit 87 ;;
esac
FAKE
chmod 700 "$fixture/bin/docker"
export PATH="$fixture/bin:$PATH" FLEET_TEST_POSTGRES=1
[[ $(command -v docker) == "$fixture/bin/docker" ]]
failed=0
for fault in none initial-list cleanup-list final-list remain rm-error ambiguous lost-output; do
  export fault
  rm -f -- "$fixture/started" "$fixture/listed" "$fixture/removed"
  rc=0
  bash "$here/run.sh" >"$fixture/out" 2>&1 || rc=$?
  confirmed=no; removed=no; started=no
  if grep -qx 'PG teardown confirmed' "$fixture/out"; then confirmed=yes; fi
  if [[ -e $fixture/removed ]]; then removed=yes; fi
  if [[ -e $fixture/started ]]; then started=yes; fi
  printf '%s rc=%s started=%s removed=%s confirmed=%s\n' "$fault" "$rc" "$started" "$removed" "$confirmed"
  case $fault in
    none) [[ $rc == 0 && $removed == yes && $confirmed == yes ]] || failed=1 ;;
    initial-list) [[ $rc != 0 && $started == no && $confirmed == no ]] || failed=1 ;;
    lost-output) [[ $rc != 0 && $removed == yes ]] || failed=1 ;;
    ambiguous|cleanup-list) [[ $rc != 0 && $confirmed == no && $started == yes && $removed == no ]] || failed=1 ;;
    *) [[ $rc != 0 && $confirmed == no && $started == yes ]] || failed=1 ;;
  esac
done
exit "$failed"
