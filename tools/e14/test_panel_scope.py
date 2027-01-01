"""Run from the repository root: python3 tools/e14/test_panel_scope.py."""
import os
import subprocess
import unittest


class PanelScope(unittest.TestCase):
    def scope(self, **overrides):
        env = dict(os.environ, GITHUB_EVENT_NAME="pull_request",
                   GITHUB_BASE_REF="feat-multiple-routes", GITHUB_RUN_NUMBER="31",
                   PR_BASE="a" * 40, PR_HEAD="b" * 40)
        env.update(overrides)
        from panel_scope import select
        return select(env, git=self.git)

    def setUp(self):
        self.paths = [b"fleet/internal/feed/reader.go"]
        self.parents = b"a" * 40 + b" " + b"b" * 40 + b"\n"

    def git(self, *args):
        if args[0] == "diff":
            self.assertIn("--no-renames", args)
            self.assertIn("-z", args)
            return b"".join(p + b"\0" for p in self.paths)
        return self.parents

    def test_isolated_changes(self):
        self.paths.extend([b"fleet/cmd/fleet/main.go", b"fleet/migrations/e08/catalog.sql",
                           b"tests/fleet/descriptor_handoff/testdata/test.go",
                           b"tests/fleet/descriptor_handoff/run.sh"])
        self.assertEqual(self.scope(), "fleet")

    def test_full_for_shared_or_unknown_files(self):
        for path in [b"go.mod", b"web/service/x.go", b"fleet/contracts/v1/api.json",
                     b"tests/fleet/fairshare/vectors.json", b"fleet/go.mod", b"fleet/go.sum",
                     b"fleet/internal/new/go.mod", b".github/workflows/ci.yml",
                     b"tests/fleet/usage_handoff/run.sh", b"fleet/cmd/x/go.work",
                     b"tests/fleet/new/x", b"fleet/internal-other/x", b"web/odd\nname"]:
            with self.subTest(path=path):
                self.paths = [b"fleet/internal/x.go", path]
                self.assertEqual(self.scope(), "full")

    def test_periodic_and_non_integration_runs(self):
        for change in [dict(GITHUB_RUN_NUMBER="40"), dict(GITHUB_RUN_NUMBER=""),
                       dict(GITHUB_EVENT_NAME="push"), dict(GITHUB_EVENT_NAME="workflow_dispatch"),
                       dict(GITHUB_BASE_REF="main"), dict(PR_BASE=""), dict(PR_HEAD="a" * 40)]:
            with self.subTest(change=change):
                self.assertEqual(self.scope(**change), "full")

    def test_uncertain_diff(self):
        self.paths = []
        self.assertEqual(self.scope(), "full")

        def broken(*args):
            raise subprocess.CalledProcessError(1, args)

        self.git = broken
        self.assertEqual(self.scope(), "full")


if __name__ == "__main__":
    unittest.main()
