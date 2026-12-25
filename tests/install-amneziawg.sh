#!/bin/bash
# P238: source only the selected functions, never run either script's entrypoint.
set -euo pipefail

repo=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
install_script="$repo/install.sh"
update_script="$repo/update.sh"

fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }

if grep -nE 'apt-key adv|add-apt-repository.*ppa:amnezia|>> /etc/apt/sources\.list|prune_stale_amneziawg_dkms' "$install_script" "$update_script"; then
    fail 'legacy global APT trust, sources.list writes or automatic DKMS pruning'
fi

scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"' EXIT
mkdir "$scratch/bin"
# No real package managers, network, kernel tools, or AWG commands on the PATH.
for utility in awk chmod grep ln mkdir mktemp rm; do
    ln -s "$(type -P "$utility")" "$scratch/bin/$utility"
done
export PATH="$scratch/bin"
export TMPDIR="$scratch"
unset XUI_SKIP_AMNEZIAWG

extract() {
    awk -v name="$2" '$0 == name "() {" { emit=1 } emit { print } emit && /^}$/ { exit }' "$1"
}

for name in amneziawg_ppa_suite verify_amneziawg_package_state verify_amneziawg_runtime amneziawg_existing_artifacts install_amneziawg_apt install_amneziawg check_existing_install; do
    # shellcheck disable=SC1090
    source <(extract "$install_script" "$name")
    declare -F "$name" >/dev/null || fail "$name not found"
done
# shellcheck disable=SC1090
source <(extract "$update_script" report_preserved_amneziawg)
declare -F report_preserved_amneziawg >/dev/null || fail 'update helper not found'

fingerprint=75C9DD72C799870E310542E24166F2C257290828
export red='' green='' yellow='' plain=''

