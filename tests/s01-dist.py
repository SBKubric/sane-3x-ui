#!/usr/bin/env python3
"""Offline distribution checks: TMPDIR=/path/to/scratch python3 -IB tests/s01-dist.py -v"""

import hashlib
import io
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest
import zipfile

ROOT = Path(__file__).resolve().parents[1]
FIXTURE_GO_VERSION = "99.1.2"
GO_LINUX_ARCHES = ("386", "amd64", "arm64", "armv6l", "s390x")
XRAY = {
    "linux-386": "linux-32",
    "linux-amd64": "linux-64",
    "linux-arm64": "linux-arm64-v8a",
    "linux-armv5": "linux-arm32-v5",
    "linux-armv6": "linux-arm32-v6",
    "linux-armv7": "linux-arm32-v7a",
    "linux-s390x": "linux-s390x",
    "windows-amd64": "windows-64",
}
GEO = {
    "": "Loyalsoldier/v2ray-rules-dat",
    "_IR": "Chocolate4U/Iran-v2ray-rules",
    "_RU": "runetfreedom/russia-v2ray-rules-dat",
}
CURL = """
import json, os, sys
from pathlib import Path

args = sys.argv[1:]
url = args[-1]
root = Path(os.environ['FIXTURE_ROOT'])
if '--output' in args:
    assert args[:1] == ['--disable']
    for flag in ('--proto', '--proto-redir'):
        assert args[args.index(flag) + 1] == '=https'
    dest = Path(args[args.index('--output') + 1])
else:  # Let the legacy Docker script reach unpacking on the same fixtures.
    dest = Path(args[1] if args[0] == '-sfLRo' else url.rsplit('/', 1)[1])
assert dest.resolve().is_relative_to(root), dest
with (root / 'requests').open('a') as log:
    log.write(url + '\\n')
source = json.loads((root / 'urls.json').read_text()).get(url)
if source is None:
    sys.exit(22)
dest.write_bytes((root / 'payloads' / source).read_bytes())
if url == os.environ.get('FIXTURE_FAIL_URL'):
    sys.exit(18)
"""


def make_zip(members):
    archive = io.BytesIO()
    with zipfile.ZipFile(archive, "w") as z:
        for name, data in members.items():
            z.writestr(zipfile.ZipInfo(name), data, compress_type=zipfile.ZIP_DEFLATED)
    return archive.getvalue()


