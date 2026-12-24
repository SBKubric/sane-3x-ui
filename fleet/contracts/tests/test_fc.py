"""Offline FC v1 conformance tests; no ledger, serializer, or auth stub."""

import unittest
from datetime import datetime
from decimal import Decimal
from zoneinfo import ZoneInfo

from jsonschema import Draft202012Validator, RefResolver, ValidationError

from test_c0 import FORMATS, canonical, load, reject_remote_schema, strict_json


PUBLISHED_FIELDS = {
    "period", "currency", "coveragePercent", "deficitMinor", "status", "publishedAt", "revision"
}


class FinanceContractTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.schema = load("fc/finance.schema.json")
        common = load("common.schema.json")
        Draft202012Validator.check_schema(cls.schema)
        cls.schema_id = cls.schema["$id"]
        cls.resolver = RefResolver.from_schema(
            cls.schema,
            store={common["$id"]: common},
            handlers={"http": reject_remote_schema, "https": reject_remote_schema},
        )
        cls.published = cls.validator("PublishedFinance")
        cls.current = cls.validator("CurrentFinance")
        bundle = load("fc/fixtures/wire.json")
        cls.version = bundle["contractVersion"]
        cls.wires = bundle["wires"]
        cls.values = {name: strict_json(raw) for name, raw in cls.wires.items()}

    @classmethod
    def validator(cls, definition):
        return Draft202012Validator(
            {"$ref": f"{cls.schema_id}#/$defs/{definition}"},
            resolver=cls.resolver,
            format_checker=FORMATS,
        )

    def test_exact_published_dto_round_trips_as_canonical_json(self):
        self.assertEqual(self.version, "1.0.0")
        self.assertTrue(self.schema_id.endswith("/v1/fc/finance.schema.json"))
        self.assertFalse(Draft202012Validator(self.schema).is_valid(self.values["covered"]))
        for name, value in self.values.items():
            with self.subTest(case=name):
                self.assertEqual(self.wires[name], canonical(value))
                self.current.validate(value)
                if name != "unpublished":
                    self.published.validate(value)
                    self.assertEqual(set(value), PUBLISHED_FIELDS)

    def test_public_dto_rejects_admin_amounts_details_and_unknown_fields(self):
        for field, private in {
            "incomeMinor": "999600", "expenseMinor": "1000000", "openingBalanceMinor": "0",
            "netMinor": "-400", "runningBalanceMinor": "0", "surplusMinor": "0",
            "adminNote": "synthetic private note", "audit": [], "actorId": "synthetic actor",
            "adminRevision": "3", "ledgerRevision": "4", "costBreakdown": [], "draft": {},
            "chainId": "synthetic chain", "provider": "synthetic provider",
            "paymentRecords": [], "subscriberId": "synthetic subscriber", "extra": None,
        }.items():
            with self.subTest(field=field):
                leaked = {**self.values["underfunded"], field: private}
                with self.assertRaises(ValidationError) as error:
                    self.published.validate(leaked)
                self.assertEqual(error.exception.validator, "additionalProperties")
                self.assertFalse(self.current.is_valid(leaked))

    def test_all_seven_fields_are_required(self):
        for field in PUBLISHED_FIELDS:
            with self.subTest(field=field):
                missing = self.values["covered"].copy()
                del missing[field]
                self.assertFalse(self.published.is_valid(missing))

    def test_status_distinguishes_zero_coverage_no_expenses_and_unpublished(self):
        self.assertEqual(self.values["zero-percent"]["coveragePercent"], 0)
        self.assertEqual(self.values["zero-percent"]["status"], "UNDERFUNDED")
        self.assertIsNone(self.values["no-expenses"]["coveragePercent"])
        self.assertEqual(self.values["no-expenses"]["deficitMinor"], "0")
        self.assertEqual(self.values["no-expenses"]["status"], "NO_EXPENSES")
        self.assertIsNone(self.values["unpublished"])
        self.assertFalse(self.published.is_valid(None))
        self.assertTrue(self.current.is_valid(None))
        for substitute in ({}, {"status": "UNPUBLISHED"}, {"period": "2026-12", "snapshot": None}):
            with self.subTest(substitute=substitute):
                self.assertFalse(self.current.is_valid(substitute))

    def test_percent_and_deficit_are_status_specific(self):
        self.assertEqual(self.values["underfunded"]["coveragePercent"], 99)
        self.assertEqual(self.values["underfunded"]["deficitMinor"], "400")
        self.assertEqual(self.values["covered"]["coveragePercent"], 100)
        self.assertEqual(self.values["covered"]["deficitMinor"], "0")
        for name, field, invalid in (
            ("underfunded", "coveragePercent", (100, 101, -1, 99.5, None, "99", True)),
            ("underfunded", "deficitMinor", ("0",)),
            ("covered", "coveragePercent", (99, 101, None)),
            ("covered", "deficitMinor", ("1",)),
            ("no-expenses", "coveragePercent", (0, 100)),
            ("no-expenses", "deficitMinor", ("1",)),
            ("covered", "status", ("UNKNOWN", "UNPUBLISHED", "OVERFUNDED")),
        ):
            for value in invalid:
                with self.subTest(case=name, field=field, value=value):
                    self.assertFalse(self.published.is_valid({**self.values[name], field: value}))

    def test_deficit_decimal_string_preserves_precision(self):
        value = self.values["large-deficit"]
        self.assertEqual(value["deficitMinor"], "9007199254740993")
        # Negative control for the number-based path a JS consumer must not take.
        self.assertNotEqual(Decimal(float(value["deficitMinor"])), Decimal(value["deficitMinor"]))
        for invalid in (9007199254740993, "09007199254740993", "+1", "-1", "1e3", "1.00", "1\n", None):
            with self.subTest(value=invalid):
                self.assertFalse(self.published.is_valid({**value, "deficitMinor": invalid}))

    def test_period_currency_and_c0_publication_metadata_are_strict(self):
        for field, invalid in (
            ("period", ("0000-12", "2026-00", "2026-13", "2026-1", "2026-12-01", "2026-12\n")),
            ("currency", ("rub", "RUB\n", "RUBB", "R₽B")),
            ("publishedAt", ("2026-02-30T00:00:00Z", "2026-12-01T00:00:00+00:00")),
            ("revision", (1, "01", "0", "-1", "1\n")),
        ):
            for value in invalid:
                with self.subTest(field=field, value=value):
                    self.assertFalse(self.published.is_valid({**self.values["covered"], field: value}))

    def test_synthetic_projection_vectors_separate_missing_totals_and_exact_zero(self):
        vectors = load("fc/fixtures/private/projection.json")
        self.assertEqual(vectors["contractVersion"], self.version)
        cases = vectors["cases"]
        self.assertEqual(cases["near-full"]["expectedWire"], "underfunded")
        self.assertEqual(cases["break-even"]["expectedWire"], "covered")
        # Surplus never adds any field or changes the public bytes for equal metadata.
        self.assertEqual(cases["surplus"]["expectedWire"], cases["break-even"]["expectedWire"])
        self.assertNotEqual(cases["surplus"]["inputs"], cases["break-even"]["inputs"])
        self.assertEqual(cases["known-zero"]["inputs"], {"incomeMinor": "0", "expenseMinor": "0"})
        self.assertEqual(cases["known-zero"]["expectedWire"], "no-expenses")
        self.assertEqual(cases["no-income"]["expectedWire"], "zero-percent")
        self.assertEqual(cases["large-deficit"]["expectedWire"], "large-deficit")
        for name, missing in (("missing-income", "incomeMinor"), ("missing-expense", "expenseMinor")):
            self.assertNotIn(missing, cases[name]["inputs"])
            self.assertEqual(cases[name]["expectedWire"], "unpublished")
        for name, case in cases.items():
            with self.subTest(case=name):
                self.current.validate(self.values[case["expectedWire"]])
                self.assertFalse(self.current.is_valid(case["inputs"]))

    def test_publication_timeline_preserves_snapshot_until_explicit_change(self):
        timeline = load("fc/fixtures/current-reads.json")
        self.assertEqual(timeline["contractVersion"], self.version)
        steps = timeline["steps"]
        self.assertEqual(
            [(s["after"], s["expectedWire"]) for s in steps],
            [
                ("prior-month-published", "prior-month"),
                ("local-month-rollover", "unpublished"),
                ("draft-saved", "unpublished"),
                ("publish", "underfunded"),
                ("draft-edited", "underfunded"),
                ("unpublish", "unpublished"),
                ("republish", "republished"),
                ("next-local-month-rollover", "unpublished"),
            ],
        )
        first = self.values[steps[3]["expectedWire"]]
        republished = self.values[steps[6]["expectedWire"]]
        self.assertEqual(self.wires[steps[3]["expectedWire"]], self.wires[steps[4]["expectedWire"]])
        self.assertEqual(first["period"], republished["period"])
        self.assertEqual((first["revision"], republished["revision"]), ("1", "2"))
        self.assertEqual(first["publishedAt"], steps[3]["at"])
        self.assertEqual(republished["publishedAt"], steps[6]["at"])
        self.assertIsNone(self.values[steps[5]["expectedWire"]])

    def test_current_period_is_explicit_and_never_uses_stale_fallback(self):
        timeline = load("fc/fixtures/current-reads.json")
        tz = ZoneInfo(timeline["operatorTimezone"])
        last_at = None
        for step in timeline["steps"]:
            with self.subTest(step=step["after"]):
                at = datetime.fromisoformat(step["at"])
                if last_at is not None:
                    self.assertLess(last_at, at)
                last_at = at
                period = step["currentPeriod"]
                self.validator("Period").validate(period)
                self.assertEqual(period, at.astimezone(tz).strftime("%Y-%m"))
                result = self.values[step["expectedWire"]]
                self.current.validate(result)
                if result is not None:
                    self.assertEqual(result["period"], period)
                for stale in step.get("rejectWire", []):
                    rejected = self.values[stale]
                    # A stale snapshot still passes structural validation. Selection must
                    # enforce the current month AND the active publication before returning it.
                    self.current.validate(rejected)
                    self.assertIsNone(result)
                    if step["after"] == "unpublish" and stale == "underfunded":
                        self.assertEqual(rejected["period"], period)
                    else:
                        self.assertLess(rejected["period"], period)
        by_step = {step["after"]: step for step in timeline["steps"]}
        for name in ("local-month-rollover", "next-local-month-rollover"):
            step = by_step[name]
            self.assertNotEqual(step["at"][:7], step["currentPeriod"])
        self.assertCountEqual(by_step["local-month-rollover"]["rejectWire"], ["prior-month"])
        self.assertCountEqual(by_step["draft-saved"]["rejectWire"], ["prior-month"])
        self.assertCountEqual(by_step["unpublish"]["rejectWire"], ["prior-month", "underfunded"])
        self.assertCountEqual(by_step["next-local-month-rollover"]["rejectWire"], ["republished"])
