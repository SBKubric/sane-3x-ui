"""Offline unit/CLI integration tests against the actual B0 Git objects."""
import json
from pathlib import Path
import subprocess
import sys
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import patch

from b0 import EvidenceError, GitSource, go_dependencies, strict_json
from build_metadata import build_references, package_tokens

TOOL_DIR = Path(__file__).resolve().parent
ROOT = TOOL_DIR.parents[3]
PINS = {
    "sane-3x-ui": "7cbc1e218e122657ff5a0238a0193e5a2e701b7b",
    "sane-3x-ui-monitoring": "f8a2f6e11418818fd6a20e98c48d38633de2955d",
    "sane-3x-ui-orchestrator": "772fb2aa0bfe9fb11369d1e321bfac9bb996c7ab",
}


def cli(*args, root=ROOT, data=None):
    return subprocess.run(
        [sys.executable, "-B", str(TOOL_DIR / "b0.py"), "--repo-root", str(root), *args],
        input=data, capture_output=True, check=False,
    )


class ParserUnitChecks(unittest.TestCase):
    def test_unknown_go_directives_do_not_silently_disappear(self):
        data = {"go.mod": "module example.invalid/test\ngo 1.26.2\nreplace x/y => ./local\n"}
        with self.assertRaisesRegex(EvidenceError, "unsupported B0 directive"):
            go_dependencies(data.__getitem__)

    def test_duplicate_json_keys_are_rejected(self):
        with self.assertRaisesRegex(EvidenceError, "duplicate JSON key"):
            strict_json('{"packages":{},"packages":{}}')

    def test_package_parser_does_not_follow_shell_operators(self):
        self.assertEqual(list(package_tokens("-y libc6 ca-certificates=1.2 && curl example.invalid")),
                         [("libc6", None), ("ca-certificates", "1.2")])

    def test_build_metadata_does_not_emit_arbitrary_line_content(self):
        source = {"Dockerfile": "FROM debian:bookworm-slim\nENV TEST_ONLY=synthetic-not-build-metadata\n"}
        refs = build_references(source, source.__getitem__)
        self.assertEqual(len(refs), 1)
        self.assertEqual(refs[0]["name"], "debian")
        self.assertEqual(refs[0]["selector"], "bookworm-slim")
        self.assertNotIn("synthetic-not-build-metadata", json.dumps(refs))

    def test_msys2_matches_whole_package_tokens_only(self):
        source = {".github/workflows/release.yml": (
            "install: >-\n"
            "  mingw-w64-x86_64-gcc mingw-w64-ucrt-x86_64-sqlite3\n"
            "  prefix-mingw-w64-test folder/mingw-w64-test mingw-w64-test/path\n"
        )}
        refs = build_references(source, source.__getitem__)
        self.assertEqual([r["name"] for r in refs if r.get("manager") == "msys2"],
                         ["mingw-w64-x86_64-gcc", "mingw-w64-ucrt-x86_64-sqlite3"])

    def test_inline_legacy_comments_are_documentary_but_quoted_hashes_are_not_comments(self):
        source = {"Makefile": (
            "@echo ok # SBKubric/3ax-ui-proxy\n"
            '@echo "# SBKubric/3ax-ui-monitoring" # SBKubric/3ax-ui-orchestrator\n'
        )}
        refs = build_references(source, source.__getitem__)
        self.assertCountEqual([(r["kind"], r["name"], r["source"]["line"]) for r in refs], [
            ("legacy_project_doc_ref", "SBKubric/3ax-ui-proxy", 1),
            ("legacy_project_ref", "SBKubric/3ax-ui-monitoring", 2),
            ("legacy_project_doc_ref", "SBKubric/3ax-ui-orchestrator", 2),
        ])

    def test_shell_inline_comment_can_start_immediately_after_separator(self):
        source = {"install.sh": "true;# SBKubric/3ax-ui-proxy\n"}
        refs = build_references(source, source.__getitem__)
        self.assertEqual([(r["kind"], r["name"]) for r in refs],
                         [("legacy_project_doc_ref", "SBKubric/3ax-ui-proxy")])


