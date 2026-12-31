#!/bin/bash
# Exercise the release entry function only, with synthetic archives and no network or services.
set -u
umask 022
unset BASH_ENV ENV TAR_OPTIONS
repo=$(CDPATH='' cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)
script=${1:-$repo/update.sh}
scratch=$(mktemp -d -- "${TMPDIR:?Set TMPDIR to a writable temporary directory}/s01-release.XXXXXXXX") || exit 1
real_rm=$(type -P rm)
trap '"$real_rm" -rf -- "$scratch"' EXIT
export TMPDIR="$scratch"

# Load definitions, not initialization or main. Rebase legacy /tmp literals
# so both file tests and writes see the same synthetic paths on the RED revision.
awk '/^(_fail|_fail_after_stop|_update_release_owner|_prepare_release_start|update_x-ui)\(\) \{$/ { emit=1 }
     emit { gsub(/\/tmp\//, "${TMPDIR}/"); print }
     /^}$/ { emit=0 }' "$script" > "$scratch/functions" || exit 1
# shellcheck disable=SC1091
source "$scratch/functions" || exit 1
declare -F update_x-ui _fail _fail_after_stop >/dev/null || exit 1

# No network, package managers or service tools on PATH. Guard file operations
# and map the updater's fixed management paths to the fixture.
real_cp=$(type -P cp) real_mv=$(type -P mv) real_chmod=$(type -P chmod)
real_mkdir=$(type -P mkdir) real_mktemp=$(type -P mktemp) real_rmdir=$(type -P rmdir)
"$real_mkdir" "$scratch/path" || exit 1
for tool in awk basename cmp dd grep gzip head ln sort stat tar wc; do
    ln -s "$(type -P "$tool")" "$scratch/path/$tool" || exit 1
done
export PATH="$scratch/path"

note() { printf '%s\n' "$*" >> "$calls"; }
map_path() {
    case $1 in
        ..|../*|*/..|*/../*) return 90 ;;
        /usr/bin/x-ui|/var/log/x-ui)
            printf '%s/host/%s\n' "$case_dir" "${1##*/}" ;;
        "$case_dir"/*) printf '%s\n' "$1" ;;
        /*) return 90 ;;
        *) [[ $PWD == "$case_dir" || $PWD == "$case_dir"/* ]] || return 90
           printf '%s/%s\n' "$PWD" "$1" ;;
    esac
}
file_command() {
    local cmd=$1 arg mapped
    local -a args=()
    shift
    for arg; do
        case $arg in
            -*|+x|640) args+=("$arg") ;;
            *) mapped=$(map_path "$arg") || { note "unsafe path: $arg"; return 90; }
               args+=("$mapped") ;;
        esac
    done
    "$cmd" "${args[@]}"
}
cp() {
    local from to
    from=$(map_path "${*: -2:1}") && to=$(map_path "${*: -1}") || return 90
    if [[ $from == "$xui_folder/bin/"xray-linux-* ]] && ! grep -Fxq stop "$calls"; then
        note "backup $to"
        case $scenario in
            backup-failure) note injected; return 77 ;;
            backup-corrupt) note injected; printf 'bad backup' > "$to"; return 0 ;;
        esac
    elif grep -Fxq unpack "$calls" && [[ $from == *"$core_name"* && $from != "$core" ]]; then
        note "restore copy $to"
        case $scenario in
            restore-failure|restore-owner-failure|restore-mode-failure|restore-with-config) note injected; return 77 ;;
            restore-partial|restore-corrupt)
                note injected
                dd if="$from" of="$to" bs=8192 count=1 status=none || return 90
                [[ $scenario == restore-corrupt ]] && return 0
                return 77 ;;
        esac
    fi
    "$real_cp" "${@:1:$#-2}" "$from" "$to"
}
mv() {
    local from to
    from=$(map_path "${*: -2:1}") && to=$(map_path "${*: -1}") || return 90
    if [[ $to == "$core" && $from != "$xui_folder/bin/xray-linux-$cpu" ]]; then
        [[ ${from%/*} == "${to%/*}" ]] || return 90
        note "restore rename $from"
        if [[ $scenario == rename-failure ]]; then note injected; return 77; fi
    fi
    file_command "$real_mv" "$@"
}
rm() {
    local saved
    if [[ $scenario == cleanup-file ]]; then
        saved=$(backup_path)
        if [[ -n $saved && ${*: -1} == "$saved" ]]; then note cleanup-denied; return 77; fi
    fi
    file_command "$real_rm" "$@"
}
rmdir() {
    local saved
    if [[ $scenario == cleanup-dir ]]; then
        saved=$(backup_path)
        if [[ -n $saved && ${*: -1} == "${saved%/*}" ]]; then note cleanup-denied; return 77; fi
    fi
    file_command "$real_rmdir" "$@"
}
chmod() {
    if [[ $1 == 640 && ${*: -1} == "$xui_folder/bin/config.json" ]]; then
        note mode-attempt
        case $scenario in
            config-mode-failure|restore-mode-failure) note mode-denied; return 77 ;;
        esac
    fi
    file_command "$real_chmod" "$@"
}
mkdir() { file_command "$real_mkdir" "$@"; }
mktemp() {
    case "$scenario:$1" in
        backup-dir-failure:-d|restore-stage-failure:--) note injected; return 77 ;;
    esac
    file_command "$real_mktemp" "$@"
}
chown() {
    [[ $* == "-R root:root $xui_folder" || $* == "-R root:root -- $xui_folder" ]] || return 90
    note owner-attempt
    case $scenario in
        owner-failure|restore-owner-failure) note owner-denied; return 77 ;;
    esac
    : > "$case_dir/owned"
}
arch() { printf '%s\n' "$cpu"; }
is_local_source_install() { return 1; }
install_mtg() { :; }
update_x-ui_install_service() {
    [[ -f $case_dir/owned ]] || note start-without-owner
    if [[ -f $config && $(stat -c %a -- "$config") != 640 ]]; then note start-without-mode; fi
    note reinstall
}
config_after_update() { note config; }
update_x-ui_print_footer() { note footer; }
backup_path() {
    local line
    while IFS= read -r line; do
        case $line in 'backup '*) printf '%s' "${line#backup }"; return;; esac
    done < "$calls"
}
path_once() {
    [[ -n $1 && $(grep -oF -- "$1" "$case_dir/output" | wc -l) -eq 1 ]]
}
systemctl() {
    local saved
    if [[ $1 == stop ]]; then
        saved=$(backup_path)
        if [[ -n $saved ]] && cmp -s "$case_dir/old-core" "$saved"; then note backup-ready; fi
    fi
    note "$1"
}
curl() {
    [[ $# == 3 && $1 == -4fLRo && $2 == "$case_dir/x-ui-linux-$cpu.tar.gz" ]] || return 90
    "$real_cp" -- "$case_dir/release.tar.gz" "$2"
}
tar() {
    local name="x-ui-linux-$cpu.tar.gz" expected="x-ui/bin/xray-linux-$cpu"
    [[ $PWD == "$case_dir" ]] || return 90
    case $* in
        "-tzf $name"|"-xOzf $name --no-recursion -- $expected"|"-tvzf $name --numeric-owner --no-recursion -- $expected") command tar "$@" ;;
        "-tvzf $name --numeric-owner --quoting-style=c") command tar "$@" ;;
        "zxf $name")
            if [[ $scenario == unpack-failure ]]; then note unpack-denied; return 77; fi
            command tar "$@" && note unpack ;;
        *) return 90 ;;
    esac
}

run_case() (
    set -e
    scenario=$1 cpu=$2
    case_dir="$scratch/$scenario-$cpu" calls="$scratch/$scenario-$cpu/calls"
    export TMPDIR="$case_dir/host"
    xui_folder="$case_dir/x-ui" xui_service="$case_dir/unit"
    release=debian curl_bin=curl XUI_REPO=fixture/standalone REPO_BRANCH=fixture
    red='' green='' yellow='' plain=''
    core_name=xray-linux-$cpu
    case $cpu in armv5|armv6|armv7) core_name=xray-linux-arm ;; esac
    core="$xui_folder/bin/$core_name"
    bundle="$case_dir/archive/x-ui/bin/xray-linux-$cpu"
    config="$xui_folder/bin/config.json"
    mkdir -p "$xui_folder/bin/.s01-rollback.prior" "$xui_service" "$case_dir/host" "${bundle%/*}"
    : > "$calls"
    case $scenario in
        success|config-mode-failure|restore-mode-failure|restore-with-config|cleanup-file|cleanup-dir)
            printf 'synthetic config\n' > "$config"
            "$real_chmod" 644 "$config" ;;
    esac
    printf '#!/bin/bash\nexit 0\n' > "$xui_folder/x-ui"
    chmod +x "$xui_folder/x-ui"
    cp "$xui_folder/x-ui" "$case_dir/old-panel"
    printf 'synthetic unit\n' > "$xui_service/x-ui.service"
    printf 'synthetic panel\n' > "$case_dir/archive/x-ui/x-ui"
    printf 'synthetic wrapper\n' > "$case_dir/archive/x-ui/x-ui.sh"
    case $scenario in
        archive-missing) printf 'wrong architecture\n' > "${bundle%/*}/xray-linux-other" ;;
        archive-wrong-arm) printf 'wrong archive name\n' > "${bundle%/*}/xray-linux-arm" ;;
        archive-empty) : > "$bundle" ;;
        archive-symlink)
            printf 'not the expected archive member\n' > "${bundle%/*}/other-core"
            ln -s other-core "$bundle" ;;
        *) printf 'bundled core\n' > "$bundle" ;;
    esac
    printf '%09000d\n' 7 > "$case_dir/old-core"
    old_absent=0
    case $scenario in missing|archive-missing|archive-duplicate-alias-*) old_absent=1 ;; esac
    if [[ $old_absent == 0 ]]; then
        cp "$case_dir/old-core" "$core"
        chmod +x "$core"
    fi
    printf 'prior rollback\n' > "$xui_folder/bin/.s01-rollback.prior/previous"
    neighbor="$xui_folder/bin/xray-linux-zzz-neighbor"
    [[ $scenario != missing && $core_name != xray-linux-arm ]] || neighbor="$xui_folder/bin/xray-linux-000-neighbor"
    printf 'neighbor\n' > "$neighbor"
    if [[ $core_name == xray-linux-arm ]]; then
        printf 'wrong architecture\n' > "$xui_folder/bin/xray-linux-amd64"
    fi
    checked_bin="$xui_folder/bin" checked_panel="$xui_folder/x-ui" link=''
    case $scenario in
        symlink-root)
            link=$xui_folder
            mv "$link" "$case_dir/original-root"
            ln -s "$case_dir/original-root" "$link"
            checked_bin="$case_dir/original-root/bin" checked_panel="$case_dir/original-root/x-ui" ;;
        symlink-bin)
            link="$xui_folder/bin"
            mv "$link" "$case_dir/original-bin"
            ln -s "$case_dir/original-bin" "$link"
            checked_bin="$case_dir/original-bin" ;;
    esac
    archive="$case_dir/release.tar.gz" member="x-ui/bin/xray-linux-$cpu"
    case $scenario in
        archive-duplicate-alias-*)
            mkdir -p "$case_dir/duplicate/${member%/*}"
            : > "$case_dir/duplicate/$member"
            alias="./$member"
            if [[ $scenario == archive-duplicate-alias-normalized ]]; then
                alias="./x-ui//bin/./${member##*/}"
            fi
            command tar -czf "$archive" -C "$case_dir/archive" x-ui -C "$case_dir/duplicate" "$alias"
            listing=$(command tar -tzf "$archive")
            [[ $(grep -Fxc -- "$member" <<< "$listing") == 1 && ${listing##*$'\n'} == "$alias" ]] ;;
        archive-duplicate*)
            mkdir -p "$case_dir/duplicate/${member%/*}"
            if [[ $scenario == archive-duplicate-empty ]]; then
                : > "$case_dir/duplicate/$member"
            else
                printf 'other bundled core\n' > "$case_dir/duplicate/$member"
            fi
            command tar -czf "$archive" -C "$case_dir/archive" x-ui -C "$case_dir/duplicate" "$member"
            [[ $(command tar -tzf "$archive" | grep -Fxc -- "$member") == 2 ]] ;;
        *) command tar -czf "$archive" -C "$case_dir/archive" x-ui ;;
    esac
    cd -- "$case_dir"
    rc=0
    (update_x-ui v1.0.1) > "$case_dir/output" 2>&1 || rc=$?

    problem=0
    check() { local msg=$1; shift; if ! "$@"; then printf '  %s\n' "$msg" >&2; problem=1; fi; }
    called() { grep -Fxq "$1" "$calls"; }
    not_called() { ! called "$1"; }
    check 'service started before ownership succeeded' not_called start-without-owner
    check 'service started before config mode was 640' not_called start-without-mode
    check 'prior rollback changed' grep -Fxqs 'prior rollback' "$checked_bin/.s01-rollback.prior/previous"
    check 'unrelated neighbor changed' grep -Fxqs neighbor "$checked_bin/${neighbor##*/}"
    if [[ $core_name == xray-linux-arm ]]; then
        check 'unrelated amd64 core changed' grep -Fxq 'wrong architecture' "$xui_folder/bin/xray-linux-amd64"
    fi
    shopt -s nullglob
    stages=("$xui_folder/bin"/.xray-update.*)
    check 'one-shot staging files left behind' test "${#stages[@]}" = 0
    case $scenario in
        symlink-*|archive-*)
            check "preflight failure returned $rc instead of 2" test "$rc" = 2
            check 'service stopped despite preflight failure' not_called stop
            check 'release unpacked despite preflight failure' not_called unpack
            check 'old unit changed' grep -Fxqs 'synthetic unit' "$xui_service/x-ui.service"
            check 'old panel changed' cmp -s "$case_dir/old-panel" "$checked_panel"
            check 'success footer printed' not_called footer
            if [[ $scenario == symlink-* ]]; then
                check 'installation symlink was replaced' test -L "$link"
                check 'missing symlink diagnostic' grep -Fq 'symbolic link' "$case_dir/output"
            else
                check 'missing diagnostic for expected archive member' grep -Fq "x-ui/bin/xray-linux-$cpu" "$case_dir/output"
            fi
            if [[ $old_absent == 1 ]]; then
                runtime_size=absent
                if [[ -f $core ]]; then runtime_size="$(wc -c < "$core") bytes"; fi
                check "unexpected runtime core ($runtime_size)" test ! -e "$core"
            else
                check 'original core changed' cmp -s "$case_dir/old-core" "$checked_bin/$core_name"
            fi ;;
        config-mode-failure|restore-mode-failure)
            check "chmod failure returned $rc instead of 2" test "$rc" = 2
            check 'chmod failure was not injected' called mode-denied
            check 'service started despite failed chmod' not_called reinstall
            check 'success footer printed' not_called footer
            check 'config changed' grep -Fxqs 'synthetic config' "$config"
            expected="$case_dir/old-core"
            if [[ $scenario == restore-mode-failure ]]; then
                check 'restore fault not reached' called injected
                expected=$bundle
            fi
            check 'runtime core changed' cmp -s "$expected" "$core"
            backup=$(backup_path)
            check 'verified backup lost' cmp -s "$case_dir/old-core" "$backup"
            check 'missing or repeated recovery path' path_once "$backup"
            check 'missing config mode diagnostic' grep -Fq "$config" "$case_dir/output" ;;
        owner-failure|restore-owner-failure)
            check "ownership failure returned $rc instead of 2" test "$rc" = 2
            check 'ownership failure was not injected' called owner-denied
            check 'service started despite failed ownership' not_called reinstall
            check 'success footer printed' not_called footer
            expected="$case_dir/old-core"
            if [[ $scenario == restore-owner-failure ]]; then
                check 'restore fault not reached' called injected
                expected=$bundle
            fi
            check 'runtime core changed' cmp -s "$expected" "$core"
            backup=$(backup_path)
            check 'verified backup lost' cmp -s "$case_dir/old-core" "$backup"
            check 'missing or repeated recovery path' path_once "$backup"
            check 'missing ownership diagnostic' grep -Fiq 'owner' "$case_dir/output" ;;
        cleanup-file|cleanup-dir)
            check "cleanup failure returned $rc instead of 2" test "$rc" = 2
            check 'cleanup fault not reached' called cleanup-denied
            check 'success footer printed' not_called footer
            check 'failure did not reinstall the service unit' called reinstall
            check 'config mode was not set exactly once' test "$(grep -Fxc mode-attempt "$calls")" = 1
            check 'restored core changed' cmp -s "$case_dir/old-core" "$core"
            check 'restored core not executable' test -x "$core"
            backup=$(backup_path)
            if [[ $scenario == cleanup-file ]]; then
                check 'verified backup lost' cmp -s "$case_dir/old-core" "$backup"
                leftover=$backup
            else
                check 'backup directory lost' test -d "${backup%/*}"
                check 'backup file still exists' test ! -e "$backup"
                leftover=${backup%/*}
            fi
            check 'missing or repeated cleanup path' path_once "$leftover"
            check 'missing cleanup diagnostic' grep -Fiq 'failed to remove' "$case_dir/output" ;;
        unpack-failure)
            check "unpack failure returned $rc instead of 2" test "$rc" = 2
            check 'unpack fault not reached' called unpack-denied
            check 'failure did not reinstall the service unit' called reinstall
            check 'success footer printed' not_called footer
            backup=$(backup_path)
            check 'verified backup lost' cmp -s "$case_dir/old-core" "$backup"
            check 'missing or repeated recovery path' path_once "$backup" ;;
        backup-*)
            check "backup failure returned $rc instead of 2" test "$rc" = 2
            check 'backup fault not reached' called injected
            check 'service stopped despite backup failure' not_called stop
            check 'original core changed' cmp -s "$case_dir/old-core" "$core"
            check 'missing backup diagnostic' grep -Fq 'Failed to preserve existing Xray core binary' "$case_dir/output"
            check 'success footer printed' not_called footer ;;
        restore-*|rename-failure)
            check "restore failure returned $rc instead of 2" test "$rc" = 2
            check 'restore fault not reached' called injected
            check 'service stop not reached' called stop
            check 'no verified backup at stop' called backup-ready
            check 'archive extraction not reached' called unpack
            check 'failure did not reinstall the service unit' called reinstall
            check 'success footer printed' not_called footer
            check "bundled core changed ($(wc -c < "$core") bytes)" cmp -s "$bundle" "$core"
            backup=$(backup_path)
            check 'verified backup lost' cmp -s "$case_dir/old-core" "$backup"
            check 'backup not beside bin' test "${backup%/*/*}" = "$xui_folder"
            check 'backup directory not private' test "$(stat -c %a -- "${backup%/*}" 2>/dev/null)" = 700
            check 'missing or repeated recovery path' path_once "$backup"
            check 'missing restore diagnostic' grep -Fq 'Failed to restore existing Xray core binary' "$case_dir/output" ;;
        success|missing)
            check "update failed with $rc" test "$rc" = 0
            check 'success footer absent' called footer
            expected="$case_dir/old-core"
            if [[ $scenario == missing ]]; then
                expected=$bundle
                check 'backed up a neighbor instead of using the bundled core' test -z "$(backup_path)"
            else
                check 'no verified backup at stop' called backup-ready
            fi
            check 'wrong runtime core' cmp -s "$expected" "$core"
            check 'runtime core is empty' test -s "$core"
            check 'runtime core is not executable' test -x "$core"
            leftovers=("$xui_folder"/.xray-update.* "$case_dir/host"/xray-linux-*)
            check 'one-shot backups left behind' test "${#leftovers[@]}" = 0 ;;
    esac
    if [[ $problem == 0 ]]; then
        printf 'PASS %s/%s\n' "$scenario" "$cpu"
    else
        printf 'FAIL %s/%s\n' "$scenario" "$cpu" >&2
        exit 1
    fi
)

failures=0
for scenario in backup-dir-failure backup-failure backup-corrupt restore-stage-failure \
    restore-failure restore-partial restore-corrupt rename-failure success missing \
    unpack-failure symlink-root symlink-bin archive-missing archive-empty archive-symlink \
    owner-failure restore-owner-failure cleanup-file cleanup-dir config-mode-failure \
    restore-mode-failure restore-with-config archive-duplicate archive-duplicate-empty archive-duplicate-alias-dot; do
    run_case "$scenario" amd64
    [[ $? == 0 ]] || failures=1
done
for cpu in armv5 armv6 armv7; do
    run_case success "$cpu"
    [[ $? == 0 ]] || failures=1
done
for scenario in missing archive-missing archive-wrong-arm archive-duplicate-empty archive-duplicate-alias-normalized; do
    run_case "$scenario" armv7
    [[ $? == 0 ]] || failures=1
done
exit "$failures"