note() { printf '%s\n' "$*" >> "$case_dir/calls"; }
uname() { [[ "$*" == '-r' ]] && printf '%s\n' "$fixture_kernel"; }
apt-get() {
    note "apt-get $*"
    local isolated=0
    if [[ "${1:-}" == -o ]]; then
        local dir='' parts='' lists='' cached_archives='' pkgcache_off=0 srcpkgcache_off=0
        while [[ "${1:-}" == -o ]]; do
            case "$2" in
                Dir::Etc::sourcelist=*) dir=${2#*=}; dir=${dir%/amnezia.sources} ;;
                Dir::Etc::sourceparts=*) parts=${2#*=} ;;
                Dir::State::lists=*) lists=${2#*=} ;;
                Dir::Cache::archives=*) cached_archives=${2#*=} ;;
                Dir::Cache::pkgcache=) pkgcache_off=1 ;;
                Dir::Cache::srcpkgcache=) srcpkgcache_off=1 ;;
            esac
            shift 2
        done
        [[ "$dir" == "$apt_dir"/.xui-awg.* && "$parts" == "$dir/empty" && -d "$parts" &&
            "$pkgcache_off$srcpkgcache_off" == 11 &&
            "$lists" == "$dir/lists" && "$cached_archives" == "$dir/archives" ]] || return 7
        isolated=1
    fi
    case "$*" in
        'install -y -q ndppd') return 0 ;;
        "install -y -q --no-remove --no-upgrade gnupg kmod dkms perl libc6 linux-headers-$fixture_kernel")
            [[ "$isolated" == 0 && ! -e "$source_file" && "$scenario" != headers ]] || return 7
            note 'distro dependencies prepared'
            distro_deps_ready=1
            ;;
        '--error-on=any update -q')
            if [[ "$isolated" == 1 ]]; then
                [[ ! -e "$apt_dir/sources.list.d/amnezia.sources" && ! -e "$apt_dir/keyrings/amnezia.gpg" ]] || return 7
                grep -Fxq 'Types: deb' "$dir/amnezia.sources" || return 7
                grep -Fxq 'URIs: https://ppa.launchpadcontent.net/amnezia/ppa/ubuntu' "$dir/amnezia.sources" || return 7
                grep -Fxq "Suites: $ppa_suite" "$dir/amnezia.sources" || return 7
                grep -Fxq "Signed-By: $dir/amnezia.gpg $fingerprint" "$dir/amnezia.sources" || return 7
                grep -Fxq 'mock dearmored key' "$dir/amnezia.gpg" || return 7
                note 'verified scoped PPA config'
                if [[ "$scenario" == raced-source ]]; then
                    printf 'operator source\n' > "$apt_dir/sources.list.d/amnezia.sources"
                fi
            else
                [[ -s "$source_file" && -s "$key_file" ]] || return 7
            fi
            [[ "$scenario" != focal-stock ]] || return 100
            if [[ "$scenario" == interrupted ]]; then
                kill -TERM "$BASHPID"
            fi
            [[ "$scenario" != apt-update && "$scenario" != raced-source ]]
            ;;
        'install -y --no-remove amneziawg-dkms amneziawg-tools') note 'selected foreign AWG packages by name'; return 7 ;;
        '--download-only --no-install-recommends --no-remove -y install amneziawg-dkms amneziawg-tools')
            [[ "$isolated" == 1 && "$scenario" != download-archives ]] || return 7
            [[ "$scenario" != missing-distro-deps || "${distro_deps_ready:-0}" == 1 ]] || return 7
            printf 'PPA DKMS\n' > "$cached_archives/amneziawg-dkms_same-version.deb"
            if [[ "$scenario" != missing-archive ]]; then
                printf 'PPA tools\n' > "$cached_archives/amneziawg-tools_same-version.deb"
            fi
            if [[ "$scenario" == extra-archive ]]; then
                printf 'PPA dependency\n' > "$cached_archives/extra-dependency_same-version.deb"
            fi
            ;;
        *) return 7 ;;
    esac
}
dpkg-deb() {
    case "$1:$2:$3" in
        --field:*/amneziawg-dkms_same-version.deb:Package) printf 'amneziawg-dkms\n' ;;
        --field:*/amneziawg-tools_same-version.deb:Package) printf 'amneziawg-tools\n' ;;
        *) return 7 ;;
    esac
}
dpkg() {
    note "dpkg $*"
    [[ $# == 4 && "$1" == --refuse-downgrade && "$2" == --install && "$scenario" != packages ]] || return 7
    [[ $(<"$3") == 'PPA DKMS' && $(<"$4") == 'PPA tools' ]] || return 7
    note 'installed both PPA archives directly'
}
modinfo() { note "modinfo $*"; [[ "$scenario" == legacy-module ]]; }
dpkg-query() {
    note "dpkg-query $*"
    local state
    case "$scenario:${*: -1}" in
        legacy-package:amneziawg-tools | half-configured:amneziawg-tools) state=half-configured ;;
        half-installed:amneziawg-dkms) state=half-installed ;;
        *)
            case "${*: -1}" in
                gnupg | kmod | dkms | perl | libc6 | linux-headers-*)
                    [[ "${distro_deps_ready:-0}" == 1 ]] || return 1
                    state=installed
                    if [[ "$scenario:${*: -1}" == unconfigured-distro-dep:perl ]]; then state=unpacked; fi
                    ;;
                *) return 1 ;;
            esac
            ;;
    esac
    if [[ "$*" == *'${db:Status-Eflag}'* ]]; then printf '%s ok\n' "$state"; else printf '%s\n' "$state"; fi
}
curl() {
    note "curl $*"
    [[ "$scenario" != download && "$*" == *'https://keyserver.ubuntu.com/pks/lookup?op=get&search=0x75C9DD72C799870E310542E24166F2C257290828' ]] || return 6
    printf '%s\n' 'mock ASCII-armored key'
}
gpg() {
    note "gpg $*"
    case " $* " in
        *' --show-keys '*)
            printf 'pub:::::::::\n'
            if [[ "$scenario" == wrong-key ]]; then
                printf 'fpr:::::::::0000000000000000000000000000000000000000:\n'
            else
                printf 'fpr:::::::::%s:\n' "$fingerprint"
            fi
            printf 'sub:::::::::\nfpr:::::::::1111111111111111111111111111111111111111:\n'
            if [[ "$scenario" == extra-key ]]; then
                printf 'pub:::::::::\nfpr:::::::::2222222222222222222222222222222222222222:\n'
            fi
            ;;
        *' --dearmor '*)
            [[ "$scenario" != dearmor ]] || return 2
            printf '%s\n' 'mock dearmored key'
            ;;
        *) return 7 ;;
    esac
}
modprobe() {
    note "modprobe $*"
    [[ "$*" == amneziawg && "$scenario" != load && "$scenario" != load-retry ]] || return 1
    module_requested=1
}
cat() {
    note "cat $*"
    [[ "$*" == /sys/module/amneziawg/version && "$scenario" != not-loaded ]] || return 1
    [[ "${module_requested:-0}" == 1 || "$scenario" == legacy-loaded || "$scenario" == half-* ]] || return 1
    printf '%s\n' '3.1.20261113-02'
}
awg() {
    note "awg $*"
    [[ "$*" == --version && "$scenario" != missing-awg ]] || return 1
    if [[ "$scenario" != empty-version ]]; then printf '%s\n' 'amneziawg-tools mock version'; fi
}
awg-quick() { note "awg-quick $*"; [[ "$*" == --help && "$scenario" != missing-quick ]]; }