class Distribution(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        scratch = tempfile.TemporaryDirectory(prefix="s01-dist-", dir=os.environ["TMPDIR"])
        cls.addClassCleanup(scratch.cleanup)
        cls.scratch = Path(scratch.name).resolve()

    def setUp(self):
        tmp = tempfile.TemporaryDirectory(prefix="case with spaces-", dir=self.scratch)
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.tools = self.root / "tools" / "s01"
        self.tools.mkdir(parents=True)
        self.go_mod = self.root / "go.mod"
        self.go_mod.write_bytes((f"module example.invalid/dist-fixture\n\ngo {FIXTURE_GO_VERSION}\n\n"
                                 "require (\n\tgo.example.invalid/fixture v1.2.3\n)\n").encode("ascii"))
        self.payloads = self.root / "payloads"
        self.payloads.mkdir()
        stubs = self.root / "stubs"
        stubs.mkdir()
        self.env = dict(os.environ, PATH=f"{stubs}{os.pathsep}{os.environ['PATH']}",
                        TMPDIR=str(self.root), FIXTURE_ROOT=str(self.root),
                        FIXTURE_PYTHON=sys.executable, GOCACHE=str(self.scratch / "go-cache"),
                        HOME=str(self.root), GOTOOLCHAIN="local", GOENV="off", GOWORK="off",
                        GOPROXY="off", GOSUMDB="off", GOTELEMETRYDIR=str(self.root / "telemetry"),
                        GO111MODULE="off", GOFLAGS="-p=2", CGO_ENABLED="0")
        self.env.pop("FIXTURE_FAIL_URL", None)
        (stubs / "curl.py").write_text(CURL, encoding="ascii")
        curl = stubs / "curl"
        curl.write_text('#!/bin/sh\nexec "$FIXTURE_PYTHON" -IB "$FIXTURE_ROOT/stubs/curl.py" "$@"\n', encoding="ascii")
        curl.chmod(0o700)
        git = stubs / "git"
        git.write_text(
            '#!/bin/sh\n[ "$#" -eq 3 ] && [ "$1" = cat-file ] && [ "$2" = blob ] && '
            '[ "$3" = HEAD:tools/s01/artifacts.tsv ] || exit 99\nexec cat "$FIXTURE_ROOT/blob.tsv"\n',
            encoding="ascii",
        )
        git.chmod(0o700)
        shutil.copyfile(ROOT / "DockerInit.sh", self.root / "DockerInit.sh")
        helper = ROOT / "tools" / "s01" / "dist.go"
        if helper.exists():
            shutil.copyfile(helper, self.tools / helper.name)
        self.rows = {}
        self.urls = {}
        for target, suffix in XRAY.items():
            asset = "xray-" + target
            prefix = "https://github.com/XTLS/Xray-core/releases/download/"
            filename = "Xray-" + suffix + ".zip"
            member = "xray.exe" if target.startswith("windows-") else "xray"
            self.add_asset(asset, prefix + "v99.1.2/" + filename, make_zip({
                member: ("binary:" + target).encode(),
                "LICENSE": b"license text\n",
                "licenses/notice.txt": b"nested notice\n",
                "README.md": b"readme text\n",
                "geoip.dat": b"not the pinned geoip",
                "geosite.dat": b"not the pinned geosite",
            }))
            self.urls[prefix + "v26.3.27/" + filename] = asset
        self.geo_names = []
        for suffix, repo in GEO.items():
            for kind in ("geoip", "geosite"):
                asset = kind + suffix + ".dat"
                filename = kind + ".dat"
                base = f"https://github.com/{repo}/releases/"
                self.geo_names.append(asset)
                self.add_asset(asset, base + "download/200001010000/" + filename, asset.encode())
                legacy_base = base.replace("Chocolate4U", "chocolate4u")
                self.urls[legacy_base + "latest/download/" + filename] = asset
        for arch in GO_LINUX_ARCHES:
            self.add_asset("go-linux-" + arch, f"https://go.dev/dl/go{FIXTURE_GO_VERSION}.linux-{arch}.tar.gz", arch.encode())
        (self.root / "urls.json").write_text(json.dumps(self.urls), encoding="ascii")
        self.write_rows()

    def add_asset(self, asset, url, data):
        (self.payloads / asset).write_bytes(data)
        self.rows[asset] = [asset, hashlib.sha256(data).hexdigest(), str(len(data)), url]
        self.urls[url] = asset

    def write_rows(self):
        self.table = self.tools / "artifacts.tsv"
        self.table.write_bytes("".join("\t".join(self.rows[k]) + "\n" for k in sorted(self.rows)).encode())

    def execute(self, *args):
        return subprocess.run(args, cwd=self.root, env=self.env, text=True, capture_output=True, timeout=120)

    def requests(self):
        log = self.root / "requests"
        return log.read_text().splitlines() if log.exists() else []

    def packager(self, *args, dest="build/bin"):
        return self.execute("go", "run", "./tools/s01/dist.go", *args, dest)

    def assert_package(self, platform, binary, dest="build/bin"):
        out = self.root / dest
        self.assertEqual((out / binary).read_bytes(), ("binary:" + platform).encode())
        self.assertTrue(os.access(out / binary, os.X_OK))
        expected = {"LICENSE": b"license text\n", "licenses/notice.txt": b"nested notice\n", "README.md": b"readme text\n"}
        expected.update({id: id.encode() for id in self.geo_names})
        for name, payload in expected.items():
            self.assertEqual((out / name).read_bytes(), payload, name)
        self.assertEqual({p.relative_to(out).as_posix() for p in out.rglob("*") if p.is_file()},
                         set(expected) | {binary})
        self.assertEqual(list(self.root.rglob(".s01-dist-*")), [])

    def test_docker_386_uses_verified_archive_and_runtime_name(self):
        result = self.execute("sh", "./DockerInit.sh", "386", "")
        self.assertEqual(result.returncode, 0, result.stderr)
        out = self.root / "build" / "bin"
        self.assertIn("xray-linux-386", {file.name for file in out.iterdir()},
                      f"386 used {self.requests()[:1]} instead of the 386 archive")
        self.assert_package("linux-386", "xray-linux-386")
        self.assertCountEqual(self.requests(), [self.rows[id][3] for id in ["xray-linux-386", *self.geo_names]])

    def test_docker_buildkit_variants_use_the_runtime_binary_name(self):
        for arch, variant, platform in (("amd64", "", "amd64"), ("arm64", "", "arm64"), ("arm64", "v8", "arm64"),
                                        ("arm", "v6", "armv6"), ("arm", "v7", "armv7")):
            with self.subTest(arch=arch, variant=variant):
                result = self.execute("sh", "./DockerInit.sh", arch, variant)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assert_package(f"linux-{platform}", f"xray-linux-{arch}")
                self.assertCountEqual(self.requests(), [self.rows[id][3] for id in [f"xray-linux-{platform}", *self.geo_names]])
                shutil.rmtree(self.root / "build")
                (self.root / "requests").unlink()

    def test_dockerfile_passes_both_buildkit_args_and_uses_go_mod_version(self):
        dockerfile = (ROOT / "Dockerfile").read_text().splitlines()
        go_version, = [line.split()[1] for line in (ROOT / "go.mod").read_text().splitlines() if line.startswith("go ")]
        for line in (f"FROM golang:{go_version}-alpine AS builder", "ARG TARGETARCH", "ARG TARGETVARIANT",
                     'RUN ./DockerInit.sh "$TARGETARCH" "$TARGETVARIANT"'):
            self.assertIn(line, dockerfile)

    def test_linux_release_retains_every_platform_binary_name(self):
        for platform in ("amd64", "arm64", "armv7", "armv6", "armv5", "386", "s390x"):
            with self.subTest(platform=platform):
                dest = f"release/{platform}/bin"
                result = self.packager("linux", platform, dest=dest)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assert_package(f"linux-{platform}", f"xray-linux-{platform}", dest)
                self.assertCountEqual(self.requests(), [self.rows[id][3] for id in [f"xray-linux-{platform}", *self.geo_names]])
                (self.root / "requests").unlink()

    def test_windows_amd64_keeps_exe_name_and_reads_lf_blob_not_crlf_checkout(self):
        lf = self.table.read_bytes()
        (self.root / "blob.tsv").write_bytes(lf)
        self.table.write_bytes(lf.replace(b"\n", b"\r\n"))
        module_lf = self.go_mod.read_bytes()
        for ending, newline in (("LF", b"\n"), ("CRLF", b"\r\n")):
            with self.subTest(go_mod=ending):
                module = module_lf.replace(b"\n", newline)
                self.go_mod.write_bytes(module)
                dest = f"windows-{ending}/bin"
                result = self.packager("windows", "amd64", dest=dest)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assert_package("windows-amd64", "xray-windows-amd64.exe", dest)
                self.assertCountEqual(self.requests(), [self.rows[id][3] for id in ["xray-windows-amd64", *self.geo_names]])
                self.assertEqual(self.go_mod.read_bytes(), module)
                (self.root / "requests").unlink()

    def test_windows_refuses_crlf_module_version_that_disagrees_with_lf_blob(self):
        lf = self.table.read_bytes()
        (self.root / "blob.tsv").write_bytes(lf)
        self.table.write_bytes(lf.replace(b"\n", b"\r\n"))
        module = self.go_mod.read_bytes().replace(FIXTURE_GO_VERSION.encode(), b"99.1.3")
        self.go_mod.write_bytes(module.replace(b"\n", b"\r\n"))
        self.assert_rejected(self.packager("windows", "amd64"),
                             f"go-linux-386: unexpected source URL: Go version {FIXTURE_GO_VERSION} does not match root go.mod (99.1.3)")
        self.assertEqual(self.requests(), [])

    def test_windows_does_not_fall_back_to_checkout_when_git_blob_is_missing(self):
        self.assert_rejected(self.packager("windows", "amd64"), "read tools/s01/artifacts.tsv")
        self.assertEqual(self.requests(), [])

    def test_release_packagers_call_the_shared_verifier(self):
        workflow = (ROOT / ".github" / "workflows" / "release.yml").read_text()
        linux, windows = workflow.split("\n    build-windows:\n")
        self.assertTrue('go run ./tools/s01/dist.go linux "${{ matrix.platform }}" x-ui/bin' in linux,
                        "Linux packaging does not use the verifier for its matrix target")
        self.assertTrue("go run ./tools/s01/dist.go windows '${{ matrix.platform }}' x-ui/bin" in windows,
                        "Windows packaging does not use the verifier for its matrix target")
        self.assertTrue("if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }" in windows,
                        "Windows packaging does not propagate verification failures")
        for job in (linux, windows):
            self.assertNotIn("github.com/XTLS/Xray-core/releases/", job)
            self.assertNotIn("releases/latest/download/geoip.dat", job)
            self.assertNotIn("releases/latest/download/geosite.dat", job)
        self.assertIn("x-ui-linux-${{ matrix.platform }}.tar.gz", linux)
        self.assertIn("x-ui-windows-amd64.zip", windows)

    def assert_rejected(self, result, detail, dest="build/bin"):
        self.assertNotEqual(result.returncode, 0, f"unexpected publication: {self.requests()}")
        self.assertIn(detail, result.stderr)
        self.assertFalse((self.root / dest).exists())
        self.assertEqual(list(self.root.rglob(".s01-dist-*")), [])

    def test_docker_refuses_same_size_modified_xray(self):
        data = self.payloads / "xray-linux-amd64"
        # Still a valid zip; only an unused comment byte changes, without changing length.
        with zipfile.ZipFile(data, "a") as archive:
            archive.comment = b"A"
        self.add_asset(data.name, self.rows[data.name][3], data.read_bytes())
        self.write_rows()
        with zipfile.ZipFile(data, "a") as archive:
            archive.comment = b"B"
        self.assert_rejected(self.execute("sh", "./DockerInit.sh", "amd64", ""),
                             "xray-linux-amd64: SHA-256 mismatch")
        self.assertEqual(self.requests(), [self.rows[data.name][3]])

    def test_docker_refuses_truncated_geo_before_extracting_xray(self):
        data = self.payloads / "geosite_RU.dat"
        data.write_bytes(data.read_bytes()[:-1])
        xray = "xray-linux-amd64"
        self.add_asset(xray, self.rows[xray][3], b"verified bytes that are not a zip")
        self.write_rows()
        self.assert_rejected(self.execute("sh", "./DockerInit.sh", "amd64", ""),
                             "geosite_RU.dat: size mismatch")
        self.assertCountEqual(self.requests(), [self.rows[k][3] for k in [xray, *self.geo_names]])

    def test_refuses_unrecognized_targets_without_downloading(self):
        for args in (("docker", "i386", ""), ("docker", "arm", ""), ("docker", "arm", "v5"),
                     ("docker", "amd64", "v3"), ("docker", "riscv64", ""), ("linux", "arm32"), ("windows", "arm64")):
            with self.subTest(args=args):
                self.assert_rejected(self.packager(*args), "unsupported")
                self.assertEqual(self.requests(), [])

    def test_refuses_mismatched_pin_for_each_unused_go_target(self):
        table = self.table.read_bytes()
        for arch in GO_LINUX_ARCHES:
            with self.subTest(go_arch=arch):
                asset = f"go-linux-{arch}"
                url = self.rows[asset][3].encode("ascii")
                mutated = table.replace(url, url.replace(FIXTURE_GO_VERSION.encode(), b"99.1.3"), 1)
                self.assertNotEqual(mutated, table)
                self.table.write_bytes(mutated)
                dest = f"mismatch/{arch}/bin"
                (self.root / "requests").unlink(missing_ok=True)
                result = self.packager("linux", "amd64", dest=dest)
                self.assert_rejected(result,
                                     f"{asset}: unexpected source URL: Go version 99.1.3 does not match root go.mod ({FIXTURE_GO_VERSION})",
                                     dest)
                self.assertEqual(self.requests(), [])

    def test_refuses_missing_malformed_or_repeated_root_go_directive(self):
        valid = f"go {FIXTURE_GO_VERSION}\n".encode("ascii")
        cases = (
            ("no go.mod", None, "read root go.mod"),
            ("no directive", b"// go 99.1.2\ntoolchain go99.1.2\n", "missing go directive"),
            ("not three components", b"go 99.1\n", "invalid go directive"),
            ("prerelease", b"go 99.1.2rc1\n", "invalid go directive"),
            ("empty directive", b"go\n", "invalid go directive"),
            ("repeated directive", valid + b"\tgo\t99.1.2\n", "duplicate go directive"),
            ("repeated malformed directive", valid + b"go(\n", "duplicate go directive"),
        )
        for label, directives, detail in cases:
            with self.subTest(case=label):
                if directives is None:
                    self.go_mod.unlink()
                else:
                    self.go_mod.write_bytes(b"module example.invalid/dist-fixture\n\n" + directives)
                dest = f"invalid-module/{label}/bin"
                (self.root / "requests").unlink(missing_ok=True)
                self.assert_rejected(self.packager("linux", "amd64", dest=dest), detail, dest)
                self.assertEqual(self.requests(), [])

    def test_refuses_invalid_manifest_before_any_download(self):
        table = self.table.read_bytes()
        id, sha, size, url = self.rows["xray-linux-amd64"]
        lines = table.splitlines(keepends=True)
        row = ("\t".join(self.rows[id]) + "\n").encode()
        geo_url = self.rows["geosite_RU.dat"][3].encode()
        cases = {
            "duplicate": (table.replace(row, row + row), "duplicate artifact"),
            "missing target": (table.replace(row, b""), "incomplete artifact table"),
            "not sorted": (lines[1] + lines[0] + b"".join(lines[2:]), "identifiers must be sorted"),
            "no final LF": (table[:-1], "expected LF-terminated rows"),
            "CRLF": (table.replace(b"\n", b"\r\n"), "unexpected source URL"),
            "extra field": (table.replace(row, row[:-1] + b"\tignored\n"), "expected four tab-separated fields"),
            "unsupported id": (table.replace(b"xray-windows-amd64\t", b"xray-windows-arm64\t"), "unsupported artifact"),
            "uppercase digest": (table.replace(sha.encode(), sha.upper().encode()), "invalid SHA-256 pin"),
            "invalid size": (table.replace(f"\t{size}\t".encode(), b"\t-1\t"), "invalid byte count"),
            "overflowed size": (table.replace(f"\t{size}\t".encode(), b"\t999999999999999999999\t"), "invalid byte count"),
            "bad scheme": (table.replace(url.encode(), url.replace("https:", "http:").encode()), "unexpected source URL"),
            "wrong architecture zip": (table.replace(url.encode(), url.replace("-64.zip", "-32.zip").encode()), "unexpected source URL"),
            "wrong geodata owner": (table.replace(geo_url, geo_url.replace(b"runetfreedom", b"Loyalsoldier")), "unexpected source URL"),
            "wrong geodata filename": (table.replace(geo_url, geo_url.replace(b"geosite.dat", b"geoip.dat")), "unexpected source URL"),
            "mutable tag": (table.replace(geo_url, geo_url.replace(b"200001010000", b"latest")), "unexpected source URL"),
        }
        for case, (payload, detail) in cases.items():
            with self.subTest(case=case):
                self.assertNotEqual(payload, table)
                self.table.write_bytes(payload)
                self.assert_rejected(self.packager("linux", "amd64"), detail)
                self.assertEqual(self.requests(), [])

    def test_refuses_same_size_modified_last_geo(self):
        data = self.payloads / "geosite_RU.dat"
        data.write_bytes(b"!" + data.read_bytes()[1:])
        self.assert_rejected(self.packager("linux", "amd64"), "geosite_RU.dat: SHA-256 mismatch")
        self.assertEqual(len(self.requests()), 7)

    def test_refuses_truncated_xray(self):
        data = self.payloads / "xray-linux-amd64"
        data.write_bytes(data.read_bytes()[:-1])
        self.assert_rejected(self.packager("linux", "amd64"), "xray-linux-amd64: size mismatch")
        self.assertEqual(self.requests(), [self.rows[data.name][3]])

    def test_refuses_transfer_failure_even_when_stub_wrote_all_bytes(self):
        self.env["FIXTURE_FAIL_URL"] = self.rows["geosite_RU.dat"][3]
        self.assert_rejected(self.packager("linux", "amd64"), "geosite_RU.dat: download failed")
        self.assertEqual(len(self.requests()), 7)

    def test_refuses_verified_archive_without_binary(self):
        asset = "xray-linux-amd64"
        self.add_asset(asset, self.rows[asset][3], make_zip({"LICENSE": b"license text"}))
        self.write_rows()
        self.assert_rejected(self.packager("linux", "amd64"), 'missing archive member "xray"')

    def test_refuses_verified_archive_with_traversal(self):
        asset = "xray-linux-amd64"
        self.add_asset(asset, self.rows[asset][3], make_zip({"xray": b"binary", "../escaped": b"unexpected"}))
        self.write_rows()
        self.assert_rejected(self.packager("linux", "amd64"), "unsafe archive member")
        self.assertEqual(list(self.root.rglob("escaped")), [])

    def test_does_not_replace_preexisting_output(self):
        dest = self.root / "build" / "bin"
        dest.mkdir(parents=True)
        old = dest / "geoip.dat"
        old.write_bytes(b"existing output")
        result = self.packager("linux", "amd64")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("destination already exists", result.stderr)
        self.assertEqual(self.requests(), [])
        self.assertEqual(set(dest.iterdir()), {old})
        self.assertEqual(old.read_bytes(), b"existing output")


if __name__ == "__main__":
    unittest.main()
