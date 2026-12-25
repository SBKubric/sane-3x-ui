"""Typed B0 selectors; never emit verbatim shell/YAML lines or execute them."""

import re


PANEL_INSTALL = {"install.sh", "update.sh", "x-ui.sh"}
PLAIN_BUILD_PATHS = PANEL_INSTALL | {"Dockerfile", "Dockerfile.mon-client", "DockerInit.sh", "Makefile"}
GITHUB_RELEASE = (
    r"https://(?:github\.com/|api\.github\.com/repos/)"
    r"(XTLS/Xray-core|Loyalsoldier/v2ray-rules-dat|chocolate4u/Iran-v2ray-rules|"
    r"runetfreedom/russia-v2ray-rules-dat|dolonet/mtg-multi|9seconds/mtg)"
    r"/releases(?:/download/(v?[0-9][\w.-]*)|/(latest))?(?=[/\s\x22\x27?]|$)"
)
LEGACY_REPO = r"\b(SBKubric/3ax-ui-(?:proxy|monitoring|orchestrator))\b"
MSYS2_PACKAGE = re.compile(r"""(?<![^\s\[,'"])mingw-w64-[a-z0-9][a-z0-9._+-]*(?=$|[\s\],'"])""")
IMAGE = r"([a-z0-9][a-z0-9./_-]*(?::[0-9]+/[a-z0-9./_-]+)?)(?::([\w.-]+))?(?:@(sha256:[a-f0-9]{64}))?"
VERSION = r"([0-9]+(?:\.[0-9]+){2}(?:[-+][\w.-]+)?)"


def selector_kind(selector):
    if selector is None:
        return "unresolved"
    if re.fullmatch(r"(?:sha256:[a-f0-9]{64}|[a-f0-9]{40})", selector):
        return "digest_or_commit"
    if re.fullmatch(r"v?\d+(?:\.\d+)+(?:[-+][\w.-]+)?", selector):
        return "version"
    return "floating"


def package_tokens(args):
    # Cut at shell operators; no substitutions, source evaluation or env interpolation.
    args = re.split(r"\s+(?:[&|;<>]|[0-9]+>)", args, maxsplit=1)[0].strip()
    args = re.sub(r"linux-headers-\$\(uname -r\)", "linux-headers-${kernel_release}", args)
    for token in args.split():
        if token.startswith("-") and re.fullmatch(r"--?[\w-]+", token):
            continue
        package = re.fullmatch(r"([a-z0-9][a-z0-9.+_-]*)(?:=([\w.:+~-]+))?", token)
        if package:
            yield package[1], package[2]
        elif token == "linux-headers-${kernel_release}":
            yield "linux-headers", None
        else:
            # Complex tokens aren't allowed as evidence, including arbitrary URI and variables.
            return


def split_comment(line, *, shell=False):
    """Split unquoted # comments in the supported build-metadata syntax."""
    quote = None
    escaped = False
    boundary = True
    for i, char in enumerate(line):
        if escaped:
            escaped = False
        elif char == "\\" and quote != "'":
            escaped = True
        elif quote:
            if char == quote:
                quote = None
        elif char in {"'", '"'}:
            quote = char
        elif char == "#" and boundary:
            return line[:i], line[i + 1:]
        else:
            boundary = char.isspace() or (shell and char in ";&|()")
            continue
        boundary = False
    return line, ""