class SourceIdentity(unittest.TestCase):
    def test_rejects_noncanonical_pin_tokens(self):
        name = "sane-3x-ui"
        full = PINS[name]
        for invalid in (full[:12], "HEAD", "refs/heads/feat-multiple-routes", full.upper(), "a" * 64, "x" * 40):
            with self.subTest(pin=invalid), self.assertRaisesRegex(EvidenceError, "full lowercase SHA-1 object ID"):
                GitSource(ROOT / name, invalid).tree()

    def test_rejects_sha256_repository_before_resolving_pin(self):
        with TemporaryDirectory(dir=TOOL_DIR, prefix=".s00-test-") as temp_dir:
            repo = Path(temp_dir) / "sha256.git"
            subprocess.run(["git", "init", "--quiet", "--bare", "--template=", "--object-format=sha256", str(repo)],
                           capture_output=True, check=True)
            with self.assertRaisesRegex(EvidenceError, "repository object format must be sha1"):
                GitSource(repo, PINS["sane-3x-ui"]).tree()

    def test_rejects_pin_resolving_to_different_commit_before_tree_reads(self):
        name = "sane-3x-ui"
        commit = PINS[name]
        source = GitSource(ROOT / name, commit)
        with patch.object(source, "git", side_effect=[b"sha1\n", ("1" * 40 + "\n").encode("ascii")]) as git:
            with self.assertRaisesRegex(EvidenceError, "resolved commit does not match the B0 pin"):
                source.inputs()
        self.assertEqual(git.call_count, 2)

    def test_exact_three_commits_and_blob_provenance(self):
        result = cli("generate")
        self.assertEqual(result.returncode, 0, result.stderr.decode())
        report = json.loads(result.stdout)
        self.assertEqual({name: row["commit"] for name, row in report["repositories"].items()}, PINS)
        for name, repo in report["repositories"].items():
            spec = "requirements.yml" if name.endswith("orchestrator") else "go.mod"
            exact_blob = subprocess.check_output([
                "git", "--no-replace-objects", "-C", str(ROOT / name), "rev-parse", f"{PINS[name]}:{spec}"
            ]).decode().strip()
            self.assertEqual(repo["inputs"][spec]["git_blob"], exact_blob)


