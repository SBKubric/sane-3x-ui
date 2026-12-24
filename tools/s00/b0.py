#!/usr/bin/env python3
"""Read the S00 build-metadata allowlist at the three immutable B0 commits."""

import argparse
from functools import cached_property
import json
import os
from pathlib import Path
import re
import subprocess
import sys

from build_metadata import assets, build_references


PINS = {
    "sane-3x-ui": "7cbc1e218e122657ff5a0238a0193e5a2e701b7b",
    "sane-3x-ui-monitoring": "f8a2f6e11418818fd6a20e98c48d38633de2955d",
    "sane-3x-ui-orchestrator": "772fb2aa0bfe9fb11369d1e321bfac9bb996c7ab",
}
PANEL, MONITORING, ORCHESTRATOR = PINS
SHA1_OID = re.compile(r"[0-9a-f]{40}")
GO_NPM = ("go.mod", "go.sum", "e2e/package.json", "e2e/package-lock.json")
REQUIRED = {
    PANEL: GO_NPM + (
        "config/name", "config/version", "Dockerfile", "DockerInit.sh", "Makefile",
        "install.sh", "update.sh", "x-ui.sh", ".github/workflows/ci.yml",
        ".github/workflows/release.yml", ".github/workflows/docker.yml",
    ),
    MONITORING: GO_NPM + (
        "Dockerfile", "Dockerfile.mon-client", "Makefile", ".github/workflows/ci.yml",
        ".github/workflows/release.yml",
    ),
    ORCHESTRATOR: ("requirements.txt", "requirements.yml", ".github/workflows/ci.yml"),
}


class EvidenceError(Exception):
    pass


class GitSource:
    def __init__(self, path, commit):
        self.path = path
        self.commit = commit
        self.name = path.name

    def git(self, *args):
        try:
            return subprocess.run(
                ["git", "--no-replace-objects", "-C", str(self.path), *args],
                env={
                    "PATH": os.defpath, "LC_ALL": "C", "GIT_ALLOW_PROTOCOL": "",
                    "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.devnull,
                    "GIT_NO_LAZY_FETCH": "1", "GIT_OPTIONAL_LOCKS": "0",
                    "GIT_CEILING_DIRECTORIES": str(self.path.parent),
                },
                stdin=subprocess.DEVNULL, capture_output=True, check=True,
            ).stdout
        except (OSError, subprocess.CalledProcessError) as exc:
            raise EvidenceError(
                f"{self.name}: Git object read failed ({args[0]}); local B0 objects required"
            ) from exc

    @cached_property
    def _tree_oid(self):
        need(SHA1_OID.fullmatch(self.commit), f"{self.name}: B0 pin must be a full lowercase SHA-1 object ID")
        need(self.git("rev-parse", "--show-object-format=storage") == b"sha1\n",
             f"{self.name}: repository object format must be sha1")
        resolved = self.git("rev-parse", "--verify", "--end-of-options", self.commit + "^{commit}")
        # A tag that peels to a commit is not itself that commit.
        need(resolved == (self.commit + "\n").encode("ascii"),
             f"{self.name}: resolved commit does not match the B0 pin")
        tree = self.git("rev-parse", "--verify", "--end-of-options", self.commit + "^{tree}")
        oid = tree.decode("ascii").removesuffix("\n")
        need(SHA1_OID.fullmatch(oid), f"{self.name}: invalid SHA-1 tree object ID")
        return oid

    def tree(self):
        return self._tree_oid

    def inputs(self):
        required = REQUIRED[self.name]
        metadata = self.git(
            "ls-tree", "-rlz", self.tree(), "--", *required, ".github/workflows/",
            *( ("web/assets/",) if self.name != ORCHESTRATOR else () ),
        )
        inputs = {}
        for entry in metadata.split(b"\0"):
            if not entry:
                continue
            header, raw_path = entry.split(b"\t", 1)
            path = raw_path.decode("ascii")
            scoped = (
                path in required or path.startswith("web/assets/")
                or re.fullmatch(r"\.github/workflows/[\w.-]+\.ya?ml", path)
            )
            mode, kind, oid, size = header.decode("ascii").split()
            if (not scoped or not re.fullmatch(r"[A-Za-z0-9_./-]+", path)
                    or mode not in {"100644", "100755"} or kind != "blob" or not SHA1_OID.fullmatch(oid)):
                raise EvidenceError(f"{self.name}: unexpected non-regular or out-of-scope input")
            inputs[path] = {"git_blob": oid, "bytes": int(size)}
        missing = sorted(set(required) - inputs.keys())
        if missing or (self.name != ORCHESTRATOR and not any(p.startswith("web/assets/") for p in inputs)):
            raise EvidenceError(f"{self.name}: required source inputs missing: {', '.join(missing) or 'web/assets/'}")
        return inputs

    def text(self, path, inputs):
        blob = inputs[path]["git_blob"]
        return self.git("cat-file", "blob", blob).decode("utf-8")


