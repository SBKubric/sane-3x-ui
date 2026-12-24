"""E14 source smoke only; reuse the mon-server stub, not a second schema."""

import os
import re
import unittest
from pathlib import Path


PANEL = Path(__file__).resolve().parents[2]
MON = Path(os.environ["E14_MON"]) / "internal/panel"
ORCH = Path(os.environ["E14_ORCH"])


def source(path):
    return path.read_text(encoding="utf-8")


def role_flags(role):
    # Only the role's inline argv lists and the folded fact they concatenate.
    role = re.sub(r"#.*", "", role)
    expressions = re.findall(r"(?m)^  ansible\.builtin\.command:\n    argv: (.+)", role)
    if any(re.search(r"\+\s*panel_mon_flags\b", argv) for argv in expressions):
        expressions.extend(
            re.findall(
                r"(?m)^  ansible\.builtin\.set_fact:\n    panel_mon_flags: >-"
                r"((?:\n      .*)+)",
                role,
            )
        )
    return {
        flag.group(2)
        for expr in expressions
        for items in re.findall(r"\[([^\[\]]*)\]", expr)
        for item in items.split(",")
        if (flag := re.fullmatch(r"""(['"]?)-(\w+)\1""", item.strip()))
    }


class ContractSmoke(unittest.TestCase):
    def test_contract_three(self):
        service = source(PANEL / "web/service/monitoring_service.go")
        types = source(MON / "types.go")
        client = source(MON / "client.go")
        self.assertEqual(
            re.findall(r"(?m)^const MonContractVersion = (\d+)$", service), ["3"]
        )
        self.assertEqual(
            re.findall(r"(?m)^const RequiredContract = (\d+)$", types), ["3"]
        )
        self.assertEqual(
            re.findall(r'(?m)^\s*contractVersion\s*= "(\d+)"$', client), ["3"]
        )

    def test_routes_and_stub(self):
        controller = source(PANEL / "web/controller/monitoring.go")
        stub = source(MON / "paneltest/stub.go")
        client = source(MON / "client.go")
        self.assertIn('g.Group("/mon/v1")', controller)
        self.assertIn(
            'c.Header("X-Mon-Contract", strconv.Itoa(service.MonContractVersion))',
            controller,
        )
        self.assertRegex(client, r'(?m)^\s*contractPath\s*= "/mon/v1"$')
        self.assertRegex(client, r'(?m)^\s*contractHeader\s*= "X-Mon-Contract"$')
        self.assertIn("contract = panel.RequiredContract", stub)
        panel_routes = re.findall(r'(?m)^\s*mon\.([A-Z]+)\("([^"]+)"', controller)
        stub_routes = re.findall(
            r'case r.Method == http.Method(\w+) && route == "([^"]+)"', stub
        )
        self.assertEqual(len(panel_routes), 6)
        self.assertCountEqual(
            panel_routes, [(verb.upper(), path) for verb, path in stub_routes]
        )
        used = re.findall(r'c\.do\(ctx, http.Method(\w+), "([^"]+)"', client)
        # The client may leave DELETE to the operator; it need not call it.
        self.assertEqual(set(used) | {("Delete", "/probe")}, set(stub_routes))

    def test_role_flags_require_exact_arguments(self):
        role = """- name: Read monitoring state
  ansible.builtin.command:
    argv: ["{{ panel_bin }}", setting, -showMonToken]
"""
        self.assertIn("showMonToken", role_flags(role))
        for replacement in (
            "-showMonToken-renamed]",
            "-other]  # -showMonToken",
            "-other]  # ['-showMonToken']",
            "-other]\n  fail_msg: 'missing -showMonToken'",
        ):
            with self.subTest(replacement=replacement):
                changed = role.replace("-showMonToken]", replacement)
                self.assertNotIn("showMonToken", role_flags(changed))

    def test_orchestrator_cli(self):
        cli = source(PANEL / "main.go")
        role = source(ORCH / "roles/panel/tasks/monitoring.yml")
        flags = set(re.findall(r'settingCmd\.\w+Var\([^,]+, "(\w+)"', cli))
        used = role_flags(role)
        for name in ("monEnable", "showMonToken", "resetMonToken"):
            with self.subTest(flag=name):
                self.assertIn(name, flags)
                self.assertIn(name, used)


if __name__ == "__main__":
    unittest.main(verbosity=2)
