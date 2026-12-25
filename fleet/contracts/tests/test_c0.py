"""Offline conformance tests for the shared C0 wire vocabulary."""

import json
from datetime import datetime
from pathlib import Path
import unittest

from jsonschema import Draft202012Validator, FormatChecker, RefResolver

V1 = Path(__file__).resolve().parents[1] / "v1"


def unique_object(pairs):
    obj = {}
    for key, value in pairs:
        if key in obj:
            raise ValueError(f"duplicate JSON member: {key}")
        obj[key] = value
    return obj


def reject_constant(value):
    raise ValueError(f"not a JSON value: {value}")


def strict_json(raw):
    if isinstance(raw, bytes):
        raw = raw.decode("utf-8", errors="strict")
    return json.loads(
        raw, object_pairs_hook=unique_object, parse_constant=reject_constant
    )


def load(name):
    return strict_json((V1 / name).read_bytes())


FORMATS = FormatChecker()


@FORMATS.checks("date-time", raises=ValueError)
def check_calendar(value):
    if isinstance(value, str):
        # The schema enforces the lexical UTC/nanosecond subset. Only check the calendar here.
        datetime.strptime(value[:19], "%Y-%m-%dT%H:%M:%S")
    return True


def reject_remote_schema(uri):
    raise ValueError(f"schema not registered for offline use: {uri}")


def validator(schema, name):
    # Resolve the canonical $id from the checked-in artifact; never fetch the schema URL.
    return Draft202012Validator(
        {"$ref": f"{schema['$id']}#/$defs/{name}"},
        resolver=RefResolver.from_schema(
            schema,
            handlers={"http": reject_remote_schema, "https": reject_remote_schema},
        ),
        format_checker=FORMATS,
    )


def canonical(value):
    # Fixture encoding only; not an HTTP byte-order requirement or request hash algorithm.
    return json.dumps(
        value,
        ensure_ascii=False,
        sort_keys=True,
        separators=(",", ":"),
        allow_nan=False,
    )