def need(condition, message):
    if not condition:
        raise EvidenceError(message)


GO_NAME = r"[A-Za-z0-9._~/-]+"
GO_VERSION = r"v\d[\w.+-]*"


def go_dependencies(text):
    requirements, sums, declarations = {}, {}, {}
    in_require = False
    for n, line in enumerate(text("go.mod").splitlines(), 1):
        value, _, comment = line.partition("//")
        value = value.strip()
        if not value:
            continue
        if value == "require (" and not in_require:
            in_require = True
            continue
        if value == ")" and in_require:
            in_require = False
            continue
        if not in_require:
            declaration = re.fullmatch(rf"(module|go|toolchain)\s+({GO_NAME})", value)
            if declaration:
                key, value = declaration.groups()
                need(key not in declarations, f"go.mod:{n}: duplicate directive")
                declarations[key] = value
                continue
        dependency = re.fullmatch(rf"{'' if in_require else 'require ' }({GO_NAME})\s+({GO_VERSION})", value)
        need(dependency, f"go.mod:{n}: unsupported B0 directive or requirement")
        name, version = dependency.groups()
        need(name not in requirements, f"go.mod:{n}: duplicate module")
        requirements[name] = {"name": name, "version": version,
                              "scope": "indirect" if comment.strip() == "indirect" else "direct"}
    need(not in_require and {"module", "go"} <= declarations.keys() and requirements, "go.mod: incomplete metadata")
    for n, line in enumerate(text("go.sum").splitlines(), 1):
        if not line.strip():
            continue
        row = re.fullmatch(rf"({GO_NAME})\s+({GO_VERSION})(/go\.mod)?\s+(h1:[A-Za-z0-9+/]{{43}}=)", line)
        need(row, f"go.sum:{n}: unsupported checksum record")
        name, version, suffix, digest = row.groups()
        kind = "go.mod" if suffix else "module_zip"
        slot = sums.setdefault((name, version), {})
        need(kind not in slot, f"go.sum:{n}: duplicate checksum")
        slot[kind] = digest
    need(sums, "go.sum: no checksum records")
    return {
        "sources": ["go.mod", "go.sum"],
        "module": declarations["module"], "go": declarations["go"], "toolchain": declarations.get("toolchain"),
        "requirements": list(requirements.values()),
        "required_without_checksum_records": sorted(
            name for name, row in requirements.items() if (name, row["version"]) not in sums
        ),
        "sums": [
            {"name": name, "version": version, "checksums": checksums,
             "required_at_this_version": requirements.get(name, {}).get("version") == version}
            for (name, version), checksums in sorted(sums.items())
        ],
    }


NPM_NAME = r"(?:@[A-Za-z0-9._-]+/)?[A-Za-z0-9._-]+"
NPM_DEP_KEYS = ("dependencies", "devDependencies", "optionalDependencies", "peerDependencies")


def npm_selectors(pkg):
    lists = {}
    for field in NPM_DEP_KEYS:
        if field in pkg:
            entries = pkg[field]
            need(isinstance(entries, dict) and all(
                re.fullmatch(NPM_NAME, name) and isinstance(spec, str)
                and re.fullmatch(r"[0-9A-Za-z.^~<>=*|+ -]+", spec) for name, spec in entries.items()
            ), "npm: unsupported package selector")
            lists[field] = entries
    return lists


def strict_json(data):
    def pairs(items):
        obj = dict(items)
        need(len(obj) == len(items), "duplicate JSON key")
        return obj

    return json.loads(data, object_pairs_hook=pairs)