class DeclaredMaterials(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        result = cli("generate")
        if result.returncode:
            raise AssertionError(result.stderr.decode())
        cls.repos = json.loads(result.stdout)["repositories"]

    def test_go_requirements_and_all_checksum_records_are_distinct(self):
        for name, requirements, checksums in [("sane-3x-ui", 94, 282), ("sane-3x-ui-monitoring", 54, 153)]:
            with self.subTest(repo=name):
                go = self.repos[name]["dependencies"]["go"]
                self.assertEqual(len(go["requirements"]), requirements)
                self.assertEqual(sum(len(s["checksums"]) for s in go["sums"]), checksums)
                self.assertTrue(any(row["scope"] == "indirect" for row in go["requirements"]))
                self.assertTrue(any(not row["required_at_this_version"] for row in go["sums"]))
        panel = self.repos["sane-3x-ui"]["dependencies"]["go"]
        self.assertIn({"name": "github.com/xtls/xray-core", "version": "v1.260327.0", "scope": "direct"}, panel["requirements"])

    def test_npm_keeps_e2e_declarations_and_lock_occurrences(self):
        for name in ["sane-3x-ui", "sane-3x-ui-monitoring"]:
            npm = self.repos[name]["dependencies"]["npm_e2e"]
            self.assertEqual(len(npm["packages"]), 6)
            self.assertEqual(npm["direct"]["devDependencies"]["@playwright/test"], "1.63.0")
            core = npm["packages"]["node_modules/playwright-core"]
            self.assertEqual(core["version"], "1.63.0")
            self.assertTrue(core["integrity"].startswith("sha512-"))

    def test_orchestrator_keeps_declared_pip_and_galaxy_pins(self):
        deps = self.repos["sane-3x-ui-orchestrator"]["dependencies"]
        self.assertEqual(deps["pypi"]["requirements"], {"ansible-core": "==2.21.4", "ansible-lint": "==26.9.0"})
        self.assertEqual(deps["ansible_galaxy"]["collections"], {"community.crypto": "3.4.0", "community.general": "13.4.0"})


class SourceReferences(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        result = cli("generate")
        if result.returncode:
            raise AssertionError(result.stderr.decode())
        cls.repos = json.loads(result.stdout)["repositories"]

    def test_build_references_keep_floating_and_versioned_separate(self):
        panel = self.repos["sane-3x-ui"]
        monitor = self.repos["sane-3x-ui-monitoring"]
        self.assertIn("1.8.1.5", panel["source_version"].values())
        cases = [
            (panel, "external_release", "XTLS/Xray-core", "v26.3.27", "version"),
            (panel, "build_tool", "musl Bootlin", "stable-latest", "floating"),
            (panel, "os_package", "amneziawg", None, "unresolved"),
            (monitor, "container_image", "ghcr.io/xtls/xray-core", "latest", "floating"),
            (monitor, "legacy_project_ref", "SBKubric/3ax-ui-monitoring", None, "unresolved"),
            (self.repos["sane-3x-ui-orchestrator"], "toolchain", "python", "3.12", "version"),
        ]
        for repo, kind, name, selector, resolution in cases:
            with self.subTest(kind=kind, name=name):
                matches = [r for r in repo["build_references"] if (r["kind"], r["name"], r["selector"], r["selector_kind"]) == (kind, name, selector, resolution)]
                self.assertTrue(matches)
                for ref in matches:
                    self.assertIn(ref["source"]["path"], repo["inputs"])
                    self.assertGreater(ref["source"]["line"], 0)

    def test_panel_matrix_archive_templates_are_literal_selectors(self):
        template = "x-ui-linux-${{ matrix.platform }}.tar.gz"
        refs = self.repos["sane-3x-ui"]["build_references"]
        self.assertEqual([(r["selector"], r["selector_kind"]) for r in refs
                          if r["kind"] == "artifact_pattern" and r["name"] == template],
                         [(template, "literal")] * 4)

    def test_panel_retains_full_msys2_package_names(self):
        refs = self.repos["sane-3x-ui"]["build_references"]
        self.assertEqual({r["name"] for r in refs if r.get("manager") == "msys2"},
                         {"mingw-w64-x86_64-gcc", "mingw-w64-x86_64-sqlite3", "mingw-w64-x86_64-pkg-config"})

    def test_monitoring_packaging_retains_both_outputs_and_historic_build_links(self):
        refs = self.repos["sane-3x-ui-monitoring"]["build_references"]
        self.assertEqual({r["name"] for r in refs if r["kind"] == "artifact_pattern"},
                         {"mon-client-linux-amd64.tar.gz", "mon-server-linux-amd64.tar.gz"})
        self.assertTrue(any(r["kind"] == "legacy_project_doc_ref" and r["name"] == "SBKubric/3ax-ui-proxy"
                            and r["source"]["path"] == "Dockerfile.mon-client" for r in refs))

    def test_legacy_assets_cover_the_scoped_tree_without_inferred_versions(self):
        panel = self.repos["sane-3x-ui"]
        monitor = self.repos["sane-3x-ui-monitoring"]
        for name, repo in self.repos.items():
            with self.subTest(repo=name):
                expected = subprocess.check_output([
                    "git", "--no-replace-objects", "-C", str(ROOT / name), "ls-tree", "-r", "--name-only", PINS[name], "--", "web/assets/"
                ]).decode().splitlines() if name != "sane-3x-ui-orchestrator" else []
                self.assertEqual(set(repo["assets"]), set(expected))
        self.assertEqual(panel["assets"]["web/assets/vue/vue.min.js"]["version"], "2.7.16")
        unknown = monitor["assets"]["web/assets/dayjs.min.js"]
        self.assertEqual(unknown["version_status"], "unknown")
        self.assertIsNone(unknown["version"])
        self.assertEqual(monitor["assets"]["web/assets/vue.global.prod.js"]["version"], "3.5.13")


class EvidenceChecks(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        result = cli("generate")
        if result.returncode:
            raise AssertionError(result.stderr.decode())
        cls.canonical = result.stdout

    def test_independent_runs_are_byte_identical(self):
        self.assertEqual(cli("generate").stdout, self.canonical)

    def test_release_gates_are_unknown_with_no_evidence(self):
        release = json.loads(self.canonical)["release_evidence"]
        self.assertEqual(release["decision"], "blocked")
        for gate in ("binary_build_info", "runtime_awg_installed", "runtime_awg_loaded",
                     "govulncheck_source", "govulncheck_binary", "osv", "syft", "trivy",
                     "sast", "secret_scan", "advisory_reachability", "exception_review"):
            self.assertEqual(release["gates"][gate]["status"], "unknown")
            self.assertEqual(release["gates"][gate]["evidence"], [])

    def test_source_verify_is_not_release_approval(self):
        valid = cli("verify", "--manifest", "-", data=self.canonical)
        self.assertEqual(valid.returncode, 0, valid.stderr.decode())
        strict = cli("verify", "--manifest", "-", "--require-release-evidence", data=self.canonical)
        self.assertEqual(strict.returncode, 3, strict.stderr.decode())
        self.assertIn(b"runtime_awg_loaded", strict.stderr)
        self.assertIn(b"secret_scan", strict.stderr)

    def test_verify_rejects_missing_material_and_unsupported_pass(self):
        def drop_go(report):
            report["repositories"]["sane-3x-ui"]["dependencies"]["go"]["requirements"].pop()

        def fake_pass(report):
            report["release_evidence"]["gates"]["govulncheck_binary"]["status"] = "pass"

        def wrong_baseline(report):
            report["repositories"]["sane-3x-ui"]["commit"] = PINS["sane-3x-ui-monitoring"]

        for tamper in (drop_go, fake_pass, wrong_baseline):
            with self.subTest(tamper=tamper.__name__):
                report = json.loads(self.canonical)
                tamper(report)
                raw = (json.dumps(report, indent=2, sort_keys=True) + "\n").encode()
                result = cli("verify", "--manifest", "-", data=raw)
                self.assertEqual(result.returncode, 2, result.stderr.decode())
                self.assertIn(b"does not match", result.stderr)

    def test_missing_local_git_objects_fail_instead_of_falling_back(self):
        result = cli("generate", root=TOOL_DIR / "nonexistent-repo-root")
        self.assertEqual(result.returncode, 2, result.stderr.decode())
        self.assertEqual(result.stdout, b"")
        self.assertIn(b"local B0 objects required", result.stderr)

    def test_saved_manifest_matches_real_objects(self):
        valid = cli("verify", "--manifest", str(TOOL_DIR / "b0-materials.json"))
        self.assertEqual(valid.returncode, 0, valid.stderr.decode())


if __name__ == "__main__":
    unittest.main()
