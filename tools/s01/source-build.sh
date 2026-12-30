#!/bin/bash
# Sourced only by install.sh/update.sh after detecting a local checkout.

s01_error() {
    printf 'S01: %s\n' "$*" >&2
    return 1
}

# Match the root go.mod rules in dist.go. Check the directive token before
# its version, so go( counts as malformed but go.uber.org does not count.
s01_read_go_version() {
    LC_ALL=C awk '
        {
            sub(/\r$/, "")
            sub(/^[ \t]+/, "")
            sub(/[ \t]+$/, "")
            if ($0 !~ /^go($|[][[:space:](){},]|\/\/|\/\*)/) next
            if (version != "") { invalid=1; exit }
            version = substr($0, 3)
            sub(/^[ \t]+/, "", version)
            if (version !~ /^[0-9]+\.[0-9]+\.[0-9]+$/) { invalid=1; exit }
        }
        END {
            if (invalid || version == "") exit 1
            print version
        }' "$1"
}

s01_url_valid() {
    local id=$1 url=$2 go_version=$3 suffix upstream rule
    case $id in
        go-linux-amd64|go-linux-386|go-linux-arm64|go-linux-armv6l|go-linux-s390x)
            [[ $url == "https://go.dev/dl/go${go_version}.linux-${id#go-linux-}.tar.gz" ]]
            return ;;
        xray-linux-amd64) suffix=linux-64 ;;
        xray-linux-386) suffix=linux-32 ;;
        xray-linux-arm64) suffix=linux-arm64-v8a ;;
        xray-linux-armv5) suffix=linux-arm32-v5 ;;
        xray-linux-armv6) suffix=linux-arm32-v6 ;;
        xray-linux-armv7) suffix=linux-arm32-v7a ;;
        xray-linux-s390x) suffix=linux-s390x ;;
        xray-windows-amd64) suffix=windows-64 ;; # manifest entry, never used here
        geoip.dat|geosite.dat) upstream='Loyalsoldier/v2ray-rules-dat' ;;
        geoip_IR.dat|geosite_IR.dat) upstream='Chocolate4U/Iran-v2ray-rules' ;;
        geoip_RU.dat|geosite_RU.dat) upstream='runetfreedom/russia-v2ray-rules-dat' ;;
        *) return 1 ;;
    esac
    if [[ -n ${suffix:-} ]]; then
        rule="^https://github\.com/XTLS/Xray-core/releases/download/v[0-9]+\.[0-9]+\.[0-9]+/Xray-${suffix}\.zip$"
    else
        rule="^https://github\.com/${upstream}/releases/download/[0-9]{12}/${id%%[._]*}\.dat$"
    fi
    [[ $url =~ $rule ]]
}