def build_references(inputs, text):
    rows = []
    paths = sorted(p for p in inputs if p in PLAIN_BUILD_PATHS or p.startswith(".github/workflows/"))
    for path in paths:
        lines = text(path).splitlines()
        workflow = path.startswith(".github/workflows/")
        docker = path in {"Dockerfile", "Dockerfile.mon-client"}
        emitted = set()

        def add(kind, name, selector=None, *, manager=None, stage=None):
            key = (n, kind, name, selector, manager, stage)
            if key not in emitted:
                resolution = ("literal" if selector is not None and kind in {"artifact_pattern", "build_setting"}
                              else selector_kind(selector))
                rows.append({"kind": kind, "name": name, "selector": selector,
                             "selector_kind": resolution, "source": {"path": path, "line": n}})
                if manager:
                    rows[-1]["manager"] = manager
                if stage:
                    rows[-1]["stage"] = stage
                emitted.add(key)

        package_outputs = None
        docker_env_continuation = False
        for n, raw_line in enumerate(lines, 1):
            if docker and (docker_env_continuation or re.match(r"^\s*ENV\b", raw_line)):
                docker_env_continuation = raw_line.rstrip().endswith("\\")
                continue
            shell = (path.endswith(".sh") or (path == "Makefile" and raw_line.startswith("\t"))
                     or (docker and re.match(r"^\s*RUN\s", raw_line) is not None))
            line, comment = split_comment(raw_line, shell=shell)
            for name in re.findall(LEGACY_REPO, comment):
                add("legacy_project_doc_ref", name)
            if not line.strip():
                continue
            if workflow:
                uses = re.fullmatch(r"\s*(?:-\s+)?uses:\s*([\w./-]+)@([\w./-]+)\s*(?:#.*)?", line)
                if uses:
                    add("github_action", *uses.groups())
                setup = re.fullmatch(r'''\s*(go|node|python)-version:\s*["']?([0-9]+(?:\.[0-9]+)*)["']?\s*(?:#.*)?''', line)
                if setup:
                    add("toolchain", *setup.groups())
                if re.fullmatch(r"\s*go-version-file:\s*go\.mod\s*(?:#.*)?", line):
                    add("toolchain_source", "go.mod")
                runner = re.fullmatch(r"\s*runs-on:\s*((?:ubuntu|windows|macos)-[\w.-]+)\s*(?:#.*)?", line)
                if runner:
                    add("ci_runner", runner[1])
                tool = re.search(r"\bgo (?:run|install) (honnef\.co/go/tools/cmd/staticcheck)@([\w.-]+)", line)
                if tool:
                    add("build_tool", *tool.groups())
                if re.search(r"--musl--stable-.*sort -r.*head -n1", line):
                    add("build_tool", "musl Bootlin", "stable-latest")
                arch = re.search(r'''\bBOOTLIN_ARCH=["']?([a-z0-9-]+)\b''', line)
                if arch:
                    add("bootlin_target", arch[1])
                for pkg in MSYS2_PACKAGE.findall(line):
                    add("os_package", pkg, manager="msys2")
                output_loop = re.fullmatch(r"\s*for b in (mon-server) (mon-client); do\s*", line)
                if output_loop:
                    package_outputs = (n, output_loop.groups())
                if (package_outputs and package_outputs[0] == n - 1
                        and re.fullmatch(r'\s*tar -czf "\$b-linux-amd64\.tar\.gz" "\$b"\s*', line)):
                    for component in package_outputs[1]:
                        add("artifact_pattern", f"{component}-linux-amd64.tar.gz", "$b-linux-amd64.tar.gz")
                        rows[-1]["source"]["context_line"] = package_outputs[0]
            if docker or workflow:
                image_prefix = r"\s*FROM\s+" if docker else r"\s*container:\s+"
                image = re.fullmatch(image_prefix + IMAGE + r"(?:\s+(?i:AS)\s+([a-z0-9-]+))?\s*", line)
                if image:
                    name, tag, digest, stage = image.groups()
                    add("container_image", name, digest or tag or "latest", stage=stage)
            for name in re.findall(LEGACY_REPO, line):
                add("legacy_project_ref", name)
            if "github.com/coinman-dev/3ax-ui/v2/config" in line:
                add("upstream_module_ref", "github.com/coinman-dev/3ax-ui/v2")
            for project, version, latest in re.findall(GITHUB_RELEASE, line):
                add("external_release", project, version or latest or None)
            if path in PANEL_INSTALL:
                xray = re.search(r'''\bXRAY_VER=["'](\d+(?:\.\d+){2})["']''', line)
                if xray:
                    add("external_release", "XTLS/Xray-core", xray[1])
                default_repo = re.search(r"\$\{XUI_REPO:-(SBKubric/(?:sane-3x-ui|3ax-ui-proxy))\}", line)
                if default_repo:
                    add("release_repository_default", default_repo[1])
                if "https://github.com/amnezia-vpn/amneziawg-linux-kernel-module" in line:
                    add("external_source", "amnezia-vpn/amneziawg-linux-kernel-module")
                if re.search(r"\badd-apt-repository\s+-y\s+ppa:amnezia/ppa\b", line):
                    add("os_package_source", "ppa:amnezia/ppa")
            for token in re.findall(r"\b(?:GOOS=(?:linux|windows)|GOARCH=(?:amd64|arm|arm64|386|s390x)|CGO_ENABLED=[01]|CC=x86_64-w64-mingw32-gcc)\b", line):
                name, setting = token.split("=")
                add("build_setting", name, setting)
            for name in re.findall(r"\b(?:x-ui-linux-\$\{\{ matrix\.platform \}\}\.tar\.gz|x-ui-windows-amd64\.zip|mon-(?:server|client)-linux-amd64\.tar\.gz)", line):
                add("artifact_pattern", name, name if "${{" in name else None)
            install = re.search(r"(?:^\s*(?:(?:RUN|if|sudo|run:)\s+)*|&&\s+)"
                                r"(?:(apt(?:-get)?|dnf)\s+install|((?:apk)(?:\s+--[\w-]+)*)\s+add)\s+(.*)", line)
            if install:
                manager = install[1] or "apk"
                args = install[3].rstrip()
                nxt = n
                while args.endswith("\\") and nxt < len(lines):
                    args = args[:-1] + " " + lines[nxt].strip()
                    nxt += 1
                for package, version in package_tokens(args):
                    add("os_package", package, version, manager=manager)
    return rows