class BoundaryTests(unittest.TestCase):
    def test_error_status_registry_and_examples(self):
        schema = load("common.schema.json")
        codes = load("errors.json")
        samples = load("fixtures/errors.json")
        self.assertEqual(set(codes.values()), {400, 401, 403, 409, 410, 422, 426, 503})
        self.assertCountEqual(schema["$defs"]["ErrorCode"]["enum"], codes.keys())
        self.assertCountEqual([c["body"]["code"] for c in samples], list(codes))
        for case in samples:
            with self.subTest(case=case["name"]):
                validator(schema, "Error").validate(case["body"])
                self.assertEqual(case["httpStatus"], codes[case["body"]["code"]])
                self.assertEqual(case["body"], strict_json(canonical(case["body"])))
                if case["httpStatus"] in (401, 403):
                    # No target, current revision, operation existence or submitted credential disclosure.
                    self.assertEqual(
                        set(case["body"]), {"code", "message", "retryable"}
                    )

    def test_minimum_scope_matrix_against_vectors(self):
        matrix = load("scope-boundaries.json")
        fixtures = load("fixtures/scopes.json")
        codes = load("errors.json")
        covered = set()
        for case in fixtures:
            with self.subTest(case=case["name"]):
                action, principal = case["action"], case["authority"]
                rule = matrix[action]["allow"].get(principal)
                if principal == "unauthenticated":
                    code = "UNAUTHENTICATED"
                elif rule is None:
                    code = "SCOPE_DENIED"
                else:
                    actual, target = case["bound"], case["target"]
                    matches = all(
                        key in actual and key in target and actual[key] == target[key]
                        for key in rule.get("match", [])
                    )
                    claims = all(
                        actual.get(key) is True for key in rule.get("verified", [])
                    )
                    stale = any(
                        actual.get(key) is None or actual.get(key) != target.get(key)
                        for key in rule.get("fence", [])
                    )
                    code = (
                        "SCOPE_DENIED"
                        if not (matches and claims)
                        else "STALE_REVISION"
                        if stale
                        else None
                    )
                    if code is None:
                        covered.add((action, principal))
                    else:
                        self.assertIn(codes[code], (401, 403, 409))
                self.assertEqual(case["denial"], code)
        self.assertEqual(
            covered,
            {(action, a) for action, spec in matrix.items() for a in spec["allow"]},
        )

    def test_retry_and_cas_vectors(self):
        schema = load("common.schema.json")
        codes = load("errors.json")
        self.assertEqual(codes["INVALID_SYNTAX"], 400)
        key_check = validator(schema, "IdempotencyKey")
        etag_check = validator(schema, "IfMatch")
        for case in load("fixtures/mutations.json"):
            with self.subTest(case=case["name"]):
                request = case["request"]
                if_match = request.get("If-Match")
                matches = "If-Match" in request
                cached = case.get("cached")
                if not case.get("authorized", True):
                    actual = {"code": "SCOPE_DENIED"}
                elif (
                    not key_check.is_valid(request.get("Idempotency-Key"))
                    or matches != case["existing"]
                    or (matches and not etag_check.is_valid(if_match))
                ):
                    actual = {"code": "INVALID_SYNTAX"}
                elif cached and all(
                    cached[k] == request[k] for k in ("scope", "Idempotency-Key")
                ):
                    actual = (
                        {"operationId": cached["operationId"]}
                        if cached["fingerprint"] == request["fingerprint"]
                        else {"code": "IDEMPOTENCY_CONFLICT"}
                    )
                elif matches and if_match != case["currentETag"]:
                    actual = {"code": "STALE_REVISION"}
                else:
                    actual = {"newOperation": True}
                self.assertEqual(case["expected"], actual)
                if "code" in actual:
                    self.assertIn(codes[actual["code"]], (400, 403, 409))
                if "operationId" in actual:
                    validator(schema, "OperationId").validate(actual["operationId"])

    def test_sqlite_reservations_have_one_local_owner_per_table(self):
        sqlite = load("ownership.json")["sqlite"]
        self.assertCountEqual([row["owner"] for row in sqlite], ["E05", "E06", "F00"])
        self.assertCountEqual(
            [(table, row["owner"]) for row in sqlite for table in row["tables"]],
            [
                ("managed_bindings", "E05"),
                ("applied_revision", "E05"),
                ("managed_usage_cursor", "E06"),
                ("managed_usage_outbox", "E06"),
                ("managed_grant_state", "E06"),
                ("finance_period", "F00"),
                ("finance_publication", "F00"),
            ],
        )

    def test_ddl_reservations_have_one_owner_and_do_not_overlap(self):
        manifest = load("ownership.json")
        self.assertEqual(manifest["contractsOwner"], "E00")
        self.assertEqual(manifest["migrationRegistrar"], "E02")
        postgres = manifest["postgres"]
        self.assertEqual(
            {row["owner"] for row in postgres}, {"E02", "E04", "E07", "E08", "F00"}
        )
        self.assertEqual(len(postgres), len({row["schema"] for row in postgres}))
        self.assertEqual(len(postgres), len({row["package"] for row in postgres}))
        self.assertEqual(len(postgres), len({row["owner"] for row in postgres}))
        tables = []
        end = 0
        for row in sorted(postgres, key=lambda row: row["first"]):
            self.assertRegex(row["schema"], r"^fleet_[a-z][a-z_]*$")
            self.assertRegex(row["package"], r"^fleet/(?:internal/)?[a-z][a-z/]*$")
            self.assertGreater(row["first"], end)
            self.assertLessEqual(row["first"], row["last"])
            end = row["last"]
            tables.extend((table, row["owner"]) for table in row["tables"])
        self.assertEqual(len(tables), len(dict(tables)))
        self.assertEqual(dict(tables)["byte_grant"], "E07")
        self.assertEqual(dict(tables)["operation"], "E02")
        self.assertEqual(dict(tables)["finance_period"], "F00")
        self.assertTrue(
            all("finance" not in table for table, owner in tables if owner != "F00")
        )


