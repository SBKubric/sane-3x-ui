#!/bin/bash
# S01: run only extracted functions with offline, synthetic artifacts.
# The extracted functions use these mocks; every scenario is a fresh subshell.
# shellcheck disable=SC2329,SC2034,SC2030,SC2031
set -euo pipefail
repo=$(CDPATH='' cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)
scripts=${S01_TEST_SCRIPTS:-$repo}
scratch=$(mktemp -d -- "${TMPDIR:?Set TMPDIR to a writable temporary directory}/s01-source-test.XXXXXXXX")
real_rm=$(type -P rm)
trap '"$real_rm" -rf -- "$scratch"' EXIT
export TMPDIR="$scratch"

fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
note() { printf '%s\n' "$*" >> "$calls"; }
extract() {
    awk -v name="$2" '$0 == name "() {" { emit=1 } emit { print } emit && /^}$/ { exit }' "$1"
}

# No git, transport, package managers, service commands or system Go on PATH.
mkdir "$scratch/path"
for tool in awk basename cat chmod cmp dd dirname grep gzip head ln mkdir mktemp rmdir sed sha256sum sort wc zip; do
    ln -s "$(type -P "$tool")" "$scratch/path/$tool"
done
real_cp=$(type -P cp) real_mv=$(type -P mv) real_mkdir=$(type -P mkdir)
real_chmod=$(type -P chmod) real_tar=$(type -P tar) real_unzip=$(type -P unzip)
export PATH="$scratch/path"

# Map legacy absolute paths only to fixtures; reject other writes outside the sandbox.
map_path() {
    case $1 in
        */../*|*/..|..|../*) fail "parent traversal: $1" ;;
        /usr/local/go|/usr/local|/usr/bin/x-ui|/usr/bin/x-ui-temp|/var/log/x-ui|/tmp/go-bootstrap."$$".tar.gz|/tmp/xray-core."$$".zip|/tmp/xray-linux-*.xui-update."$$")
            printf '%s/host%s\n' "$case_dir" "$1" ;;
        "$scratch"/*) printf '%s\n' "$1" ;;
        /*) fail "path outside fixture: $1" ;;
        *) [[ "$PWD" == "$scratch"/* ]] || fail "unsafe working directory: $PWD"; printf '%s/%s\n' "$PWD" "$1" ;;
    esac
}
file_command() {
    local tool=$1 arg mapped
    local -a args=()
    shift
    for arg; do
        case $arg in
            -*) args+=("$arg") ;;
            *)
                mapped=$(map_path "$arg") || return 90
                [[ "$arg" != /usr/local/go ]] || note 'system Go removal attempted'
                args+=("$mapped")
                ;;
        esac
    done
    "$tool" "${args[@]}"
}
cp() { file_command "$real_cp" "$@"; }
mv() {
    local from=${*: -2:1} to=${*: -1}
    if [[ $from == "$xui_folder/"*/next/* ]]; then
        note "publish ${to#"$xui_folder/"}"
        case "$scenario:${to#"$xui_folder/"}" in
            publish-failure:bin/geoip.dat|publish-raced-geo:bin/geoip.dat) note 'injected failed publish'; return 78 ;;
            interrupted:bin/xray-linux-amd64)
                file_command "$real_mv" "$@" || return
                note 'injected TERM after Xray rename'
                kill -TERM "$BASHPID"
                return ;;
        esac
    fi
    file_command "$real_mv" "$@"
}
rm() { file_command "$real_rm" "$@"; }
mkdir() { file_command "$real_mkdir" "$@"; }
chmod() {
    if [[ $1 == -- ]]; then shift; fi
    local mode=$1 path mapped
    shift
    for path; do
        [[ $path != -- ]] || continue
        mapped=$(map_path "$path") || return 90
        "$real_chmod" -- "${mode}" "$mapped" || return
    done
}
chown() { note 'chown (mock)'; }
archive_command() {
    local tool=$1 arg mapped
    local -a args=()
    shift
    for arg; do
        case $arg in
            /*) mapped=$(map_path "$arg") || return 90; args+=("$mapped") ;;
            *) args+=("$arg") ;;
        esac
    done
    "$tool" "${args[@]}"
}
unzip() { note unzip; archive_command "$real_unzip" "$@"; }
tar() { note tar; archive_command "$real_tar" "$@"; }
arch() { printf '%s\n' "${arch_fixture:-amd64}"; }
git() { [[ $* == 'describe --tags --always --dirty' ]] || return 90; printf '%s\n' fixture-version; }
systemctl() {
    note "systemctl $*"
    if [[ $1 == is-active && $scenario == first-install ]]; then return 3; fi
    if [[ $1 == stop && $scenario == stop-failure ]]; then return 1; fi
    case "$1:$scenario" in
        stop:geo-changed-at-stop) cp "$case_dir/wrong-geo" "$xui_folder/bin/geosite.dat"; note 'changed cached GeoSite during stop' ;;
        stop:publish-raced-geo) printf 'LAST GOOD GEO\n' > "$xui_folder/bin/geoip.dat"; note 'changed live GeoIP during stop' ;;
    esac
}
rc-service() { note "rc-service $*"; }
install_mtg() { note mtg; }
install_x-ui_finalize() {
    if declare -F install_x-ui_set_binary_modes >/dev/null; then
        install_x-ui_set_binary_modes "$@"
    fi
    note "install finalize ${tag_version:-}"
}
update_x-ui_install_service() { note 'update install service'; }
config_after_update() { note 'config after update'; }
update_x-ui_print_footer() { note "update footer ${tag_version:-}"; }
check_url_or_skip() { return 0; }

curl() {
    local url='' dest='' input='' status=''
    local no_rc=${1:-} proto='' redirects=''
    while (($#)); do
        case $1 in
            --output|-o|-4fLRo|-4sfLRo) dest=$2; shift ;;
            --proto) proto=$2; shift ;;
            --proto-redir) redirects=$2; shift ;;
            -z) shift ;;
            -w) status=1; shift ;;
            https://*) url=$1 ;;
        esac
        shift
    done
    note "curl $url"
    if [[ $no_rc != -q || $proto != =https || $redirects != =https ]]; then note 'curl not restricted to HTTPS with config disabled'; fi
    case $url in
        https://go.dev/dl/*.tar.gz)
            case $scenario in
                go-truncated) input=$case_dir/go.short ;;
                go-digest) input=$case_dir/wrong-go.tar.gz ;;
                go-missing-bin) input=$case_dir/go-missing.tar.gz ;;
                *) input=$case_dir/go.tar.gz ;;
            esac
            ;;
        https://github.com/XTLS/Xray-core/releases/*/*.zip)
            case $scenario in
                xray-digest) input=$case_dir/wrong.zip ;;
                xray-truncated) input=$case_dir/xray.short ;;
                xray-missing-bin) input=$case_dir/xray-missing.zip ;;
                *) input=$case_dir/xray.zip ;;
            esac
            ;;
        https://github.com/*/releases/*/*.dat)
            input=$case_dir/geo
            case "$scenario:$url" in
                geo-digest:*/geoip.dat) input=$case_dir/wrong-geo ;;
                geo-truncated:*/geoip.dat|geo-transport:*/geosite.dat) input=$case_dir/geo.short ;;
            esac
            ;;
        *) return 90 ;; # do not execute a standalone download
    esac
    [[ -n $dest ]] || fail "curl output path missing: $url"
    cp -- "$input" "$dest" || return
    if [[ "$scenario:$url" == geo-transport:*/geosite.dat ]]; then return 18; fi
    [[ -z $status ]] || printf 200
}