def npm_dependencies(text):
    pkg = strict_json(text("e2e/package.json"))
    lock = strict_json(text("e2e/package-lock.json"))
    locked = lock.get("packages", {})
    direct = npm_selectors(pkg)
    need(lock.get("lockfileVersion") == 3 and "" in locked and len(locked) > 1, "npm: expected nonempty v3 lock")
    need(all(pkg.get(key) == locked[""].get(key) == lock.get(key) for key in ("name", "version"))
         and npm_selectors(locked[""]) == direct, "npm: package and lock roots disagree")
    packages = {}
    for slot, package in locked.items():
        if not slot:
            continue
        version, integrity = package.get("version"), package.get("integrity")
        need(re.fullmatch(rf"(?:node_modules/{NPM_NAME}/)*node_modules/({NPM_NAME})", slot)
             and not package.get("link") and isinstance(version, str)
             and re.fullmatch(r"\d[\w.+-]*", version), "npm: unsupported locked package")
        need(integrity is None or re.fullmatch(r"sha(?:1|256|384|512)-[A-Za-z0-9+/]+=*", integrity),
             "npm: invalid integrity value")
        packages[slot] = {"version": version, "integrity": integrity,
                          "dev_only_in_lock": package.get("dev", False), "declared_edges": npm_selectors(package)}
    need(all(f"node_modules/{name}" in packages for spec in direct.values() for name in spec),
         "npm: direct dependency has no lock occurrence")
    return {"sources": ["e2e/package.json", "e2e/package-lock.json"], "lockfile_version": 3,
            "scope": "test_only", "direct": direct, "packages": packages}


def ansible_dependencies(text):
    pip, galaxy = {}, {}
    for n, line in enumerate(text("requirements.txt").splitlines(), 1):
        value = line.split("#", 1)[0].strip()
        if value:
            row = re.fullmatch(r"([a-z0-9][a-z0-9._-]*)(==\d[\w.+-]*)", value)
            need(row and row[1] not in pip, f"requirements.txt:{n}: unsupported or duplicate pip requirement")
            pip[row[1]] = row[2]
    seen_collections = False
    pending = None
    for n, line in enumerate(text("requirements.yml").splitlines(), 1):
        value = line.split("#", 1)[0].strip()
        if not value or value == "---":
            continue
        if not seen_collections and value == "collections:":
            seen_collections = True
            continue
        name = re.fullmatch(r"- name: ([a-z0-9_]+\.[a-z0-9_]+)", value)
        version = re.fullmatch(r'''version: (["']?)(\d[\w.+-]*)\1''', value)
        if seen_collections and name and not pending and name[1] not in galaxy:
            pending = name[1]
        elif seen_collections and pending and version:
            galaxy[pending] = version[2]
            pending = None
        else:
            raise EvidenceError(f"requirements.yml:{n}: unsupported or duplicate collection syntax")
    need(not pending and pip and galaxy, "orchestrator: incomplete requirements metadata")
    return {"pypi": {"sources": ["requirements.txt"], "requirements": pip},
            "ansible_galaxy": {"sources": ["requirements.yml"], "collections": galaxy}}


RELEASE_REQUIREMENTS = {
    "source_release_tag": "Verified immutable release-tag-to-commit mapping for the shipped tuple.",
    "artifact_provenance": "Actual platform-specific archives, binaries and image digests, signatures and build provenance.",
    "binary_build_info": "Binary build info and versions tied to digests, platforms, Go/CGO and native libraries.",
    "effective_dependency_graph": "Resolved build and transitive dependencies for the actual platform and build options.",
    "legacy_asset_identity": "Verified upstream versions and embedded dependencies for shipped legacy assets.",
    "downstream_artifacts": "Resolved panel/monitoring/orchestrator and external inputs by artifact digest, not a selector.",
    "runtime_os_native": "Authorized isolated runtime evidence for OS, native packages/libraries and running kernel.",
    "runtime_awg_installed": "Installed AWG module/package and userspace tools, matched to kernel and artifact evidence.",
    "runtime_awg_loaded": "Independently observed loaded AWG kernel module and version on the authorized lab target.",
    "govulncheck_source": "Immutable source-mode results for applicable Go repos with versions, build scope and DB identity.",
    "govulncheck_binary": "Immutable binary-mode results for applicable Go binaries, keyed by platform and digest.",
    "osv": "Immutable OSV dependency scan results with versions, input provenance and DB identity.",
    "syft": "Immutable source/artifact SBOMs including packages actually shipped (not just source requirements).",
    "trivy": "Immutable artifact/image/OS results with scanner version and DB identity.",
    "sast": "Immutable applicable SAST results for the pinned source tuple and ruleset.",
    "secret_scan": "Immutable scoped scan status; do not retain secret values in S00 reports.",
    "advisory_reachability": "Reviewed component/advisory matrix with primary advisory URLs and evidence for each finding.",
    "exception_review": "Explicit approval or rejection of findings/exceptions with owner, scope, justification and expiry.",
}


