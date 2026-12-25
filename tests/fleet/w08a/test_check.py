"""Offline CLI contract tests; even lab-shaped data needs external review."""

import copy
import json
from pathlib import Path
import subprocess
import sys
import unittest


HERE = Path(__file__).resolve().parent
FIXTURES = HERE / "fixtures"


class CheckerTests(unittest.TestCase):
    def setUp(self):
        self.bundle = json.loads((FIXTURES / "synthetic-complete.json").read_text())

    def run_checker(self, document):
        if isinstance(document, dict):
            document = json.dumps(document)
        checked = subprocess.run(
            [sys.executable, "-B", str(HERE / "check.py")],
            input=document, text=True, capture_output=True, check=False,
        )
        self.assertEqual(checked.stderr, "")
        return checked.returncode, json.loads(checked.stdout)

    def rejects(self, document, diagnostic):
        code, result = self.run_checker(document)
        self.assertEqual((code, result["verdict"], result["accepted"]), (2, "INVALID", False))
        self.assertEqual(result["error"], diagnostic)

    def test_complete_synthetic_is_never_acceptance(self):
        code, result = self.run_checker(self.bundle)
        self.assertEqual((code, result["verdict"], result["accepted"]), (3, "SYNTHETIC_ONLY", False))
        self.assertEqual(result["recovery_after_restore_ms"], {"A": 30, "B": 35})

    def test_lab_labels_never_make_an_offline_acceptance(self):
        # Handwritten by this test, NOT actual lab evidence; exercise the review-only branch.
        document = (FIXTURES / "synthetic-complete.json").read_text().replace('"synthetic"', '"lab"')
        code, result = self.run_checker(document)
        self.assertEqual((code, result["verdict"], result["accepted"]), (4, "REVIEW_REQUIRED", False))

    def test_missing_round_fixture(self):
        self.rejects((FIXTURES / "missing-round.json").read_text(), "rounds: expected exactly two rounds")

    def test_missing_path_observation(self):
        del self.bundle["rounds"][0]["baseline"]["B"]
        self.rejects(self.bundle, "rounds[0].baseline: wrong fields")

    def test_missing_second_pair_during_fault(self):
        self.bundle["rounds"][0]["during"].pop()
        self.rejects(self.bundle, "rounds[0].during: expected at least two paired observations")

    def test_repeated_fault_target(self):
        self.bundle["rounds"][1]["apply"]["chain"] = "A"
        self.rejects(self.bundle, "rounds[1].apply: wrong fault target or link state")

    def test_failure_domains_must_be_disjoint(self):
        self.bundle["paths"]["B"]["domain"] = self.bundle["paths"]["A"]["domain"]
        self.rejects(self.bundle, "paths: shared failure domain")

    def test_nodes_cannot_overlap_even_across_roles(self):
        self.bundle["paths"]["B"]["bridge"] = self.bundle["paths"]["A"]["edge"]
        self.rejects(self.bundle, "paths: repeated data-plane node")

    def test_extra_or_shared_hop_not_treated_as_healthy(self):
        probe = self.bundle["rounds"][0]["during"][0]["B"]
        probe["nodes"].insert(1, "node-1")
        self.rejects(self.bundle, "rounds[0].during[0].B: wrong observed path")

    def test_identity_change_not_accepted(self):
        self.bundle["rounds"][1]["recovery"]["B"]["subject"] = "subject-2"
        self.rejects(self.bundle, "rounds[1].recovery.B: identity, profile or method changed")

    def test_changed_profile_client_or_method_not_accepted(self):
        for field in ("profile", "client", "method"):
            with self.subTest(field=field):
                document = copy.deepcopy(self.bundle)
                document["rounds"][0]["during"][0]["B"][field] = f"{field}-9"
                self.rejects(document, "rounds[0].during[0].B: identity, profile or method changed")

    def test_healthy_peer_must_reuse_profile_without_refresh(self):
        self.bundle["rounds"][0]["during"][1]["B"]["refresh_count"] += 1
        self.rejects(self.bundle, "rounds[0].during[1].B: profile refresh counter changed")

    def test_required_states_baseline_continuity_disruption_and_recovery(self):
        for phase, chain, state in (("baseline", "A", "down"), ("during", "A", "up"),
                                    ("during", "B", "down"), ("recovery", "A", "down")):
            with self.subTest(phase=phase, chain=chain):
                document = copy.deepcopy(self.bundle)
                round_a = document["rounds"][0]
                pair = round_a[phase][0] if phase == "during" else round_a[phase]
                pair[chain]["state"] = state
                loc = "during[0]" if phase == "during" else phase
                self.rejects(document, f"rounds[0].{loc}.{chain}: unexpected probe state")

    def test_stale_recovery_precedes_restore(self):
        self.bundle["rounds"][0]["recovery"]["A"].update(start_ms=205, end_ms=238)
        self.rejects(self.bundle, "rounds[0].recovery: timestamps overlap or are out of order")

    def test_lost_sampling_coverage_during_fault(self):
        pair = self.bundle["rounds"][0]["during"][1]
        pair["B"]["end_ms"] = 225
        self.rejects(self.bundle, "rounds[0].during[1]: sampling gap exceeds planned limit")

    def test_not_comparable_without_overlap(self):
        self.bundle["rounds"][0]["baseline"]["B"].update(start_ms=61, end_ms=65)
        self.rejects(self.bundle, "rounds[0].baseline: paired attempts do not overlap")

    def test_same_transcript_record_cannot_be_reused(self):
        evidence = self.bundle["rounds"][0]["baseline"]["B"]["evidence"]
        evidence["record"] = self.bundle["rounds"][0]["baseline"]["A"]["evidence"]["record"]
        self.rejects(self.bundle, "rounds[0].baseline.B.evidence: duplicate evidence record")

    def test_retrying_old_sample_id_with_new_provenance_rejected(self):
        pair = self.bundle["rounds"][0]["during"][1]
        pair["B"]["attempt"] = self.bundle["rounds"][0]["during"][0]["B"]["attempt"]
        self.rejects(self.bundle, "rounds[0].during[1].B: duplicate attempt")

    def test_incomparable_run_clock_source_or_origin(self):
        for field, value in (("run", "run-2"), ("clock", "clock-2"),
                             ("source", "source-1"), ("origin", "lab")):
            with self.subTest(field=field):
                document = copy.deepcopy(self.bundle)
                document["rounds"][0]["during"][0]["B"]["evidence"][field] = value
                self.rejects(document, "rounds[0].during[0].B.evidence: wrong run, clock, origin or source")

    def test_expected_restore_receipt_is_necessary(self):
        self.bundle["rounds"][1]["restore"]["link_state"] = "down"
        self.rejects(self.bundle, "rounds[1].restore: wrong fault target or link state")

    def test_unsanitized_fields_or_aliases_never_echoed(self):
        document = copy.deepcopy(self.bundle)
        document["paths"]["A"]["extra"] = "do-not-print-me"
        self.rejects(document, "paths.A: wrong fields")
        self.bundle["paths"]["A"]["real"] = "do-not-print-me"
        self.rejects(self.bundle, "paths.A.real: invalid node alias")

    def test_duplicate_json_keys_are_not_last_wins(self):
        self.rejects('{"schema": "bad", "schema": "w08a-v1"}', "input: duplicate JSON key")

    def test_invalid_integer_type_or_bounds(self):
        self.bundle["rounds"][0]["baseline"]["A"]["start_ms"] = True
        self.rejects(self.bundle, "rounds[0].baseline.A.start_ms: expected bounded integer")

    def test_invalid_probe_interval(self):
        self.bundle["rounds"][0]["baseline"]["A"]["end_ms"] = 49
        self.rejects(self.bundle, "rounds[0].baseline.A: invalid attempt interval")

    def test_invalid_json_and_size_are_fail_closed(self):
        self.rejects("{", "input: invalid JSON")
        self.rejects('{"x": NaN}', "input: invalid JSON")
        self.rejects(" " * (256 * 1024 + 1), "input: exceeds 256 KiB")


if __name__ == "__main__":
    unittest.main()