run_case() (
    local name=$1 release=$2 VERSION_ID=$3 VERSION_CODENAME=$4 fixture_kernel=$5 scenario=$6
    local expected_suite=${7:-} ppa_suite=${7:-}
    [[ "$release" != debian ]] || ppa_suite=focal
    local case_dir="$scratch/$name" apt_dir source_file key_file rc=0 module_requested=0
    local apt_dir="$case_dir/etc/apt"
    source_file="$apt_dir/sources.list.d/amnezia.sources"
    key_file="$apt_dir/keyrings/amnezia.gpg"
    mkdir -p "$apt_dir/sources.list.d" "$apt_dir/keyrings"
    printf '%s\n' '# fixture sources.list' > "$apt_dir/sources.list"
    printf '%s\n' '# fixture deb822' > "$apt_dir/sources.list.d/distro.sources"
    case "$scenario" in
        legacy-list) printf 'deb https://ppa.launchpadcontent.net/amnezia/ppa/ubuntu focal main\n' >> "$apt_dir/sources.list" ;;
        legacy-dropin) printf 'URIs: https://ppa.launchpad.net/amnezia/ppa/ubuntu/\n' > "$apt_dir/sources.list.d/operator.sources" ;;
        existing-key) printf 'operator key\n' > "$key_file" ;;
        existing-source) ln -s "$apt_dir/operator-file" "$source_file" ;;
        competing-origin) printf 'deb https://competing.invalid/debian trixie main\n' > "$apt_dir/sources.list" ;;
    esac
    local before
    before=$(<"$apt_dir/sources.list")
    : > "$case_dir/calls"
    install_amneziawg_apt "$apt_dir" > "$case_dir/output" 2>&1 || rc=$?
    if [[ "$scenario" == competing-origin ]]; then
        ! grep -Fxq 'selected foreign AWG packages by name' "$case_dir/calls" || fail 'AWG selected from competing origin'
    fi
    [[ "$(<"$apt_dir/sources.list")" == "$before" ]] || fail "$name changed sources.list"
    [[ "$(<"$apt_dir/sources.list.d/distro.sources")" == '# fixture deb822' ]] || fail "$name changed unrelated sources"
    if [[ -n "$expected_suite" ]]; then
        [[ "$rc" == 0 ]] || fail "$name: $(<"$case_dir/output")"
        grep -Fxq 'verified scoped PPA config' "$case_dir/calls" || fail "$name did not use private Signed-By source"
        grep -Fxq 'installed both PPA archives directly' "$case_dir/calls" || fail "$name did not install exact PPA archives"
        [[ ! -e "$source_file" && ! -e "$key_file" ]] || fail "$name retained PPA trust or source"
        grep -Fxq 'modprobe amneziawg' "$case_dir/calls" || fail "$name did not try module load"
        grep -Fxq 'cat /sys/module/amneziawg/version' "$case_dir/calls" || fail "$name did not verify loaded version"
        grep -Fxq 'awg --version' "$case_dir/calls" || fail "$name did not verify awg"
        grep -Fxq 'awg-quick --help' "$case_dir/calls" || fail "$name did not verify awg-quick"
    else
        [[ "$rc" != 0 ]] || fail "$name unexpectedly succeeded"
        [[ $(<"$case_dir/output") == *'AmneziaWG:'* ]] || fail "$name silent failure"
        if [[ "$scenario" == raced-source ]]; then
            [[ "$(<"$source_file")" == 'operator source' ]] || fail "$name removed/replaced operator source"
        elif [[ "$scenario" == existing-source ]]; then
            [[ -L "$source_file" && ! -e "$source_file" ]] || fail "$name removed/replaced dangling operator link"
        else
            [[ ! -e "$source_file" ]] || fail "$name left source behind"
        fi
        if [[ "$scenario" == existing-key ]]; then
            [[ "$(<"$key_file")" == 'operator key' ]] || fail "$name removed/replaced operator key"
        else
            [[ ! -e "$key_file" ]] || fail "$name left key behind"
        fi
        case "$scenario" in
            unsupported|focal-stock|legacy-*|existing-*) ! grep -Eq '^(apt-get|curl|gpg|modprobe) ' "$case_dir/calls" || fail "$name started provisioning" ;;
            headers|download|wrong-key|extra-key|dearmor) ! grep -q '^apt-get .*update' "$case_dir/calls" || fail "$name refreshed APT despite failed preflight" ;;
            unconfigured-distro-dep)
                grep -q 'perl' "$case_dir/output" || fail "$name did not diagnose the unconfigured dependency"
                ! grep -Eq '^(curl|dpkg) |^apt-get .*update' "$case_dir/calls" || fail "$name proceeded despite an unconfigured dependency"
                ;;
            apt-update|raced-source) ! grep -q '^apt-get .*amneziawg-dkms' "$case_dir/calls" || fail "$name downloaded despite failed update" ;;
            download-archives|missing-archive) ! grep -q '^dpkg --.*install' "$case_dir/calls" || fail "$name installed with a missing archive" ;;
            extra-archive)
                grep -q 'extra-dependency_same-version.deb' "$case_dir/output" || fail "$name did not diagnose the extra archive"
                ! grep -q '^dpkg --.*install' "$case_dir/calls" || fail "$name installed despite an extra archive"
                ;;
        esac
    fi
    if compgen -G "$apt_dir/.xui-awg.*" >/dev/null; then fail "$name left staging behind"; fi
    if [[ "$scenario" == load-retry ]]; then
        command grep -Fxq 'installed both PPA archives directly' "$case_dir/calls" || fail 'retry fixture did not first install both tools and DKMS'
        command grep -Fxq 'modprobe amneziawg' "$case_dir/calls" || fail 'first run did not attempt module load'
        : > "$case_dir/calls"
        # The mocked tools remain callable, but the kernel still refuses the module.
        sysctl() { return 0; }
        grep() {
            if [[ "${*: -1}" == /etc/sysctl.conf ]]; then return 0; fi
            command grep "$@"
        }
        if install_amneziawg > "$case_dir/retry-output" 2>&1; then fail 'retry accepted tools without a loaded module'; fi
        grep -q 'AmneziaWG:' "$case_dir/retry-output" || fail 'retry failed silently'
        ! grep -Eq '^(apt-get|dpkg|curl) |^modprobe -r' "$case_dir/calls" || fail 'retry reinstalled or unloaded AWG'
    fi
    printf 'ok - %s\n' "$name"
)