fixture_archives() {
    mkdir -p "$case_dir/archives/good" "$case_dir/archives/bad" "$case_dir/archives/go/bin"
    printf '#!/bin/bash\n# VERIFIED\nexit 0\n' > "$case_dir/archives/good/xray"
    printf '#!/bin/bash\n# TAMPERED\nexit 0\n' > "$case_dir/archives/bad/xray"
    printf 'fake license\n' > "$case_dir/archives/good/LICENSE"
    printf 'bundled unpinned geo\n' > "$case_dir/archives/good/geoip.dat"
    cp "$case_dir/archives/good/LICENSE" "$case_dir/archives/good/geoip.dat" "$case_dir/archives/bad/"
    (cd "$case_dir/archives/good" && zip -0q "$case_dir/xray.zip" xray LICENSE geoip.dat) || fail 'could not create fixture ZIP'
    (cd "$case_dir/archives/bad" && zip -0q "$case_dir/wrong.zip" xray LICENSE geoip.dat) || fail 'could not create altered fixture ZIP'
    (cd "$case_dir/archives/good" && zip -0q "$case_dir/xray-missing.zip" LICENSE geoip.dat) || fail 'could not create missing-Xray ZIP'
    [[ $(wc -c < "$case_dir/xray.zip") == "$(wc -c < "$case_dir/wrong.zip")" ]] || fail 'altered fixture size differs'
    ! cmp -s "$case_dir/xray.zip" "$case_dir/wrong.zip" || fail 'altered fixture is identical'
    cat > "$case_dir/archives/go/bin/go" <<'EOF'
#!/bin/bash
set -eu
if [[ ${1:-} == env ]]; then printf '%s\n' "${SYSTEM_GO_VERSION:-go1.20.0}"; exit; fi
if [[ ${1:-} == version ]]; then printf '%s\n' 'go version go1.27.5 linux/amd64'; exit; fi
[[ $1 == build ]] || exit 90
printf 'go build %s GOTOOLCHAIN=%s GOENV=%s GOARCH=%s GOARM=%s\n' "$0" "${GOTOOLCHAIN:-}" "${GOENV:-}" "${GOARCH:-}" "${GOARM:-}" >> "$calls"
[[ ${scenario:-} != build-failure ]] || exit 78
while (($#)); do
    if [[ $1 == -o ]]; then
        printf '#!/bin/bash\n# verified build fixture\nexit 0\n' > "$2"
        chmod 755 "$2"
        exit
    fi
    shift
done
exit 90
EOF
    chmod 755 "$case_dir/archives/go/bin/go"
    "$real_tar" -czf "$case_dir/go.tar.gz" -C "$case_dir/archives" go || fail 'could not create fixture TAR'
    "$real_tar" -czf "$case_dir/go-missing.tar.gz" -C "$case_dir/archives" good || fail 'could not create missing-Go TAR'
    cp "$case_dir/go.tar.gz" "$case_dir/wrong-go.tar.gz"
    printf '!' | dd of="$case_dir/wrong-go.tar.gz" bs=1 conv=notrunc status=none
    if [[ $scenario == size-one ]]; then
        printf 'A' > "$case_dir/geo"
        printf 'B' > "$case_dir/wrong-geo"
    else
        printf 'NEW GEO\n' > "$case_dir/geo"
        printf 'BAD GEO\n' > "$case_dir/wrong-geo"
    fi
    local stem file n
    for stem in go xray geo; do
        case $stem in go) file=$case_dir/go.tar.gz ;; xray) file=$case_dir/xray.zip ;; geo) file=$case_dir/geo ;; esac
        n=$(wc -c < "$file")
        dd if="$file" of="$case_dir/$stem.short" bs=1 count="$((n - 1))" status=none
    done
    local id hash bytes url
    while IFS=$'\t' read -r id hash bytes url; do
        case $id in
            go-*) file=$case_dir/go.tar.gz ;;
            xray-*) file=$case_dir/xray.zip ;;
            *) file=$case_dir/geo ;;
        esac
        hash=$(sha256sum < "$file")
        bytes=$(wc -c < "$file")
        printf '%s\t%s\t%s\t%s\n' "$id" "${hash%% *}" "$bytes" "$url"
    done < "$repo/tools/s01/artifacts.tsv" > "$SCRIPT_DIR/tools/s01/artifacts.tsv"
}