def collect(root):
    rows = {}
    for name, commit in PINS.items():
        source = GitSource(root / name, commit)
        tree, inputs = source.tree(), source.inputs()

        def text(path):
            return source.text(path, inputs)

        deps = (ansible_dependencies(text) if name == ORCHESTRATOR else
                {"go": go_dependencies(text), "npm_e2e": npm_dependencies(text)})
        source_version = {path: text(path).strip() for path in ("config/name", "config/version") if path in inputs}
        need(all(re.fullmatch(r"[0-9A-Za-z._-]+", value) for value in source_version.values()),
             f"{name}: unsupported source version metadata")
        rows[name] = {"commit": commit, "tree": tree, "inputs": inputs, "dependencies": deps,
                      "source_version": source_version, "build_references": build_references(inputs, text),
                      "assets": assets(inputs, text, panel=name == PANEL)}
    return {
        "format": "s00-b0-materials/v1",
        "source_evidence": {"status": "observed", "scope": "allowlisted_git_build_metadata_at_B0"},
        "repositories": rows,
        "advisory_assessment": {
            "default_status": "unknown",
            "allowed_statuses": ["affected", "reachable", "not_affected", "unknown"],
            "required_row_fields": ["repository", "component", "advisory_id", "primary_advisory_urls", "status", "evidence_refs"],
            "rows": [],
        },
        "release_evidence": {
            "decision": "blocked",
            "gates": {gate: {"status": "unknown", "evidence": [], "required_evidence": requirement}
                      for gate, requirement in RELEASE_REQUIREMENTS.items()},
        },
    }


def encoded(report):
    return (json.dumps(report, indent=2, sort_keys=True, ensure_ascii=True) + "\n").encode("ascii")


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--repo-root", required=True, type=Path, help="directory containing the three local Git repositories")
    commands = ap.add_subparsers(dest="command", required=True)
    commands.add_parser("generate").add_argument("--output", type=Path, help="new file only; defaults to stdout")
    verify = commands.add_parser("verify")
    verify.add_argument("--manifest", required=True, help="canonical manifest filename, or '-' for stdin")
    verify.add_argument("--require-release-evidence", action="store_true", help="block on unknown release gates")
    args = ap.parse_args(argv)
    try:
        report = collect(args.repo_root.resolve())
        canonical = encoded(report)
        if args.command == "generate":
            if args.output is None:
                sys.stdout.buffer.write(canonical)
            else:
                with args.output.open("xb") as out:
                    out.write(canonical)
            return 0
        if args.manifest == "-":
            candidate = sys.stdin.buffer.read(len(canonical) + 1)
        else:
            with Path(args.manifest).open("rb") as candidate_file:
                candidate = candidate_file.read(len(canonical) + 1)
        need(candidate == canonical, "manifest does not match canonical pinned B0 source evidence")
        if args.require_release_evidence:
            blocked = sorted(gate for gate, row in report["release_evidence"]["gates"].items()
                             if row["status"] != "verified")
            if blocked:
                print(f"s00: release blocked; unverified gates: {', '.join(blocked)}", file=sys.stderr)
                return 3
        print("s00: canonical B0 source evidence verified; release not approved")
    except (EvidenceError, ValueError) as exc:
        print(f"s00: {exc}", file=sys.stderr)
        return 2
    except OSError:
        print("s00: could not read or write manifest (generate does not overwrite)", file=sys.stderr)
        return 2
    return 0


if __name__ == "__main__":
    sys.exit(main())