run_retry_state() (
    local scenario=$1 case_dir="$scratch/$1"
    mkdir "$case_dir"
    : > "$case_dir/calls"
    export release=debian VERSION_ID=13 VERSION_CODENAME=trixie
    sysctl() { return 0; }
    grep() {
        if [[ "${*: -1}" == /etc/sysctl.conf ]]; then return 0; fi
        command grep "$@"
    }
    if [[ "$scenario" == legacy-loaded ]]; then
        install_amneziawg > "$case_dir/output" 2>&1 || fail 'verified non-package AWG rejected'
        grep -q 'AmneziaWG: loaded module' "$case_dir/output" || fail 'non-package AWG was not verified'
    else
        if install_amneziawg > "$case_dir/output" 2>&1; then fail "$scenario accepted despite invalid dpkg state"; fi
        grep -q "$scenario" "$case_dir/output" || fail "$scenario failed without a dpkg diagnostic"
        ! grep -Eq '^(apt-get|dpkg|curl|modprobe) ' "$case_dir/calls" || fail "$scenario attempted changes"
    fi
    printf 'ok - retry: %s\n' "$scenario"
)

case "${1:-}" in
    origin) run_case competing-origin debian 13 trixie 6.12.0-mock-amd64 competing-origin focal; exit ;;
    focal) run_case Ubuntu-20.04 ubuntu 20.04 focal 5.4.0-mock-generic focal-stock; exit ;;
    missing-distro-deps) run_case "$1" debian 13 trixie 6.12.0-mock-amd64 "$1" focal; exit ;;
    extra-archive | unconfigured-distro-dep) run_case "$1" debian 13 trixie 6.12.0-mock-amd64 "$1"; exit ;;
    half-installed | half-configured | legacy-loaded) run_retry_state "$1"; exit ;;
    '' | retry | reinstall) ;;
    *) fail "unknown test group: $1" ;;