# Patterns are for versions attributable to an individual B0 file, not its peers.
# For minified exports, bind the value to the known library export, not any semver.
PANEL_MARKERS = {
    "ant-design-vue/antd.min.css": rf"\bant-design-vue v{VERSION}\b",
    "ant-design-vue/antd.min.js": rf'"name":"ant-design-vue","version":"{VERSION}"',
    "axios/axios.min.js": rf"\bAxios v{VERSION} Copyright",
    "codemirror/codemirror.min.js": rf'\boD\.version="{VERSION}",oD\b',
    "codemirror/jshint.js": rf"^/\*! {VERSION} \*/\s*var JSHINT\b",
    "moment/moment.min.js": rf'\b_\.version="{VERSION}",H=R,_\.fn=',
    "otpauth/otpauth.umd.min.js": rf"^//! otpauth {VERSION} \|",
    "qrcode/qrious2.min.js": rf"^/\*\s*QRious v{VERSION}\s*\|",
    "uri/URI.min.js": rf"\bURI\.js v{VERSION} http://medialize\.github\.io/URI\.js/",
    "vue/vue.min.js": rf"\bVue\.js v{VERSION}\b",
}
MONITORING_MARKERS = {
    "vue.global.prod.js": (rf'\blet Bs="{VERSION}",Us=', r"\be\.version=Bs\b"),
    "antd.min.js": (rf'\b5027:function\(e,t,n\)\{{"use strict";n\.d\(t,\{{Z:function\(\)\{{return o\}}\}}\);var o="{VERSION}"',
                    r"\bhL=n\(5027\)", r"\bversion:function\(\)\{return hL\.Z\}"),
}


def classify_asset(relative, panel):
    if panel:
        prefix = relative.split("/", 1)[0]
        if prefix == "codemirror" and relative in {"codemirror/jshint.js", "codemirror/jsonlint.js"}:
            return relative.split("/")[1].removesuffix(".js")
        if relative == "moment/moment-jalali.min.js":
            return "moment-jalali"
        prefixes = {"ant-design-vue", "axios", "codemirror", "moment", "otpauth", "persian-datepicker", "qs", "vue"}
        if prefix in prefixes:
            return prefix
        return {"qrcode/qrious2.min.js": "qrious (fork)", "uri/URI.min.js": "URI.js",
                "Vazirmatn-UI-NL-Regular.woff2": "Vazirmatn"}.get(relative)
    if re.fullmatch(r"dayjs(?:-[a-zA-Z]+)?\.min\.js", relative):
        return "dayjs"
    return {"vue.global.prod.js": "vue", "antd.min.js": "ant-design-vue", "antd.min.css": "ant-design-vue"}.get(relative)


def assets(inputs, text, *, panel):
    rows = {}
    markers = PANEL_MARKERS if panel else MONITORING_MARKERS
    for path in sorted(p for p in inputs if p.startswith("web/assets/")):
        relative = path.removeprefix("web/assets/")
        name = classify_asset(relative, panel)
        first_party = (relative.startswith(("js/", "css/")) if panel
                       else re.fullmatch(r"(?:app\.(?:js|css)|page-[a-z]+\.js)", relative))
        kind = "vendored_named" if name else "first_party_source" if first_party else "unclassified"
        row = {"kind": kind, "name": name, "version": None,
               "version_status": "not_applicable" if first_party else "unknown"}
        if relative in markers:
            raw_patterns = markers[relative]
            patterns = (raw_patterns,) if isinstance(raw_patterns, str) else raw_patterns
            data = text(path)
            hits = list(re.finditer(patterns[0], data))
            if len(hits) == 1 and all(re.search(pattern, data) for pattern in patterns[1:]):
                row.update(version=hits[0][1], version_status="embedded_marker",
                           marker_line=data.count("\n", 0, hits[0].start()) + 1)
        rows[path] = row
    return rows
