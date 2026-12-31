"""Synthetic unit inputs only; no fixture is a measurement."""

import hashlib
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

import evidence


FILES = ("sender.json", "receiver.json", "physical.json", "limiter.json", "byte.json",
         "byte_observed.json", "review.txt")
NS = 10**9
PHASES = ("baseline", "policy_disabled", "single", "saturated", "redistribution", "uncongested",
          "burst", "load_removed", "stale", "counter_reset", "restart", "controller_down", "recovery")
FAULTS = {"stale", "counter_reset", "restart", "controller_down"}


class EvidenceTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.bundle = Path(temp.name)

    def write(self, name, value):
        (self.bundle / name).write_text(json.dumps(value), encoding="utf-8")

    def make_bundle(self, kind="test_fixture"):
        self.review = "UNIT FIXTURE ONLY\n"
        self.manifest = {
            "kind": kind, "stage": "W07P", "lab_level": "L0", "run": "unit-fake-run",
            "chain": "unit-fake-chain", "l0_run_ref": "unit-fake-l0", "ce_commit": "1" * 40, "s01_commit": "2" * 40,
            "artifacts": {"panel": "3" * 64, "vless": "4" * 64},
        }
        self.records = {name: {"run": "unit-fake-run", "chain": "unit-fake-chain",
                               "source": "unit-fake-" + name} for name in FILES[:-1]}
        self.save_bundle()

    def save_bundle(self):
        for name, value in self.records.items():
            self.write(name, value)
        (self.bundle / "review.txt").write_text(self.review, encoding="utf-8")
        self.manifest["digests"] = {name: hashlib.sha256((self.bundle / name).read_bytes()).hexdigest()
                                    for name in FILES}
        self.write("manifest.json", self.manifest)

    def add_limiter(self):
        profiles = {
            "single": [("a", "tcp", 150, 100)],
            "redistribution": [("a", "tcp", 120, 80), ("b", "udp", 20, 20)],
            "uncongested": [("a", "tcp", 25, 25), ("b", "udp", 25, 25)],
            "burst": [("a", "tcp", 100, 54)], "load_removed": [],
        }
        saturated = [("a", "tcp", 90, 25), ("a", "udp", 90, 25), ("b", "tcp", 90, 50)]
        limiter = self.records["limiter.json"]
        limiter.update(tick_ns=NS, rolling_ns=NS, entry_util_ppm=900_000, entry_intervals=3,
                       exit_util_ppm=700_000, exit_intervals=5, fairness_tolerance_ppm=10_000,
                       limits={d: dict(budget_Bps=n, wire_limit_Bps=2*n, technical_Bps=0,
                                       bounded_burst_B=n//25, wire_burst_B=n//25,
                                       apply_delay_ns=0, measurement_error_B=0)
                               for d, n in (("up", 100), ("down", 200))})
        for name in FILES[:4]:
            self.records[name]["windows"] = []
        for d, scale in (("up", 1), ("down", 2)):
            for index, phase in enumerate(PHASES):
                duration = NS // 2 if phase == "burst" else NS
                window = dict(phase=phase, direction=d, start_ns=index*NS, end_ns=index*NS+duration)
                flows = profiles.get(phase, saturated)
                identities = [dict(sub=sub, transport=transport, protocol="vless", flow=f"f{j}")
                              for j, (sub, transport, _, _) in enumerate(flows)]
                self.records["sender.json"]["windows"].append(dict(window, flows=[
                    dict(identity, offered_B=offered*scale, sent_B=goodput*scale, packets=1)
                    for identity, (_, _, offered, goodput) in zip(identities, flows)]))
                self.records["receiver.json"]["windows"].append(dict(window, latency_samples=len(flows),
                    latency_p95_ns=2 if flows else None, latency_p99_ns=3 if flows else None, flows=[
                        dict(identity, goodput_B=goodput*scale, packets=1)
                        for identity, (_, _, _, goodput) in zip(identities, flows)]))
                self.records["physical.json"]["windows"].append(dict(window, technical_B=0,
                    wire_B=sum(goodput*scale for _, _, _, goodput in flows), packets=len(flows), lost_packets=0))
                cap = {} if phase in {"baseline", "policy_disabled", "uncongested", "load_removed"} else {
                    sub: ({"a": 80, "b": 20}[sub] if phase == "redistribution"
                          else 50 if phase in FAULTS | {"saturated", "recovery"} else 100)*scale
                    for sub, _, _, _ in flows}
                mode = {"baseline": "no_adapter", "policy_disabled": "disabled"}.get(phase,
                         "hold_last_safe" if phase in FAULTS else "enabled")
                limiter["windows"].append(dict(window, mode=mode, applied_Bps=cap,
                    before_fault_Bps=cap if phase in FAULTS else {},
                    contended_users=sorted({sub for sub, _, offered, goodput in flows if offered > goodput}),
                    queue_samples=len(flows), queue_p95_ns=0 if flows else None,
                    queue_p99_ns=1 if flows else None, cpu_ns=100, rss_bytes=1000,
                    disconnects=0, stabilization_ns=10 if flows else None))
        self.save_bundle()

    def window(self, filename, phase, direction="up"):
        return next(row for row in self.records[filename]["windows"]
                    if (row["phase"], row["direction"]) == (phase, direction))

    def add_bytes(self, method="hard"):
        state, observed = (self.records[name] for name in ("byte.json", "byte_observed.json"))
        if method in {"measured_margin", "mixed"}:
            self.review += "BOUND unit-fake-proof: UNIT FIXTURE ONLY; no physical proof\n"
        state["method"] = method
        state["trials"], observed["trials"] = [], []
        scoped = [f"{protocol}/{direction}" for protocol in sorted(self.manifest["artifacts"].keys() - {"panel"})
                  for direction in ("up", "down")]
        for case in ("exhaustion", "restart", "controller_down"):
            grant = f"unit-fake-{case}"
            state_trial = dict(case=case, grant=grant, sub="a", grant_after=grant, grant_B=100*len(scoped),
                               newly_issued_B=0, executors={})
            obs_trial = dict(case=case, grant=grant, sub="a", executors={}, fault_ns=None if case == "exhaustion" else 80)
            for index, executor in enumerate(scoped):
                span = [index*100, (index+1)*100]
                policy = dict(span_B=span, span_after_B=span.copy(), margin_B=0)
                selected = method
                if method == "mixed":
                    selected = "hard" if executor.startswith("vless/") else "measured_margin"
                    policy["method"] = selected
                obs = dict(trigger_ns=100, detected_ns=101, stopped_ns=103, end_ns=NS+103,
                           emitted_before_B=100, tail_B=0, emitted_after_B=0, attempted_after_B=10)
                if selected == "hard":
                    debit_ns, emit_ns = (3, 4) if case == "exhaustion" else (95, 100)
                    policy["trace"] = [dict(persist_ns=1, emit_ns=2, persisted_B=60, emitted_B=60),
                                       dict(persist_ns=debit_ns, emit_ns=emit_ns, persisted_B=100, emitted_B=100)]
                else:
                    policy.update(bound_kind="enforced_physical", bound_ref="unit-fake-proof", max_Bps=1000,
                                  detection_bound_ns=10, stop_bound_ns=20, queued_inflight_B=3, margin_B=4)
                    obs.update(emitted_before_B=96, tail_B=4)
                state_trial["executors"][executor] = policy
                obs_trial["executors"][executor] = obs
            state["trials"].append(state_trial)
            observed["trials"].append(obs_trial)
        self.save_bundle()

    def byte_record(self, filename="byte.json", case="exhaustion", direction="up"):
        return next(t for t in self.records[filename]["trials"] if t["case"] == case)["executors"][f"vless/{direction}"]

    def cli(self, *args):
        return subprocess.run(
            [sys.executable, "-B", str(Path(__file__).with_name("evidence.py")),
             str(self.bundle), *args], capture_output=True, text=True, check=False,
        )

    def test_default_cli_rejects_explicitly_non_runtime_fixture(self):
        self.write("manifest.json", {"kind": "test_fixture"})
        result = self.cli()
        self.assertEqual(result.returncode, 2)
        self.assertIn("test_fixture is not runtime evidence", result.stderr)
        self.assertEqual(result.stdout, "")

    def assert_rejected(self, reason, *args):
        result = self.cli(*args)
        self.assertEqual(result.returncode, 2, result.stderr)
        self.assertIn(reason, result.stderr)
        self.assertEqual(result.stdout, "")

    def test_digest_mismatch_rejects_altered_export(self):
        self.make_bundle()
        self.write("receiver.json", {"tampered": True})
        self.assert_rejected("receiver.json: digest mismatch", "--fixture")

    def test_ui_cannot_be_substituted_for_independent_endpoint(self):
        self.make_bundle()
        self.records["receiver.json"]["source"] = self.records["limiter.json"]["source"]
        self.save_bundle()
        self.assert_rejected("sources must be distinct", "--fixture")

    def test_run_mixing_rejected_even_with_matching_digests(self):
        self.make_bundle()
        self.records["receiver.json"]["run"] = "other-run"
        self.save_bundle()
        self.assert_rejected("receiver.json: different run or chain", "--fixture")

    def test_fixture_option_does_not_accept_lab_input(self):
        self.make_bundle(kind="lab")
        self.assert_rejected("--fixture requires test_fixture", "--fixture")

    def test_provenance_fields_require_literal_pins(self):
        self.make_bundle()
        self.manifest["s01_commit"] = " " + "2" * 40
        self.save_bundle()
        self.assert_rejected("s01_commit: expected full commit", "--fixture")

    def test_matched_limiter_exports_report_goodput_by_canonical_user(self):
        self.make_bundle()
        self.add_limiter()
        self.add_bytes()
        result = self.cli("--fixture")
        self.assertEqual(result.returncode, 0, result.stderr)
        report = json.loads(result.stdout)
        self.assertEqual(report["verdict"], "NON_RUNTIME_FIXTURE")
        self.assertEqual(report["limiter"]["saturated/up"]["goodput_B"], {"a": 50, "b": 50})
        self.assertEqual(report["byte"]["exhaustion"]["emitted_B"], 200)

    def test_explain_only_adds_window_comparisons(self):
        self.prepare_finite("hard")
        plain = evidence.validate(self.bundle, allow_fixture=True)
        cli = self.cli("--fixture")
        self.assertEqual(cli.returncode, 0, cli.stderr)
        self.assertEqual(json.loads(cli.stdout), plain)
        self.assertEqual(plain["verdict"], "NON_RUNTIME_FIXTURE")
        detailed = evidence.validate(self.bundle, allow_fixture=True, explain=True)
        detailed = json.loads(json.dumps(detailed))
        for control in self.records["limiter.json"]["windows"]:
            phase, direction = control["phase"], control["direction"]
            label = f"{phase}/{direction}"
            with self.subTest(window=label):
                self.assertNotIn("comparison", plain["limiter"][label])
                comparison = detailed["limiter"][label].pop("comparison")
                self.assertEqual(comparison["applied_Bps"], control["applied_Bps"])
                budget = 100 if direction == "up" else 200
                if phase == "burst":
                    budget //= 2
                self.assertEqual(comparison["budget_B"], {"numerator": budget, "denominator": 1})
                fields = {"budget_B", "applied_Bps"}
                if phase in {"single", "saturated", "redistribution", "uncongested", "recovery"}:
                    fields.add("canonical_B")
                if phase == "saturated":
                    fields.add("per_flow_B")
                self.assertEqual(set(comparison), fields)
                for field in fields - {"budget_B", "applied_Bps"}:
                    self.assertEqual(set(comparison[field]), set(plain["limiter"][label]["offered_B"]))
        self.assertEqual(detailed, plain)

    def test_explain_exact_targets_by_subscription(self):
        self.prepare_finite("hard")
        # Keep 100 B/s net, but extend the final up window by 5 ms.
        self.records["limiter.json"]["limits"]["up"].update(budget_Bps=101, technical_Bps=1)
        for name in FILES[:4]:
            self.window(name, "recovery")["end_ns"] += 5_000_000
        self.save_bundle()
        windows = evidence.validate(self.bundle, allow_fixture=True, explain=True)["limiter"]
        saturated = windows["saturated/up"]["comparison"]
        self.assertEqual(saturated["canonical_B"], {"a": {"numerator": 50, "denominator": 1},
                                                    "b": {"numerator": 50, "denominator": 1}})
        self.assertEqual(saturated["per_flow_B"], {"a": {"numerator": 200, "denominator": 3},
                                                   "b": {"numerator": 100, "denominator": 3}})
        self.assertEqual(windows["redistribution/up"]["comparison"]["canonical_B"],
                         {"a": {"numerator": 80, "denominator": 1}, "b": {"numerator": 20, "denominator": 1}})
        recovery = windows["recovery/up"]["comparison"]
        self.assertEqual(recovery["budget_B"], {"numerator": 201, "denominator": 2})
        self.assertEqual(recovery["applied_Bps"], {"a": 50, "b": 50})
        self.assertEqual(recovery["canonical_B"], {"a": {"numerator": 201, "denominator": 4},
                                                   "b": {"numerator": 201, "denominator": 4}})

    def test_explain_preserves_rejections(self):
        self.prepare_finite("hard")
        with self.assertRaisesRegex(evidence.EvidenceError, "test_fixture is not runtime evidence"):
            evidence.validate(self.bundle, explain=True)
        self.records["limiter.json"]["fairness_tolerance_ppm"] = 350_000
        self.save_bundle()
        for explain in (False, True):
            with self.subTest(explain=explain), self.assertRaisesRegex(
                    evidence.EvidenceError, "saturated/up: max-min evidence inconclusive: cannot distinguish"):
                evidence.validate(self.bundle, allow_fixture=True, explain=explain)

    def test_receiver_window_must_align_with_sender(self):
        self.make_bundle()
        self.add_limiter()
        self.window("receiver.json", "saturated")["end_ns"] -= 1
        self.save_bundle()
        self.assert_rejected("saturated/up: unaligned windows", "--fixture")

    def test_equal_per_flow_is_not_equal_per_user(self):
        self.make_bundle()
        self.add_limiter()
        for role, field in (("receiver.json", "goodput_B"), ("sender.json", "sent_B")):
            for flow, size in zip(self.window(role, "saturated")["flows"], (33, 33, 34)):
                flow[field] = size
        self.window("limiter.json", "saturated")["applied_Bps"] = {"a": 66, "b": 34}
        self.save_bundle()
        self.assert_rejected("saturated/up: max-min", "--fixture")

    def test_saturated_tolerance_cannot_hide_equal_per_flow_allocation(self):
        self.prepare_finite("hard")
        limiter = self.records["limiter.json"]
        limiter["fairness_tolerance_ppm"] = 350_000
        limiter["limits"]["up"]["measurement_error_B"] = 1
        for role, field in (("receiver.json", "goodput_B"), ("sender.json", "sent_B")):
            for flow, size in zip(self.window(role, "saturated")["flows"], (33, 33, 34)):
                flow[field] = size
        self.window("limiter.json", "saturated")["applied_Bps"] = {"a": 66, "b": 34}
        self.save_bundle()
        self.assert_rejected("saturated/up: max-min evidence inconclusive: cannot distinguish equal-per-flow", "--fixture")

    def test_saturated_policy_separation_requires_strict_gap_at_boundary(self):
        self.prepare_finite("hard")
        # 3:1 flows: on upload the alternatives are 75/25 and 50/50.
        for direction in ("up", "down"):
            for role, fields in (("sender.json", ("offered_B", "sent_B")), ("receiver.json", ("goodput_B",))):
                row = self.window(role, "saturated", direction)
                flow = row["flows"][0]
                extra = dict(flow, flow="extra")
                for field in fields:
                    extra[field] //= 2
                    flow[field] -= extra[field]
                row["flows"].append(extra)
            self.window("physical.json", "saturated", direction)["packets"] += 1

        limiter = self.records["limiter.json"]
        limiter["limits"]["up"]["measurement_error_B"] = 1
        limiter["fairness_tolerance_ppm"] = 479_999
        self.save_bundle()
        result = self.cli("--fixture")
        self.assertEqual(result.returncode, 0, result.stderr)

        # 48% of 50 B + 1 B of uncertainty touches the 25 B policy difference.
        limiter["fairness_tolerance_ppm"] = 480_000
        self.save_bundle()
        self.assert_rejected("saturated/up: max-min evidence inconclusive: cannot distinguish equal-per-flow", "--fixture")

    def test_saturated_flow_comparison_accounts_for_offered_demand_per_flow(self):
        self.prepare_finite("hard")
        sender = self.window("sender.json", "saturated")["flows"]
        receiver = self.window("receiver.json", "saturated")["flows"]
        sender[0].update(offered_B=75, sent_B=49)
        sender[1].update(offered_B=1, sent_B=1)
        receiver[0]["goodput_B"], receiver[1]["goodput_B"] = 49, 1
        self.save_bundle()
        # Water-filling flows yields 50.5/49.5; counting all flows as backlogged would predict 66.7/33.3.
        self.assert_rejected("saturated/up: max-min evidence inconclusive: cannot distinguish equal-per-flow", "--fixture")

    def test_fairness_requires_whole_uncertainty_interval_within_tolerance(self):
        self.prepare_finite("hard")
        limiter = self.records["limiter.json"]
        limiter["fairness_tolerance_ppm"] = 50_000
        limiter["limits"]["up"]["measurement_error_B"] = 1
        self.save_bundle()
        result = self.cli("--fixture")
        self.assertEqual(result.returncode, 0, result.stderr)
        for role, field in (("receiver.json", "goodput_B"), ("sender.json", "sent_B")):
            for flow, size in zip(self.window(role, "saturated")["flows"], (26, 26, 48)):
                flow[field] = size
        self.save_bundle()
        self.assert_rejected("saturated/up: max-min evidence inconclusive", "--fixture")

    def test_burst_must_fit_measured_allowance(self):
        self.make_bundle()
        self.add_limiter()
        self.records["limiter.json"]["limits"]["up"]["bounded_burst_B"] = 3
        self.save_bundle()
        self.assert_rejected("burst/up: aggregate payload exceeds bound", "--fixture")

    def test_stale_does_not_permit_cap_release(self):
        self.make_bundle()
        self.add_limiter()
        self.window("limiter.json", "stale")["applied_Bps"] = {}
        self.save_bundle()
        self.assert_rejected("stale/up: no retained safe policy", "--fixture")

    def test_missing_directional_baseline_is_not_evidence(self):
        self.make_bundle()
        self.add_limiter()
        self.records["receiver.json"]["windows"].remove(self.window("receiver.json", "baseline", "down"))
        self.save_bundle()
        self.assert_rejected("receiver.json: incomplete window matrix", "--fixture")

    def test_saturated_scope_requires_same_sub_across_protocols(self):
        self.make_bundle()
        self.add_limiter()
        self.manifest["artifacts"]["wg"] = "5" * 64
        for role, field, value in (("sender.json", "sent_B", 25), ("receiver.json", "goodput_B", 25)):
            row = self.window(role, "saturated", "down")
            flow = row["flows"][2]
            flow.update(protocol="wg", **{field: 2*value})
            row["flows"].append(dict(flow, transport="udp", flow="f3"))
        self.save_bundle()
        self.assert_rejected("saturated/down: no shared canonical sub across scoped protocols", "--fixture")

    def test_technical_traffic_must_fit_directional_reserve(self):
        self.make_bundle()
        self.add_limiter()
        self.window("physical.json", "saturated", "down").update(wire_B=201, technical_B=1)
        self.save_bundle()
        self.assert_rejected("saturated/down: technical load exceeds reserved capacity", "--fixture")

    def prepare_finite(self, method):
        self.make_bundle()
        self.add_limiter()
        self.add_bytes(method)

    def test_margin_uses_ceiling_and_consumes_grant(self):
        self.prepare_finite("measured_margin")
        result = self.cli("--fixture")
        self.assertEqual(result.returncode, 0, result.stderr)
        report = json.loads(result.stdout)
        self.assertEqual(report["byte"]["exhaustion"]["reserved_margin_B"], 8)
        self.assertEqual(report["byte"]["exhaustion"]["emitted_B"], 200)

    def test_scoped_protocols_can_share_grant_with_different_enforcement_methods(self):
        self.make_bundle()
        self.add_limiter()
        self.manifest["artifacts"]["wg"] = "5" * 64
        for direction in ("up", "down"):
            for role, counts in (("sender.json", ("offered_B", "sent_B")), ("receiver.json", ("goodput_B",))):
                row = self.window(role, "saturated", direction)
                for flow in row["flows"][:2]:
                    extra = dict(flow, protocol="wg", flow="wg-" + flow["flow"])
                    for field in counts:
                        extra[field] //= 2
                        flow[field] -= extra[field]
                    row["flows"].append(extra)
        self.add_bytes("mixed")
        result = self.cli("--fixture")
        self.assertEqual(result.returncode, 0, result.stderr)
        summary = json.loads(result.stdout)["byte"]["exhaustion"]
        self.assertEqual(summary["grant_B"], 400)
        self.assertEqual(summary["executors"]["wg/up"]["required_margin_B"], 4)
        self.assertEqual(summary["executors"]["vless/up"]["required_margin_B"], 0)

    def test_margin_rejects_rounding_down(self):
        self.prepare_finite("measured_margin")
        self.byte_record()["margin_B"] = 3
        self.save_bundle()
        self.assert_rejected("margin below conservative bound (4 B)", "--fixture")

    def test_margin_requires_exact_nonempty_review_anchor(self):
        for text, reason in (
            ("Notes mention unit-fake-proof\n", "bound_ref unit-fake-proof not found in review.txt"),
            ("BOUND unit-fake-proof-extra: different ID\n", "bound_ref unit-fake-proof not found in review.txt"),
            ("BOUND unit-fake-proof: \n", "review.txt: empty physical proof entry"),
        ):
            with self.subTest(text=text):
                self.prepare_finite("measured_margin")
                self.review = "UNIT FIXTURE ONLY\n" + text
                self.save_bundle()
                self.assert_rejected(reason, "--fixture")

    def test_margin_rejects_duplicate_review_anchor_even_with_identical_text(self):
        self.prepare_finite("measured_margin")
        self.review += self.review.splitlines()[1] + "\n"
        self.save_bundle()
        self.assert_rejected("review.txt: duplicate physical proof entry unit-fake-proof", "--fixture")

    def test_margin_reports_verified_anchor_for_independent_review(self):
        self.prepare_finite("measured_margin")
        result = self.cli("--fixture")
        self.assertEqual(result.returncode, 0, result.stderr)
        report = json.loads(result.stdout)
        self.assertEqual(report["verdict"], "NON_RUNTIME_FIXTURE")
        self.assertEqual(report.get("review_sha256"), self.manifest["digests"]["review.txt"])
        review = report["byte"]["exhaustion"]["executors"]["vless/up"].get("bound_review")
        self.assertEqual(review, {"file": "review.txt", "line": 2, "ref": "unit-fake-proof",
                                  "status": "INDEPENDENT_REVIEW_REQUIRED"})

    def test_margin_review_anchor_must_be_in_digest_verified_bytes(self):
        self.prepare_finite("measured_margin")
        (self.bundle / "review.txt").write_text(self.review.replace("no physical proof", "altered"), encoding="utf-8")
        self.assert_rejected("review.txt: digest mismatch", "--fixture")

    def test_observed_peak_is_not_an_enforceable_upper_bound(self):
        self.prepare_finite("measured_margin")
        self.byte_record()["bound_kind"] = "observed_peak"
        self.save_bundle()
        self.assert_rejected("no enforceable physical upper bound", "--fixture")

    def test_excess_stop_latency_rejects_even_when_no_byte_overshoot(self):
        self.prepare_finite("measured_margin")
        self.byte_record("byte_observed.json").update(stopped_ns=150, end_ns=NS+150)
        self.save_bundle()
        self.assert_rejected("observed detection or stop exceeds bound", "--fixture")

    def test_after_stop_one_emitted_byte_is_a_failure(self):
        self.prepare_finite("measured_margin")
        self.byte_record("byte_observed.json")["emitted_after_B"] = 1
        self.save_bundle()
        self.assert_rejected("traffic escaped after stop", "--fixture")

    def test_hard_gate_requires_persistent_debit_before_emission(self):
        self.prepare_finite("hard")
        self.byte_record()["trace"][0]["persist_ns"] = 3
        self.save_bundle()
        self.assert_rejected("emission without prior persistent debit", "--fixture")

    def test_shared_grant_rejects_overlapping_ranges_even_if_sum_fits(self):
        self.prepare_finite("hard")
        self.byte_record(direction="down").update(span_B=[90, 190], span_after_B=[90, 190])
        self.save_bundle()
        self.assert_rejected("overlapping executor reservations", "--fixture")

    def test_controller_down_cannot_extend_grant(self):
        self.prepare_finite("hard")
        self.records["byte.json"]["trials"][-1]["newly_issued_B"] = 1
        self.save_bundle()
        self.assert_rejected("controller_down: grant reissued or extended", "--fixture")

    def test_fault_must_precede_exhaustion(self):
        self.prepare_finite("hard")
        self.records["byte_observed.json"]["trials"][-1]["fault_ns"] = 101
        self.save_bundle()
        self.assert_rejected("controller_down: fault not witnessed before cutoff", "--fixture")

    def test_hard_fault_must_precede_traced_exhaustion_not_just_reported_cutoff(self):
        for case in ("restart", "controller_down"):
            for debit_ns, emit_ns in ((3, 4), (80, 90), (79, 90)):
                with self.subTest(case=case, debit_ns=debit_ns, emit_ns=emit_ns):
                    self.prepare_finite("hard")
                    self.byte_record(case=case)["trace"][-1].update(persist_ns=debit_ns, emit_ns=emit_ns)
                    self.save_bundle()
                    self.assert_rejected(f"{case}/vless/up: fault not witnessed before hard reservation exhaustion",
                                         "--fixture")

    def test_quota_evidence_requires_same_sub_in_both_sources(self):
        self.prepare_finite("hard")
        self.records["byte_observed.json"]["trials"][0]["sub"] = "b"
        self.save_bundle()
        self.assert_rejected("exhaustion: canonical byte identity mismatch", "--fixture")

    def test_pending_finite_mode_never_claims_support(self):
        self.prepare_finite("hard")
        self.records["byte.json"].update(method="pending", reason="unit-no-stop-bound")
        self.save_bundle()
        self.assert_rejected("finite mode PENDING", "--fixture")


if __name__ == "__main__":
    unittest.main()
