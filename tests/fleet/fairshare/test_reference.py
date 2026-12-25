"""Synthetic E06 reference checks; no device or runtime integration."""

import itertools
import unittest
from dataclasses import replace

import reference
from reference import AliasRead, Binding, DirectionConfig, FairShare, Frame, TICK_NS


def config(chain="A", direction="up", real="real-A", capacity=100):
    return DirectionConfig(chain, direction, real, capacity, (
        Binding("VLESS", "a", "alpha"), Binding("WG", "b", "beta"),
    ))


def read(protocol, alias, offered=0, achieved=0, backlog=0, queued=False):
    return AliasRead(protocol, alias, offered, achieved, backlog, queued)


def step(model, second, *, scope=None, a=0, b=0, queued=False, reads=None):
    scope = scope or config()
    tick = second * TICK_NS
    if reads is None:
        reads = (read("VLESS", "a", a, queued=queued), read("WG", "b", b))
    frame = Frame(scope.chain, scope.direction, scope.real, tick, tuple(reads))
    return model.step(scope.chain, scope.direction, tick, frame)


class HysteresisTests(unittest.TestCase):
    def test_exact_entry_boundary_counts_only_full_rolling_windows(self):
        model = FairShare((config(),))
        got = [step(model, second, a=45, b=45) for second in range(1, 8)]
        for result in got[:4]:
            self.assertEqual((result.health, result.reason, result.policy),
                             ("startup_degraded", "warming_window", None))
        for result in got[4:6]:
            self.assertEqual((result.health, result.policy.mode, result.policy.rates_Bps),
                             ("ready", "unshaped", ()))
        self.assertEqual(got[6].policy.mode, "shaped")
        self.assertEqual(dict(got[6].policy.rates_Bps), {"alpha": 45, "beta": 45})

    def test_rolling_window_suppresses_single_tick_burst(self):
        model = FairShare((config(),))
        for i in range(1, 13):
            # One high tick, five full windows containing it, none at >=90%.
            result = step(model, i, a=400 if i == 6 else 0)
            if i >= 5:
                self.assertEqual((result.policy.mode, result.policy.rates_Bps), ("unshaped", ()))

    def test_one_byte_per_second_below_entry_at_large_capacity(self):
        scope = config(capacity=10**20)
        model = FairShare((scope,))
        for i in range(1, 13):
            result = step(model, i, scope=scope, a=9 * 10**19 - 1)
            if i >= 5:
                self.assertEqual((result.policy.mode, result.policy.rates_Bps), ("unshaped", ()))

    def test_exit_is_strict_and_queue_breaks_the_five_interval_streak(self):
        model = FairShare((config(),))
        for i in range(1, 8):
            result = step(model, i, a=100)
        self.assertEqual(result.policy.mode, "shaped")
        for i in range(8, 18):
            self.assertEqual(step(model, i, a=70).policy.mode, "shaped")
        for i in range(18, 22):
            self.assertEqual(step(model, i, a=69).policy.mode, "shaped")
        self.assertEqual(step(model, 22, a=69, queued=True).policy.mode, "shaped")
        for i in range(23, 27):
            self.assertEqual(step(model, i, a=69).policy.mode, "shaped")
        result = step(model, 27, a=69)
        self.assertEqual((result.policy.mode, result.policy.rates_Bps), ("unshaped", ()))