prepare_case() {
    local kind=$1 fn
    export calls="$case_dir/calls"
    export HOME="$case_dir/home"
    export TMPDIR="$case_dir/tmp"
    export scenario
    export red='' green='' yellow='' plain=''
    export XUI_DEBUG_MODE=0
    release=debian XUI_REPO=fixture/standalone
    curl_bin=curl XRAY_VER=26.3.27
    SCRIPT_DIR="$case_dir/source checkout"
    xui_folder="$case_dir/x-ui"
    xui_service="$case_dir/unit"
    mkdir -p "$SCRIPT_DIR"/{web,build,.git,tools/s01} "$xui_folder/bin" "$xui_service" \
        "$case_dir/host"/{tmp,usr/local/go/bin,usr/bin,var/log} "$HOME" "$TMPDIR" || fail 'fixture directories'
    cd "$case_dir"
    : > "$calls"
    printf 'go 1.27.5\n' > "$SCRIPT_DIR/go.mod"
    : > "$SCRIPT_DIR/main.go"
    printf '#!/bin/bash\nexit 0\n' > "$SCRIPT_DIR/x-ui.sh"
    printf 'unit fixture\n' > "$SCRIPT_DIR/x-ui.service.debian"
    printf '#!/bin/bash\nprintf "old-panel\\n"\n' > "$xui_folder/x-ui"
    # shellcheck disable=SC2016
    printf '#!/bin/bash\nprintf "queried stale Xray\\n" >> "$calls"\nprintf "Xray 999.9.9\\n"\n' > "$xui_folder/bin/xray-linux-amd64"
    chmod 755 "$xui_folder/x-ui"
    chmod 755 "$xui_folder/bin/xray-linux-amd64"
    printf 'OLD GEO\n' > "$xui_folder/bin/geoip.dat"
    printf 'existing DB\n' > "$xui_folder/x-ui.db"
    printf 'existing config\n' > "$xui_folder/bin/config.json"
    printf 'old generic unit\n' > "$xui_folder/x-ui.service"
    printf 'previous system unit\n' > "$xui_service/x-ui.service"
    fixture_archives
    cp "$case_dir/archives/go/bin/go" "$case_dir/host/usr/local/go/bin/go"
    printf 'operator-owned Go\n' > "$case_dir/host/usr/local/go/owner-marker"
    cp "$xui_folder/x-ui" "$case_dir/old-panel"
    cp "$xui_folder/bin/xray-linux-amd64" "$case_dir/old-xray"
    export PATH="$PATH:$case_dir/host/usr/local/go/bin"
    # Keep BASH_SOURCE's basename for the real checkout detector, but write
    # function definitions only (no installer initialization or entrypoint).
    {
        awk '/^SCRIPT_DIR=/{ print; exit }' "$scripts/$kind.sh"
        for fn in is_local_source_install "${kind}_x-ui" "${kind}_x-ui_from_source" _fail _command_exists \
            install_x-ui_set_binary_modes check_existing_install \
            xray_release_arch xray_panel_arch installed_xray_version xray_is_current \
            fetch_geo_file download_xray_and_geo fetch_xray_bundle_smart ensure_go; do
            extract "$scripts/$kind.sh" "$fn"
        done
    } > "$SCRIPT_DIR/$kind.sh"
    if [[ -f "$scripts/tools/s01/source-build.sh" ]]; then
        "$real_cp" "$scripts/tools/s01/source-build.sh" "$SCRIPT_DIR/tools/s01/"
    fi
    # shellcheck disable=SC1090
    source "$SCRIPT_DIR/$kind.sh"
    declare -F "${kind}_x-ui" >/dev/null || fail "$kind entry function missing"
    is_local_source_install || fail "$kind did not detect the fixture checkout"
}