esac

if [[ -z "${1:-}" ]]; then
run_case missing-distro-deps debian 13 trixie 6.12.0-mock-amd64 missing-distro-deps focal
for scenario in unconfigured-distro-dep extra-archive; do
    run_case "$scenario" debian 13 trixie 6.12.0-mock-amd64 "$scenario"
done
for scenario in half-installed half-configured legacy-loaded; do
    run_retry_state "$scenario"
done
run_case competing-origin debian 13 trixie 6.12.0-mock-amd64 competing-origin focal
run_case Ubuntu-20.04 ubuntu 20.04 focal 5.4.0-mock-generic focal-stock
run_case Debian-11 debian 11 bullseye 5.10.0-mock-amd64 unsupported
run_case Debian-12 debian 12 bookworm 6.1.0-mock-amd64 success focal
run_case Debian-13 debian 13 trixie 6.12.0-mock-amd64 success focal
run_case Ubuntu-24.04 ubuntu 24.04 noble 6.8.0-mock-generic success noble
run_case Debian-14 debian 14 forky 6.20.0-mock-amd64 unsupported
run_case Debian-mismatched-suite debian 13 bookworm 6.12.0-mock-amd64 unsupported
run_case Ubuntu-unknown-codename ubuntu 99.04 next 6.12.0-mock-generic unsupported
run_case Armbian armbian 13 trixie 6.12.0-mock-arm64 unsupported
for scenario in headers download wrong-key extra-key dearmor raced-source apt-update download-archives missing-archive packages missing-awg empty-version missing-quick load not-loaded interrupted legacy-list legacy-dropin legacy-module legacy-loaded legacy-package existing-key existing-source; do
    run_case "$scenario" debian 13 trixie 6.12.0-mock-amd64 "$scenario"
done
fi

if [[ -z "${1:-}" || "$1" == retry ]]; then
    run_case load-retry-after-package-install debian 13 trixie 6.12.0-mock-amd64 load-retry