class ScopeTests(unittest.TestCase):
    def test_splitting_independent_aliases_preserves_canonical_rates(self):
        plain = config(capacity=110)
        split = replace(plain, bindings=plain.bindings + (
            Binding("AWG", "a", "alpha"), Binding("WG", "third", "alpha"),
        ))
        models = FairShare((plain,)), FairShare((split,))
        for i in range(1, 8):
            one = step(models[0], i, reads=(read("VLESS", "a", offered=10, achieved=70),
                                           read("WG", "b", offered=32)))
            many = step(models[1], i, reads=(read("WG", "b", offered=32),
                                             read("AWG", "a", offered=5),
                                             read("WG", "third", achieved=70),
                                             read("VLESS", "a", offered=5)))
            self.assertEqual(many, one)
        self.assertEqual(dict(one.policy.rates_Bps), {"alpha": 70, "beta": 32})

    def test_one_real_per_chain_and_no_duplicate_binding(self):
        up = config()
        with self.assertRaises(ValueError):
            FairShare((up, config(direction="down", real="another-real")))
        with self.assertRaises(ValueError):
            FairShare((up, up))
        with self.assertRaises(ValueError):
            FairShare((replace(up, bindings=up.bindings + (Binding("VLESS", "a", None),)),))

    def test_partial_or_full_outage_on_a_leaves_independent_scopes_unchanged(self):
        scopes = (config(), config(direction="down", capacity=145),
                  config("B", "up", "real-B", 71), config("B", "down", "real-B", 21))
        for outage in ({("A", "up")}, {("A", "up"), ("A", "down")}):
            with self.subTest(outage=outage):
                test, control = FairShare(scopes), FairShare(scopes)
                previously_confirmed = {}
                for i in range(1, 30):
                    for scope in scopes:
                        key = scope.chain, scope.direction
                        offered = scope.capacity_Bps * 2 if (i <= 8 or i >= 23) else 0
                        right = step(control, i, scope=scope, a=offered, b=i % 3)
                        if key in outage and 8 <= i <= 16:
                            left = test.step(*key, i * TICK_NS)
                            self.assertEqual(left, reference.Decision(
                                "hold_last_safe", "missing_frame", previously_confirmed[key]))
                            continue
                        left = step(test, i, scope=scope, a=offered, b=i % 3)
                        if key not in outage or i < 8:
                            self.assertEqual(left, right, (i, key))
                            if i == 7:
                                self.assertEqual(sum(dict(left.policy.rates_Bps).values()), scope.capacity_Bps)
                            if i in (7, 29):
                                self.assertEqual(left.policy.mode, "shaped")
                            if i == 22:
                                self.assertEqual((left.policy.mode, left.policy.rates_Bps), ("unshaped", ()))
                        if left.health == "ready":
                            previously_confirmed[key] = left.policy


class FaultTests(unittest.TestCase):
    def test_no_previous_safe_policy_does_not_invent_zero_or_unshaped(self):
        model = FairShare((config(),))
        self.assertEqual(model.step("A", "up", TICK_NS),
                         reference.Decision("startup_degraded", "missing_frame", None))

    def test_invalid_first_frame_does_not_pin_tick_phase(self):
        first_tick = TICK_NS + 1
        good = (read("VLESS", "a", offered=100), read("WG", "b"))
        frame = Frame("A", "up", "real-A", first_tick, good)
        cases = (
            ("missing_frame", None),
            ("partial_frame", replace(frame, reads=good[:1])),
            ("partial_frame", replace(frame, complete=False)),
            ("wrong_scope", replace(frame, real="real-B")),
            ("unaligned_sample", replace(frame, end_ns=TICK_NS)),
        )
        warm = reference.Decision("startup_degraded", "warming_window", None)
        ready = reference.Decision("ready", None, reference.Policy("unshaped", 100, ()))
        shaped = reference.Decision("ready", None, reference.Policy("shaped", 100, (("alpha", 100),)))
        for reason, invalid in cases:
            with self.subTest(reason=reason, frame=invalid):
                model = FairShare((config(),))
                self.assertEqual(model.step("A", "up", first_tick, invalid),
                                 reference.Decision("startup_degraded", reason, None))
                decisions = [step(model, second, reads=good) for second in range(2, 10)]
                self.assertEqual(decisions, [warm] * 4 + [ready] * 2 + [shaped] * 2)

    def test_startup_rejects_repeated_or_regressing_ticks_before_phase_is_set(self):
        model = FairShare((config(),))
        first_tick = TICK_NS + 1
        model.step("A", "up", first_tick)
        good = (read("VLESS", "a", offered=100), read("WG", "b"))
        for tick in (first_tick, TICK_NS, first_tick):
            frame = Frame("A", "up", "real-A", tick, good)
            self.assertEqual(model.step("A", "up", tick, frame),
                             reference.Decision("startup_degraded", "clock_nonmonotonic", None))

    def test_incomplete_stale_and_wrong_scope_frames_hold_exact_policy(self):
        good = (read("VLESS", "a", offered=250), read("WG", "b", offered=200))
        changes = (
            ("partial_frame", {"reads": good[:1]}),
            ("partial_frame", {"reads": (*good, good[0])}),
            ("partial_frame", {"reads": (*good, read("WG", "unknown"))}),
            ("partial_frame", {"reads": (replace(good[0], offered_B=-1), good[1])}),
            ("partial_frame", {"reads": (replace(good[0], backlog_B=None), good[1])}),
            ("partial_frame", {"complete": False}),
            ("unaligned_sample", {"end_ns": 7 * TICK_NS}),
            ("unaligned_sample", {"end_ns": 9 * TICK_NS}),
            ("wrong_scope", {"chain": "B"}),
            ("wrong_scope", {"real": "another-real"}),
            ("wrong_scope", {"direction": "down"}),
        )
        for reason, kwargs in changes:
            with self.subTest(kwargs=kwargs):
                model = FairShare((config(),))
                for i in range(1, 8):
                    prior = step(model, i, reads=good)
                frame = replace(Frame("A", "up", "real-A", 8 * TICK_NS, good), **kwargs)
                result = model.step("A", "up", 8 * TICK_NS, frame)
                self.assertEqual(result, reference.Decision("hold_last_safe", reason, prior.policy))
                for i in range(9, 13):
                    self.assertEqual(step(model, i, a=199), reference.Decision(
                        "hold_last_safe", "warming_window", prior.policy))
                recovered = step(model, 13, a=199)
                self.assertEqual((recovered.health, dict(recovered.policy.rates_Bps)), ("ready", {"alpha": 100}))

    def test_gap_resets_entry_votes_not_just_budget(self):
        model = FairShare((config(),))
        for i in range(1, 7):
            prior = step(model, i, a=100)
        self.assertEqual(step(model, 8, a=100), reference.Decision("hold_last_safe", "tick_gap", prior.policy))
        for i in range(9, 15):
            self.assertEqual(step(model, i, a=100).policy.mode, "unshaped")
        self.assertEqual(step(model, 15, a=100).policy.mode, "shaped")

    def test_repeated_regressing_and_off_grid_ticks_do_not_rewind(self):
        model = FairShare((config(),))
        phase = 17

        def at(tick):
            return model.step("A", "up", tick, Frame("A", "up", "real-A", tick, (
                read("VLESS", "a", offered=200), read("WG", "b"),
            )))

        for i in range(1, 8):
            prior = at(i * TICK_NS + phase)
        for tick in (7 * TICK_NS + phase, 6 * TICK_NS + phase, 7 * TICK_NS + phase):
            self.assertEqual(at(tick), reference.Decision("hold_last_safe", "clock_nonmonotonic", prior.policy))
        self.assertEqual(at(7 * TICK_NS + phase + 1), reference.Decision("hold_last_safe", "off_grid", prior.policy))
        for i in range(8, 12):
            self.assertEqual(at(i * TICK_NS + phase).reason, "warming_window")
        self.assertEqual(at(12 * TICK_NS + phase), prior)