run_entry() {
    if [[ $kind == install ]]; then install_x-ui; else update_x-ui ''; fi
}

repin_fixture() {
    local id=$1 file=$2 hash bytes
    hash=$(sha256sum < "$file") || fail 'could not hash fixture'
    bytes=$(wc -c < "$file") || fail 'could not size fixture'
    awk -v id="$id" -v hash="${hash%% *}" -v bytes="$bytes" 'BEGIN { FS=OFS="\t" }
        $1 == id { $2=hash; $3=bytes } { print }' "$pins" > "$pins.new" || fail 'could not re-pin fixture'
    mv "$pins.new" "$pins" || fail 'could not update fixture pins'
}

rewrite_pin_field() {
    local id=$1 field=$2 value=$3 table=$SCRIPT_DIR/tools/s01/artifacts.tsv actual
    awk -F '\t' -v OFS='\t' -v id="$id" -v field="$field" -v value="$value" '
        $1 == id { $field = value ""; found++ } { print } END { exit (found != 1) }
    ' "$table" > "$table.new" || fail "could not change fixture pin $id"
    actual=$(awk -F '\t' -v id="$id" -v field="$field" '$1 == id { print $field }' "$table.new")
    [[ $actual == "$value" ]] || fail "fixture field $field for $id was not written verbatim"
    mv "$table.new" "$table" || fail 'could not update fixture pins'
}

assert_preserved_user_data() {
    grep -Fxq 'operator-owned Go' "$case_dir/host/usr/local/go/owner-marker" 2>/dev/null || fail 'working system Go directory lost'
    cmp -s "$case_dir/archives/go/bin/go" "$case_dir/host/usr/local/go/bin/go" || fail 'working system Go lost'
    [[ $(<"$xui_folder/x-ui.db") == 'existing DB' ]] || fail 'database changed'
    [[ $(<"$xui_folder/bin/config.json") == 'existing config' ]] || fail 'Xray config changed'
    [[ $(<"$xui_service/x-ui.service") == 'previous system unit' ]] || fail 'installed unit changed before finalization'
    ! grep -Fxq 'queried stale Xray' "$calls" || fail 'executed the unverified installed Xray'
    ! grep -Eq '^system Go removal attempted|^curl .*fixture/standalone' "$calls" || fail 'touched system Go or entered the release fallback'
}