# Read the entire TSV before using any row. Bash's ordinary read ignores NUL;
# reject it explicitly, and also reject a partial last line.
s01_read_pins() {
    local table=$1 go_version=$2 LC_ALL=C line id previous='' count=0 tab=$'\t'
    local rule="^([A-Za-z0-9_.-]+)${tab}([0-9a-f]{64})${tab}([1-9][0-9]*)${tab}([!-~]+)$"
    local max_bytes='9223372036854775807'
    [[ -f $table && ! -L $table && -r $table ]] || { s01_error 'manifest missing or not a regular checkout file'; return 1; }
    if IFS= read -r -d '' line < "$table"; then
        s01_error 'manifest contains NUL'; return 1
    fi
    while IFS= read -r line; do
        [[ $line =~ $rule ]] || { s01_error "manifest malformed at line $((count + 1))"; return 1; }
        id=${BASH_REMATCH[1]}
        local hash=${BASH_REMATCH[2]} bytes=${BASH_REMATCH[3]} url=${BASH_REMATCH[4]}
        # Compare lengths and then ASCII order for equal-width decimals. Never
        # evaluate the byte count as a shell integer: it may exceed int64.
        # shellcheck disable=SC2071
        if [[ ${#bytes} -gt ${#max_bytes} || ( ${#bytes} == "${#max_bytes}" && $bytes > $max_bytes ) ]]; then
            s01_error "manifest byte count out of range: $id"; return 1
        fi
        [[ $id > $previous ]] || { s01_error "manifest duplicate or unordered ID: $id"; return 1; }
        s01_url_valid "$id" "$url" "$go_version" || { s01_error "manifest unexpected ID or URL: $id"; return 1; }
        urls[$id]=$url sizes[$id]=$bytes hashes[$id]=$hash
        previous=$id
        count=$((count + 1))
    done < "$table" || return 1
    [[ -z $line ]] || { s01_error 'manifest missing final LF'; return 1; }
    [[ $count == 19 ]] || s01_error 'manifest missing entries'
}

# Returns why the file cannot be used; stdout is empty for a pinned match.
s01_file_check() {
    local id=$1 file=$2 got
    if [[ ! -f $file || -L $file ]]; then
        printf 'missing or non-regular file'; return 1
    fi
    got=$(wc -c < "$file") || { printf 'cannot read size'; return 1; }
    if [[ ${got//[[:space:]]/} != "${sizes[$id]}" ]]; then
        printf 'size mismatch'; return 1
    fi
    got=$(sha256sum < "$file") || { printf 'cannot hash file'; return 1; }
    if [[ ${got%% *} != "${hashes[$id]}" ]]; then
        printf 'SHA-256 mismatch'; return 1
    fi
}

s01_download() {
    local id=$1 dest=$2 reason
    [[ -n ${urls[$id]:-} ]] || { s01_error "unsupported artifact: $id"; return 1; }
    printf 'S01: fetching %s\n' "$id" >&2
    # Disable .curlrc and prohibit non-HTTPS redirects. Redirects (e.g. GitHub's
    # asset CDN) do not change the pinned digest or byte count.
    "$curl_cmd" -q --fail --silent --show-error --location \
        --proto '=https' --proto-redir '=https' --output "$dest" -- "${urls[$id]}" || {
        s01_error "$id: transport failed"; return 1;
    }
    reason=$(s01_file_check "$id" "$dest") || s01_error "$id: $reason"
}

s01_ensure_unzip() {
    command -v unzip >/dev/null 2>&1 && return 0
    printf 'S01: installing unzip (needed to extract Xray)\n' >&2
    # Keep the existing source-install package choices.
    case $distro in
        ubuntu|debian|armbian) apt-get install -y -q unzip ;;
        arch|manjaro|parch) pacman -Sy --noconfirm unzip ;;
        alpine) apk add unzip ;;
        opensuse-tumbleweed) zypper install -y unzip ;;
        *) dnf install -y -q unzip || yum install -y unzip ;;
    esac >/dev/null 2>&1
    command -v unzip >/dev/null 2>&1 || s01_error 'unzip unavailable'
}

s01_service_running() {
    if [[ $distro == alpine ]]; then rc-service x-ui status; else systemctl is-active --quiet x-ui; fi
}

s01_service() {
    if [[ $distro == alpine ]]; then rc-service x-ui "$1"; else systemctl "$1" x-ui; fi
}

# Prepare a replacement without changing the live file.
# For obsolete service templates only, an absent payload means removal.
s01_queue() {
    local item=$1 stage=$root_stage basename=${1##*/} new=$work/payload/$1
    [[ $item != bin/* ]] || stage=$bin_stage
    if [[ -f $new ]]; then
        cp -p -- "$new" "$stage/next/$basename" || { s01_error "cannot stage $item"; return 1; }
    fi
    pending+=("$item")
}

s01_publish() {
    local item stage basename live
    for item in "${pending[@]}"; do
        stage=$root_stage basename=${item##*/} live=$target/$item
        [[ $item != bin/* ]] || stage=$bin_stage
        # Snapshot only after the old service stopped: it may have refreshed
        # live geodata while we were downloading or building.
        if [[ -e $live || -L $live ]]; then
            if [[ ! -f $live && ! -L $live ]] || ! cp -pP -- "$live" "$stage/previous/$basename"; then
                s01_error "cannot preserve $live"; return 1
            fi
        elif [[ ! -f $stage/next/$basename ]]; then
            continue
        fi
        # Record the operation before attempting it, including on interruption.
        touched+=("$item")
        if [[ -f $stage/next/$basename ]]; then
            mv -fT -- "$stage/next/$basename" "$live" || { s01_error "cannot publish $item"; return 1; }
        else
            rm -f -- "$live" || { s01_error "cannot remove obsolete $item"; return 1; }
        fi
    done
}

s01_rollback() {
    local i item stage old failed=0
    for ((i=${#touched[@]}-1; i>=0; i--)); do
        item=${touched[i]} stage=$root_stage
        [[ $item != bin/* ]] || stage=$bin_stage
        old=$stage/previous/${item##*/}
        if [[ -e $old || -L $old ]]; then
            mv -fT -- "$old" "$target/$item" || failed=1
        else
            rm -f -- "$target/$item" || failed=1
        fi
    done
    [[ $failed == 0 ]]
}

s01_cleanup() {
    local status=$1 stage keep=0
    if (( status != 0 )); then
        if ! s01_rollback; then
            s01_error 'rollback incomplete; do not start a mixed install' || :
            keep=1
        elif (( restart_old )); then
            s01_service start >&2 || { s01_error 'could not restart the previous service' || :; }
        fi
    else
        keep=1
    fi
    for stage in "$root_stage" "$bin_stage"; do
        [[ -n $stage ]] || continue
        if (( keep )); then
            rm -rf -- "$stage/next"
            if rmdir -- "$stage/previous" 2>/dev/null; then
                rmdir -- "$stage"
            else
                printf 'S01: previous files retained in %s/previous\n' "$stage" >&2
            fi
        else
            rm -rf -- "$stage"
        fi
    done
    [[ -z $work ]] || rm -rf -- "$work"
}

# stdout is the panel build version; all diagnostics go to stderr.
# All downloads and the build finish before stopping or touching live files.
s01_source_build() (
    local checkout=$1 target=$2 platform=$3 curl_cmd=$4 distro=$5
    local go_platform=$platform runtime_arch=$platform go_arm='' go_version build_version xray_name id item
    local work='' root_stage='' bin_stage='' restart_old=0
    local -a pending=() touched=() reused_geo=() geo=(geoip.dat geosite.dat geoip_IR.dat geosite_IR.dat geoip_RU.dat geosite_RU.dat)
    local -A urls=() sizes=() hashes=()
    case $platform in
        amd64|386|arm64|s390x) ;;
        armv6|armv7) go_platform=armv6l; runtime_arch=arm; go_arm=${platform#armv} ;;
        *) s01_error "no pinned Go for Linux architecture: $platform"; return 1 ;;
    esac
    xray_name=xray-linux-$runtime_arch
    go_version=$(s01_read_go_version "$checkout/go.mod") || { s01_error 'invalid go.mod version'; return 1; }
    s01_read_pins "$checkout/tools/s01/artifacts.tsv" "$go_version" || return 1

    trap 's01_cleanup "$?"' EXIT
    trap 'exit 130' INT
    trap 'exit 143' TERM
    work=$(mktemp -d -- "${TMPDIR:-/tmp}/xui-source.XXXXXXXX") || return 1
    mkdir -p -- "$work/payload/bin" "$work/xray" || return 1
    s01_download "go-linux-$go_platform" "$work/go.tar.gz" || return 1
    tar -xzf "$work/go.tar.gz" -C "$work" || { s01_error 'cannot extract Go archive'; return 1; }
    if [[ -L $work/go || -L $work/go/bin || ! -f $work/go/bin/go || -L $work/go/bin/go ||
          ! -s $work/go/bin/go || ! -x $work/go/bin/go ]]; then
        s01_error 'Go archive has no usable go/bin/go'; return 1
    fi

    s01_download "xray-linux-$platform" "$work/xray.zip" || return 1
    s01_ensure_unzip || return 1
    unzip -q "$work/xray.zip" -d "$work/xray" >&2 || { s01_error 'cannot extract Xray ZIP'; return 1; }
    if [[ ! -f $work/xray/xray || -L $work/xray/xray || ! -s $work/xray/xray ]]; then
        s01_error 'Xray ZIP has no usable xray'; return 1
    fi
    # Never publish the ZIP's bundled geo data, even temporarily.
    mv -- "$work/xray/xray" "$work/payload/bin/$xray_name" &&
        chmod -- 755 "$work/payload/bin/$xray_name" || return 1
    for item in LICENSE README.md; do
        if [[ -f $work/xray/$item && ! -L $work/xray/$item ]]; then
            mv -- "$work/xray/$item" "$work/payload/bin/$item" || return 1
        fi
    done
    for id in "${geo[@]}"; do
        if s01_file_check "$id" "$target/bin/$id" >/dev/null; then
            reused_geo+=("$id")
        else
            s01_download "$id" "$work/payload/bin/$id" && chmod -- 644 "$work/payload/bin/$id" || return 1
        fi
    done

    build_version=$(cd -- "$checkout" && git describe --tags --always --dirty 2>/dev/null) || build_version=''
    if [[ -z $build_version ]]; then
        build_version="v$(cat "$checkout/config/version" 2>/dev/null || echo unknown)"
    fi
    printf 'S01: building x-ui (%s)\n' "$build_version" >&2
    (cd -- "$checkout" && GOTOOLCHAIN=local GOENV=off GOWORK=off GOROOT="$work/go" \
        GOOS=linux GOARCH="$runtime_arch" GOARM="$go_arm" CGO_ENABLED=1 "$work/go/bin/go" build \
        -ldflags "-w -s -X 'github.com/coinman-dev/3ax-ui/v2/config.version=${build_version}'" \
        -o "$work/payload/x-ui" main.go) >&2 || { s01_error 'go build failed'; return 1; }
    if [[ ! -s $work/payload/x-ui || ! -f $work/payload/x-ui || -L $work/payload/x-ui ||
          ! -s $checkout/x-ui.sh || ! -f $checkout/x-ui.sh ]]; then
        s01_error 'panel build or management wrapper missing'; return 1
    fi
    cp -- "$checkout/x-ui.sh" "$work/payload/x-ui.sh" &&
        chmod -- 755 "$work/payload/x-ui" "$work/payload/x-ui.sh" || return 1
    for item in x-ui.service.debian x-ui.service.arch x-ui.service.rhel x-ui.rc; do
        if [[ -f $checkout/$item ]]; then
            cp -p -- "$checkout/$item" "$work/payload/$item" || return 1
        fi
    done

    # Stage beside the destinations so final renames stay on the same filesystem
    # (including when bin/ is a separate mount). Previous bytes remain available
    # after success; nothing here selects a backup as a new build input.
    mkdir -p -- "$target/bin" || return 1
    root_stage=$(mktemp -d -- "$target/.s01-rollback.XXXXXXXX") || return 1
    local paired_stage=$target/bin/${root_stage##*/}
    (umask 077; mkdir -- "$paired_stage") || return 1
    bin_stage=$paired_stage
    mkdir -- "$root_stage/next" "$root_stage/previous" "$bin_stage/next" "$bin_stage/previous" || return 1
    for item in x-ui x-ui.sh x-ui.service x-ui.service.debian x-ui.service.arch x-ui.service.rhel x-ui.rc; do
        s01_queue "$item" || return 1
    done
    for item in "$xray_name" LICENSE README.md "${geo[@]}"; do
        if [[ -f $work/payload/bin/$item ]]; then
            s01_queue "bin/$item" || return 1
        fi
    done
    if s01_service_running >/dev/null 2>&1; then
        restart_old=1
        s01_service stop >&2 || { s01_error 'could not stop existing service'; return 1; }
    fi
    for id in "${reused_geo[@]}"; do
        s01_file_check "$id" "$target/bin/$id" >/dev/null || {
            s01_error "$id: changed before publication; retry the source build"; return 1;
        }
    done
    s01_publish || return 1
    printf '%s\n' "$build_version"
)