class MaxMinTests(unittest.TestCase):
    def test_integer_remainder_and_large_budget(self):
        big = 2**64
        demand = {"c": big, "b": big, "idle": 0, "a": 1}
        self.assertEqual(reference.max_min(big, demand), {
            "a": 1, "b": big // 2, "c": big // 2 - 1, "idle": 0,
        })

    def test_exhaustive_small_budgets_against_unit_round_robin(self):
        ids = ("a", "b", "c", "d")
        for size in range(len(ids) + 1):
            for values in itertools.product(range(4), repeat=size):
                demand = dict(zip(ids, values))
                for budget in range(9):
                    # Independent oracle: each byte goes to the least-served
                    # user still demanding it, then to the lowest canonical ID.
                    expected = dict.fromkeys(demand, 0)
                    for _ in range(budget):
                        eligible = [sub for sub in demand if expected[sub] < demand[sub]]
                        if not eligible:
                            break
                        expected[min(eligible, key=lambda sub: (expected[sub], sub))] += 1
                    result = reference.max_min(budget, demand)
                    self.assertEqual(result, expected, (budget, demand))
                    self.assertEqual(sum(result.values()), min(budget, sum(values)))
                    self.assertEqual(list(result), sorted(demand))
                    self.assertEqual(result, reference.max_min(budget, dict(reversed(list(demand.items())))))
                    for sub in demand:
                        self.assertLessEqual(0, result[sub])
                        self.assertLessEqual(result[sub], demand[sub])
                        if result[sub] < demand[sub]:
                            self.assertLessEqual(max(result.values()) - result[sub], 1)

    def test_invalid_budget_or_demand(self):
        for bad in (-1, 0.5, True):
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                reference.max_min(bad, {"a": 1})
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                reference.max_min(1, {"a": bad})