class WireTests(unittest.TestCase):
    def test_catalog_root_cannot_accidentally_validate_arbitrary_payload(self):
        self.assertFalse(
            Draft202012Validator(load("common.schema.json")).is_valid(
                {"anything": True}
            )
        )

    def test_wire_golden(self):
        schema = load("common.schema.json")
        Draft202012Validator.check_schema(schema)
        bundle = load("fixtures/wire.json")
        self.assertEqual("1.0.0", bundle["contractVersion"])
        self.assertEqual("1", bundle["protocolVersion"])
        self.assertTrue(schema["$id"].endswith("/v1/common.schema.json"))
        self.assertEqual("1", schema["$defs"]["ProtocolVersion"]["const"])
        seen = set()
        for case in bundle["cases"]:
            with self.subTest(case=case["name"]):
                self.assertNotIn(case["name"], seen)
                seen.add(case["name"])
                self.assertIn(case["schema"], schema["$defs"])
                raw = case["wire"].encode("utf-8")
                check = validator(schema, case["schema"])
                if case.get("reject") == "json":
                    with self.assertRaises(ValueError):
                        strict_json(raw)
                    continue
                instance = strict_json(raw)
                if "reject" in case:
                    errors = list(check.iter_errors(instance))
                    actual = [(e.validator, list(e.absolute_path)) for e in errors]
                    self.assertIn((case["reject"], case["path"]), actual)
                    continue
                check.validate(instance)
                encoded = canonical(instance).encode("utf-8")
                self.assertEqual(raw, encoded)
                check.validate(strict_json(encoded))
        for required in (
            "Revision",
            "Generation",
            "Sequence",
            "Bytes",
            "QuotaBytes",
            "ExpiresAt",
            "Error",
            "Page",
            "IfMatch",
            "IdempotencyKey",
            "ProtocolVersion",
        ):
            self.assertTrue(
                any(
                    c["schema"] == required and "reject" not in c
                    for c in bundle["cases"]
                ),
                required,
            )
            self.assertTrue(
                any(c["schema"] == required and "reject" in c for c in bundle["cases"]),
                required,
            )

    def test_parser_rejects_non_utf8(self):
        with self.assertRaises(UnicodeDecodeError):
            strict_json(b'"\xff"')

    def test_ids_have_separate_semantic_names(self):
        schema = load("common.schema.json")
        for kind in (
            "Account",
            "Subscription",
            "Chain",
            "Node",
            "Assignment",
            "Profile",
            "Operation",
            "Grant",
        ):
            with self.subTest(kind=kind):
                check = validator(schema, f"{kind}Id")
                check.validate("d0000000-0000-4000-8000-000000000001")
                self.assertFalse(check.is_valid("fixture-public-bearer"))
                self.assertFalse(check.is_valid("00000000-0000-0000-0000-000000000000"))
                self.assertFalse(check.is_valid("D0000000-0000-4000-8000-000000000001"))
                self.assertFalse(
                    check.is_valid("d0000000-0000-4000-8000-000000000001\n")
                )

    def test_page_composition_checks_endpoint_item_without_opening_envelope(self):
        schema = load("common.schema.json")
        schema["$defs"]["ExampleNodePage"] = {
            "allOf": [
                {"$ref": "#/$defs/Page"},
                {"properties": {"items": {"items": {"$ref": "#/$defs/NodeId"}}}},
            ]
        }
        check = validator(schema, "ExampleNodePage")
        page = {
            "items": ["d0000000-0000-4000-8000-000000000001"],
            "nextCursor": None,
            "asOf": "2026-12-24T00:00:00Z",
            "revision": "9007199254740993",
        }
        check.validate(page)
        self.assertFalse(check.is_valid({**page, "items": ["wrong-id"]}))
        self.assertFalse(check.is_valid({**page, "unexpected": "side-channel"}))
