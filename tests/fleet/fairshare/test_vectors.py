"""Replay literal reference expectations; vectors are neither CE nor W07P data."""

import json
from pathlib import Path
import unittest

from reference import AliasRead, Binding, Decision, DirectionConfig, FairShare, Frame, Policy, TICK_NS


class VectorTests(unittest.TestCase):
    def test_synthetic_timelines(self):
        vectors = json.loads(Path(__file__).with_name("vectors.json").read_text(encoding="utf-8"))
        self.assertEqual(vectors["kind"], "synthetic_fairshare_vectors")
        self.assertTrue(vectors["cases"])
        for case in vectors["cases"]:
            chain, real, direction = "synthetic-chain", "synthetic-real", case["direction"]
            bindings = tuple(Binding(*values) for values in case["bindings"])
            model = FairShare((DirectionConfig(chain, direction, real, case["capacity_Bps"], bindings),))
            frames = {name: tuple(AliasRead(*values) for values in rows) for name, rows in case["frames"].items()}
            previous = 0
            for through, name, health, reason, policy in case["timeline"]:
                self.assertGreater(through, previous)
                expected = Decision(health, reason, None if policy is None else Policy(
                    policy[0], policy[1], tuple(sorted(policy[2].items())),
                ))
                for second in range(previous + 1, through + 1):
                    with self.subTest(case=case["name"], second=second):
                        tick = second * TICK_NS
                        frame = Frame(chain, direction, real, tick, frames[name])
                        self.assertEqual(model.step(chain, direction, tick, frame), expected)
                previous = through