run_failure() (
    local kind=$1 scenario=$2 rc=0 diagnostic pins no_call='' must_call='' restart=0
    local expected_geo='OLD GEO' expected_geosite=''
    local arch_fixture=amd64
    local case_dir="$scratch/$kind-$scenario"
    prepare_case "$kind"
    pins="$SCRIPT_DIR/tools/s01/artifacts.tsv"
    export SYSTEM_GO_VERSION=go1.27.5
    case $scenario in
        xray-digest) XUI_DEBUG_MODE=1; diagnostic='xray-linux-amd64: SHA-256 mismatch'; no_call='^unzip$'; must_call='/Xray-linux-64\.zip$' ;;
        xray-truncated) diagnostic='xray-linux-amd64: size mismatch'; no_call='^unzip$'; must_call='/Xray-linux-64\.zip$' ;;
        xray-missing-bin)
            repin_fixture xray-linux-amd64 "$case_dir/xray-missing.zip"
            diagnostic='Xray ZIP has no usable xray'; no_call='^go build'; must_call='^unzip$' ;;
        go-truncated) SYSTEM_GO_VERSION=go1.20.0; diagnostic='go-linux-amd64: size mismatch'; no_call='^tar$'; must_call='go1\.27\.5\.linux-amd64\.tar\.gz$' ;;
        go-digest) diagnostic='go-linux-amd64: SHA-256 mismatch'; no_call='^tar$'; must_call='go1\.27\.5\.linux-amd64\.tar\.gz$' ;;
        go-missing-bin)
            repin_fixture go-linux-amd64 "$case_dir/go-missing.tar.gz"
            diagnostic='Go archive has no usable go/bin/go'; no_call='^go build'; must_call='^tar$' ;;
        geo-digest) diagnostic='geoip.dat: SHA-256 mismatch'; must_call='/202612300323/geoip\.dat$' ;;
        geo-truncated) diagnostic='geoip.dat: size mismatch'; must_call='/202612300323/geoip\.dat$' ;;
        geo-transport)
            printf 'LAST GOOD GEOSITE\n' > "$xui_folder/bin/geosite.dat"
            expected_geosite='LAST GOOD GEOSITE'
            diagnostic='geosite.dat: transport failed'; must_call='/202612300323/geosite\.dat$' ;;
        build-failure) diagnostic='go build failed'; must_call='^go build' ;;
        stop-failure) diagnostic='could not stop existing service'; restart=1; no_call='^publish' ;;
        publish-failure|publish-raced-geo)
            diagnostic='cannot publish bin/geoip.dat'; must_call='^injected failed publish$'; restart=1
            if [[ $scenario == publish-raced-geo ]]; then expected_geo='LAST GOOD GEO'; fi ;;
        geo-changed-at-stop)
            cp "$case_dir/geo" "$xui_folder/bin/geosite.dat"
            diagnostic='geosite.dat: changed before publication'; must_call='^changed cached GeoSite during stop$'
            expected_geosite='BAD GEO'; restart=1; no_call='^publish' ;;
        interrupted) diagnostic='no release fallback'; must_call='^injected TERM after Xray rename$'; restart=1 ;;
        missing-helper|foreign-helper)
            rm -f "$SCRIPT_DIR/tools/s01/source-build.sh"
            mkdir -p "$case_dir/tools/s01"
            # shellcheck disable=SC2016
            printf 'printf "called foreign helper\\n" >> "$calls"\n' > "$case_dir/tools/s01/source-build.sh"
            if [[ $scenario == foreign-helper ]]; then
                ln -s "$case_dir/tools/s01/source-build.sh" "$SCRIPT_DIR/tools/s01/source-build.sh"
            fi
            diagnostic='source-build helper missing'; no_call='^curl|^called foreign helper$' ;;
        missing-manifest) rm "$pins"; diagnostic='manifest missing'; no_call='^curl' ;;
        geo-tag-short|geo-tag-11|geo-tag-13|geo-tag-nondigit)
            local id tag url
            case $scenario in
                geo-tag-short) id=geoip.dat; tag=1 ;;
                geo-tag-11) id=geosite_IR.dat; tag=12345678901 ;;
                geo-tag-13) id=geosite_RU.dat; tag=1234567890123 ;;
                geo-tag-nondigit) id=geoip_RU.dat; tag=12345678901x ;;
            esac
            url=$(awk -F '\t' -v id="$id" '$1 == id { print $4 }' "$pins")
            rewrite_pin_field "$id" 4 "${url%/*/*}/${tag}/${url##*/}"
            diagnostic="manifest unexpected ID or URL: $id"; no_call='^curl' ;;
        size-overflow|size-overflow-long|size-zero|size-leading-zero)
            local bytes
            case $scenario in
                size-overflow) bytes=9223372036854775808 ;;
                size-overflow-long) bytes=92233720368547758080 ;;
                size-zero) bytes=0 ;;
                size-leading-zero) bytes=01 ;;
            esac
            # The Windows row is never used by either source entrypoint.
            rewrite_pin_field xray-windows-amd64 3 "$bytes"
            case $scenario in
                size-overflow*) diagnostic='manifest byte count out of range: xray-windows-amd64' ;;
                *) diagnostic='manifest malformed at line' ;;
            esac
            no_call='^curl' ;;
        missing-row|duplicate|wrong-url|wrong-geo-name|http-url|bad-hash|crlf|no-lf|nul)
            case $scenario in
                missing-row) awk 'NR > 1' "$pins" > "$pins.new"; diagnostic='manifest missing entries' ;;
                duplicate) awk 'NR == 1 { print } { print }' "$pins" > "$pins.new"; diagnostic='manifest duplicate' ;;
                wrong-url) sed 's@/Xray-linux-64.zip$@/Xray-linux-32.zip@' "$pins" > "$pins.new"; diagnostic='manifest unexpected ID or URL: xray-linux-amd64' ;;
                wrong-geo-name) sed '1s@/geoip.dat$@/geosite.dat@' "$pins" > "$pins.new"; diagnostic='manifest unexpected ID or URL: geoip.dat' ;;
                http-url) sed '1s@https://@http://@' "$pins" > "$pins.new"; diagnostic='manifest unexpected ID or URL: geoip.dat' ;;
                bad-hash) sed $'1s/\t[0-9a-f]/\tX/' "$pins" > "$pins.new"; diagnostic='manifest malformed at line 1' ;;
                crlf) sed $'1s/$/\r/' "$pins" > "$pins.new"; diagnostic='manifest malformed at line 1' ;;
                no-lf) dd if="$pins" of="$pins.new" bs=1 count="$(($(wc -c < "$pins") - 1))" status=none; diagnostic='manifest missing final LF' ;;
                nul) { printf '\0'; cat "$pins"; } > "$pins.new"; diagnostic='manifest contains NUL' ;;
            esac
            mv "$pins.new" "$pins"
            no_call='^curl' ;;
        wrong-go-version) printf 'go 1.27.6\n' > "$SCRIPT_DIR/go.mod"; diagnostic='manifest unexpected ID or URL: go-linux-386'; no_call='^curl' ;;
        unsupported) arch_fixture=armv5; diagnostic='no pinned Go for Linux architecture: armv5'; no_call='^curl' ;;
        *) fail "unknown case $scenario" ;;
    esac
    (run_entry) > "$case_dir/output" 2>&1 || rc=$?
    local problem=0
    if [[ $rc == 0 ]]; then printf '%s: accepted %s\n' "$kind" "$scenario" >&2; problem=1; fi
    if ! cmp -s "$case_dir/old-panel" "$xui_folder/x-ui"; then printf '%s: working panel replaced\n' "$kind" >&2; problem=1; fi
    if ! cmp -s "$case_dir/old-xray" "$xui_folder/bin/xray-linux-amd64"; then printf '%s: working Xray replaced\n' "$kind" >&2; problem=1; fi
    if [[ $(<"$xui_folder/bin/geoip.dat") != "$expected_geo" ]]; then printf '%s: working GeoIP replaced\n' "$kind" >&2; problem=1; fi
    if ! (assert_preserved_user_data); then problem=1; fi
    if [[ $restart == 1 ]]; then
        if ! grep -Fxq 'systemctl start x-ui' "$calls"; then printf '%s: did not resume old service\n' "$kind" >&2; problem=1; fi
    elif grep -Eq '^systemctl (stop|disable)|^rc-service .* stop' "$calls"; then
        printf '%s: stopped service before validation completed\n' "$kind" >&2; problem=1
    fi
    if [[ -n $must_call ]] && ! grep -Eq "$must_call" "$calls"; then printf '%s: did not reach %s\n' "$kind" "$must_call" >&2; problem=1; fi
    if [[ -n $no_call ]] && grep -Eq "$no_call" "$calls"; then printf '%s: unexpectedly reached %s\n' "$kind" "$no_call" >&2; problem=1; fi
    if [[ -n $expected_geosite ]]; then
        if [[ $(<"$xui_folder/bin/geosite.dat") != "$expected_geosite" ]]; then printf '%s: working GeoSite replaced\n' "$kind" >&2; problem=1; fi
    elif [[ -e $xui_folder/bin/geosite.dat ]]; then
        printf '%s: partially published GeoSite\n' "$kind" >&2; problem=1
    fi
    if [[ ! -f $xui_folder/x-ui.service ]]; then printf '%s: lost generic service template\n' "$kind" >&2; problem=1; fi
    shopt -s nullglob
    local -a leftovers=("$TMPDIR"/* "$xui_folder"/.s01-* "$xui_folder/bin"/.s01-*)
    if ((${#leftovers[@]})); then printf '%s: temporary files left: %s\n' "$kind" "${leftovers[*]}" >&2; problem=1; fi
    if ! grep -Fq "$diagnostic" "$case_dir/output"; then printf '%s: missing diagnostic %s\n' "$kind" "$diagnostic" >&2; problem=1; fi
    if [[ $problem != 0 ]]; then
        cat "$calls" "$case_dir/output" >&2
        fail "$kind/$scenario"
    fi
    printf 'PASS %s/%s\n' "$kind" "$scenario"
)

run_success() (
    local kind=$1 scenario=$2 arch_fixture=$3 build_arch=$3 arm='' suffix goarch=$3
    local case_dir="$scratch/$kind-$scenario-$3"
    prepare_case "$kind"
    case $scenario in
        size-one) [[ $(wc -c < "$case_dir/geo") == 1 ]] || fail 'expected a one-byte geo fixture' ;;
        size-max) rewrite_pin_field xray-windows-amd64 3 9223372036854775807 ;;
    esac
    case $arch_fixture in
        amd64) suffix=64 ;;
        386) suffix=32 ;;
        arm64) suffix=arm64-v8a ;;
        s390x) suffix=s390x ;;
        armv6) suffix=arm32-v6; build_arch=arm; goarch=armv6l; arm=6 ;;
        armv7) suffix=arm32-v7a; build_arch=arm; goarch=armv6l; arm=7 ;;
        *) fail 'fixture architecture unknown' ;;
    esac
    local xray_name=xray-linux-$build_arch id
    cp "$case_dir/old-xray" "$xui_folder/bin/$xray_name"
    if [[ $build_arch == arm ]]; then
        cp "$case_dir/old-xray" "$xui_folder/bin/xray-linux-$arch_fixture"
    fi
    if [[ $scenario == first-install ]]; then rm "$xui_folder/x-ui"; fi
    rmdir "$SCRIPT_DIR/.git"
    printf 'gitdir: fixture-worktree\n' > "$SCRIPT_DIR/.git"
    mkdir -p "$SCRIPT_DIR/build/bin"
    cp "$case_dir/old-xray" "$SCRIPT_DIR/build/bin/$xray_name"
    cp "$case_dir/geo" "$xui_folder/bin/geosite.dat"
    export XUI_DEBUG_MODE=1 GOTOOLCHAIN=auto GOENV="$HOME/go-env" GOROOT="$case_dir/host/usr/local/go" GOARCH=amd64
    printf 'GOTOOLCHAIN=auto\n' > "$GOENV"
    if ! (run_entry) > "$case_dir/output" 2>&1; then
        cat "$calls" "$case_dir/output" >&2
        fail "$kind/$scenario/$arch_fixture did not complete"
    fi
    assert_preserved_user_data
    [[ $(<"$GOENV") == GOTOOLCHAIN=auto ]] || fail 'wrote persistent Go preferences'
    if [[ ! -x $xui_folder/bin/$xray_name ]] || ! cmp -s "$xui_folder/bin/$xray_name" "$case_dir/archives/good/xray"; then
        fail 'runtime Xray is not the verified member'
    fi
    if [[ $build_arch == arm ]]; then
        cmp -s "$case_dir/old-xray" "$xui_folder/bin/xray-linux-$arch_fixture" || fail 'stale ARM alias was moved over runtime Xray'
    fi
    if [[ ! -x $xui_folder/x-ui ]] || ! grep -Fq 'verified build fixture' "$xui_folder/x-ui"; then
        fail 'panel build did not publish'
    fi
    cmp -s "$xui_folder/bin/LICENSE" "$case_dir/archives/good/LICENSE" || fail 'pinned Xray license not preserved'
    for id in geoip.dat geosite.dat geoip_IR.dat geosite_IR.dat geoip_RU.dat geosite_RU.dat; do
        cmp -s "$case_dir/geo" "$xui_folder/bin/$id" || fail "$id is not pinned"
    done
    ! grep -Fxq 'curl https://github.com/Loyalsoldier/v2ray-rules-dat/releases/download/202612300323/geosite.dat' "$calls" || fail 're-downloaded matching geosite.dat'
    grep -Fxq "curl https://go.dev/dl/go1.27.5.linux-$goarch.tar.gz" "$calls" || fail 'wrong Go selection'
    grep -Fxq "curl https://github.com/XTLS/Xray-core/releases/download/v26.12.22/Xray-linux-$suffix.zip" "$calls" || fail 'wrong Xray selection'
    ! grep -Fxq 'curl not restricted to HTTPS with config disabled' "$calls" || fail 'pinned transport did not restrict HTTPS'
    grep -Eq "^go build $TMPDIR/xui-source\.[[:alnum:]]+/go/bin/go GOTOOLCHAIN=local GOENV=off GOARCH=$build_arch GOARM=$arm$" "$calls" || fail 'did not build with the private scoped toolchain'
    grep -Eq '^(install finalize|update footer) fixture-version$' "$calls" || fail 'source build was not handed to finalization'
    if [[ $scenario == first-install ]]; then
        ! grep -Fxq 'systemctl stop x-ui' "$calls" || fail 'stopped an inactive service'
    else
        awk '/^go build / { built=1 } /^systemctl stop x-ui$/ && built { stopped=1 }
            END { exit !stopped }' "$calls" || fail 'service stopped before successful build'
    fi
    shopt -s nullglob
    local -a root_previous=("$xui_folder"/.s01-rollback.*/previous) bin_previous=("$xui_folder/bin"/.s01-rollback.*/previous) temporary=("$TMPDIR"/*)
    ((${#root_previous[@]} == 1 && ${#bin_previous[@]} == 1 && ${#temporary[@]} == 0)) || fail 'wrong backup or temporary directory count'
    if [[ $scenario != first-install ]]; then
        cmp -s "$case_dir/old-panel" "${root_previous[0]}/x-ui" && [[ -x ${root_previous[0]}/x-ui ]] || fail 'panel rollback file missing'
    fi
    cmp -s "$case_dir/old-xray" "${bin_previous[0]}/$xray_name" && [[ -x ${bin_previous[0]}/$xray_name ]] || fail 'Xray rollback file missing'
    [[ $(<"${bin_previous[0]}/geoip.dat") == 'OLD GEO' ]] || fail 'previous GeoIP not preserved'
    printf 'PASS %s/%s/%s\n' "$kind" "$scenario" "$arch_fixture"
)

run_module() (
    local kind=$1 variant=$2 suffix=${3:-} scenario=module-$2 rc=0
    local case_dir mod directive version expected_call='' diagnostic='invalid go.mod version'
    case_dir=$(mktemp -d -- "$scratch/$kind-module.XXXXXXXX") || fail 'module fixture directory'
    prepare_case "$kind"
    mod=$SCRIPT_DIR/go.mod
    directive=$(<"$mod")
    version=${directive#go }
    case $variant in
        lf) printf 'module example.invalid/fixture\n\n%s\n' "$directive" > "$mod" ;;
        crlf) printf 'module example.invalid/fixture\r\n\r\n%s\r\n' "$directive" > "$mod" ;;
        indent) printf '\t go\t %s \t\n' "$version" > "$mod" ;;
        no-final-lf) printf '%s' "$directive" > "$mod" ;;
        lookalikes)
            printf '%s\n' '// go 1.1.1' '//go(' "toolchain go$version" "$directive" 'require (' \
                '    go.uber.org/atomic v1.11.0' '    golang.org/x/sys v0.1.0' '    go-tools.example/fixture v1.0.0' ')' > "$mod" ;;
        absent) rm -- "$mod" ;;
        missing) printf 'module example.invalid/fixture\n' > "$mod" ;;
        bare) printf 'go\n' > "$mod" ;;
        short) printf 'go 1.27\n' > "$mod" ;;
        disagreement) printf 'go 1.27.4\n' > "$mod"; diagnostic='manifest unexpected ID or URL: go-linux-386' ;;
        extra-field) printf '%s bad\n' "$directive" > "$mod" ;;
        double) printf '%s\n' "$directive" "$directive" > "$mod" ;;
        double-crlf) printf '%s\r\n' "$directive" "$directive" > "$mod" ;;
        before) printf '\tgo%s\r\n%s\n' "$suffix" "$directive" > "$mod"; scenario+="-go$suffix" ;;
        after) printf '%s\ngo%s\n' "$directive" "$suffix" > "$mod"; scenario+="-go$suffix" ;;
        unused-go-version)
            rewrite_pin_field go-linux-s390x 4 'https://go.dev/dl/go1.27.4.linux-s390x.tar.gz'
            diagnostic='manifest unexpected ID or URL: go-linux-s390x' ;;
        *) fail "unknown module case $variant" ;;
    esac
    case $variant in
        lf|crlf|indent|no-final-lf|lookalikes)
            expected_call="curl https://go.dev/dl/go${version}.linux-amd64.tar.gz"
            diagnostic='go-linux-amd64: transport failed' ;;
    esac
    # Stop at the first synthetic request. Call the actual source entry even
    # for the absent file case (a checkout detected just before it vanished).
    curl() { note "curl ${!#}"; return 86; }
    ("${kind}_x-ui_from_source") > "$case_dir/output" 2>&1 || rc=$?
    if [[ $rc != 1 || $(<"$calls") != "$expected_call" ]] || ! grep -Fq "$diagnostic" "$case_dir/output"; then
        printf 'Expected %s with exit 1; got exit %s\n' "${expected_call:-no transport}" "$rc" >&2
        cat "$calls" "$case_dir/output" >&2
        fail "$kind/$scenario"
    fi
    shopt -s nullglob
    local -a leftovers=("$TMPDIR"/* "$xui_folder"/.s01-* "$xui_folder/bin"/.s01-*)
    ((${#leftovers[@]} == 0)) || fail "$kind/$scenario left temporary files"
    printf 'PASS %s/%s\n' "$kind" "$scenario"
)

run_standalone() (
    local kind=$1 scenario=$2 rc=0
    local case_dir="$scratch/$kind-$scenario"
    prepare_case "$kind"
    rm -f "$SCRIPT_DIR/tools/s01/source-build.sh"
    if [[ $scenario == release-file ]]; then
        rmdir "$SCRIPT_DIR/.git"
    else
        # A process substitution must not select the checkout even with the
        # right files beside the working directory.
        cd "$SCRIPT_DIR"
        # shellcheck disable=SC1090
        source <(extract "$scripts/$kind.sh" is_local_source_install)
    fi
    ! is_local_source_install || fail 'misdetected standalone bootstrap'
    (run_entry) > "$case_dir/output" 2>&1 || rc=$?
    if [[ $rc == 0 ]] || ! grep -Fxq 'curl https://api.github.com/repos/fixture/standalone/releases/latest' "$calls"; then
        fail 'standalone path did not reach mocked release transport'
    fi
    ! grep -Fq 'S01:' "$case_dir/output" || fail 'standalone path attempted to load source helper'
    printf 'PASS %s/%s\n' "$kind" "$scenario"
)

run_handoff() (
    local kind=install scenario=handoff rc=0
    local case_dir="$scratch/$kind-$scenario"
    prepare_case "$kind"
    touch_fixture() { printf '%s\n' '# fixture, not executed' > "$1"; }
    touch_fixture "$SCRIPT_DIR/update.sh"
    touch_fixture "$case_dir/update.sh"
    bash() { note "handoff $1 ${2:-}"; return 7; }
    (check_existing_install --beta </dev/null) > "$case_dir/output" 2>&1 || rc=$?
    if [[ $rc != 7 ]] || ! grep -Fxq "handoff $SCRIPT_DIR/update.sh --beta" "$calls"; then
        cat "$calls" "$case_dir/output" >&2
        fail 'install/handoff: local updater was not selected from the checkout'
    fi
    printf 'PASS install/handoff\n'
)

selected() {
    local name=$1 request; shift
    (($#)) || return 0
    for request; do [[ $request != "$name" ]] || return 0; done
    return 1
}

failures=0 matched=0
for kind in install update; do
    for scenario in xray-digest xray-truncated xray-missing-bin go-digest go-truncated go-missing-bin \
        geo-digest geo-truncated geo-transport geo-changed-at-stop build-failure stop-failure \
        publish-failure publish-raced-geo interrupted \
        missing-helper foreign-helper missing-manifest missing-row duplicate wrong-url wrong-geo-name \
        geo-tag-short geo-tag-11 geo-tag-13 geo-tag-nondigit size-overflow size-overflow-long size-zero size-leading-zero \
        http-url bad-hash crlf no-lf nul wrong-go-version unsupported; do
        selected "$scenario" "$@" || continue
        matched=1
        run_failure "$kind" "$scenario" || failures=1
    done
    if selected module "$@"; then
        matched=1
        for variant in lf crlf indent no-final-lf lookalikes absent missing bare short disagreement \
            extra-field double double-crlf unused-go-version; do
            run_module "$kind" "$variant" || failures=1
        done
        for suffix in '//comment' '(' ')' '[' ']' '{' '}' ',' '/*comment*/'; do
            run_module "$kind" before "$suffix" || failures=1
            run_module "$kind" after "$suffix" || failures=1
        done
    fi
    if selected verified "$@"; then
        matched=1
        for cpu in amd64 386 arm64 armv6 armv7 s390x; do
            run_success "$kind" verified "$cpu" || failures=1
        done
    fi
    for scenario in size-one size-max; do
        selected "$scenario" "$@" || continue
        matched=1
        run_success "$kind" "$scenario" amd64 || failures=1
    done
    for scenario in release-file release-pipe; do
        selected "$scenario" "$@" || continue
        matched=1
        run_standalone "$kind" "$scenario" || failures=1
    done
done
if selected first-install "$@"; then matched=1; run_success install first-install amd64 || failures=1; fi
if selected handoff "$@"; then matched=1; run_handoff || failures=1; fi
[[ $matched == 1 ]] || fail 'no matching test cases'
exit "$failures"