fi

if [[ -z "${1:-}" || "$1" == reinstall ]]; then
(
    case_dir="$scratch/reinstall"
    mkdir "$case_dir"
    : > "$case_dir/calls"
    export release=debian VERSION_ID=13 VERSION_CODENAME=trixie
    export xui_folder="$case_dir"
    : > "$xui_folder/x-ui"
    scenario=opted-out
    unset -f awg awg-quick
    install_amneziawg_apt() { note 'unexpected fresh install'; return 78; }
    apt-get() { [[ "$*" == 'install -y -q ndppd' ]] || note "unexpected apt-get $*"; }
    sysctl() { return 0; }
    grep() { [[ "$*" == *' /etc/sysctl.conf' ]]; }
    check_existing_install v-fixture </dev/null > "$case_dir/check-output" 2>&1
    install_amneziawg > "$case_dir/reinstall-output" 2>&1 || fail 'in-place reinstall reprovisioned AWG on previously opted-out panel'
    ! command grep -Eq '^unexpected|^modprobe' "$case_dir/calls" || fail 'in-place reinstall changed AWG'
    printf 'ok - in-place reinstall preserves opt-out without environment flag\n'
)
fi
[[ -z "${1:-}" ]] || exit 0

# install/update/reinstall policy for tools already present; no real sysctl.
(
    case_dir="$scratch/legacy"
    mkdir "$case_dir"
    : > "$case_dir/calls"
    export release=debian VERSION_ID=13 VERSION_CODENAME=trixie
    scenario=legacy-loaded
    install_amneziawg_apt() { note 'unexpected fresh install'; return 78; }
    apt-get() { [[ "$*" == 'install -y -q ndppd' ]] || note "unexpected apt-get $*"; }
    sysctl() { [[ "$*" == '-p' ]]; }
    # Prevent any write to the legacy function's hardcoded sysctl.conf path.
    grep() { [[ "$*" == *' /etc/sysctl.conf' ]] || return 77; }
    install_amneziawg > "$case_dir/install-output" 2>&1 || fail "legacy reinstall: $(<"$case_dir/install-output")"
    report_preserved_amneziawg > "$case_dir/update-output" 2>&1 || fail "legacy update: $(<"$case_dir/update-output")"
    ! command grep -Eq '^unexpected|^modprobe' "$case_dir/calls" || fail "legacy AWG modified: $(<"$case_dir/calls")"
    : > "$case_dir/calls"
    unset -f awg-quick
    if install_amneziawg > "$case_dir/partial-output" 2>&1; then fail 'partial AWG accepted on reinstall'; fi
    ! command grep -Eq '^unexpected|^modprobe' "$case_dir/calls" || fail 'partial AWG triggered provisioning'
    : > "$case_dir/calls"
    XUI_SKIP_AMNEZIAWG=1 install_amneziawg > "$case_dir/skip-output" 2>&1 || fail 'explicit opt-out failed'
    [[ ! -s "$case_dir/calls" ]] || fail 'opt-out triggered AWG provisioning'
    printf 'ok - legacy reinstall, update, partial install and explicit opt-out\n'
)

# Entrypoint contracts, checked textually without executing the installers.
grep -Eq '^[[:space:]]*install_amneziawg \|\| exit \$\?' "$install_script" || fail 'panel installer does not propagate AWG failure'
grep -A1 -F 'if [[ "${XUI_SKIP_AMNEZIAWG:-}" != "1" && "${xui_reinstall:-0}" != "1" ]]; then' "$install_script" |
    grep -Eq '^[[:space:]]*config_awg_defaults$' || fail 'panel installer does not guard AWG autoconfiguration on reinstall'
grep -Eq '^[[:space:]]*report_preserved_amneziawg[[:space:]]*$' "$update_script" || fail 'update does not call the legacy guard'
printf 'ok - installer/update entrypoint guards\n'
