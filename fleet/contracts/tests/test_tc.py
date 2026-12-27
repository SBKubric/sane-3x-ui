"""Offline TC schema and fixture checks, not a Mini App verifier or auth engine."""

import json
from datetime import datetime
from pathlib import Path
import unittest
from urllib.parse import parse_qsl

from jsonschema import Draft202012Validator, FormatChecker, RefResolver


V1 = Path(__file__).resolve().parents[1] / "v1"
CATALOG_ID = "https://schemas.sane-3x-ui.invalid/fleet/contracts/v1/tc/cabinet.schema.json"
FORMATS = FormatChecker()
ACCOUNT_A = "d0000000-0000-4000-8000-000000000001"
ACCOUNT_B = "d0000000-0000-4000-8000-000000000004"
FOREIGN_ACCOUNT = "d0000000-0000-4000-8000-000000000003"
SUBSCRIBER_A = {"kind": "subscriber", "accountId": ACCOUNT_A, "expiresAt": "2026-12-24T12:15:00Z"}
SUBSCRIBER_B = {**SUBSCRIBER_A, "accountId": ACCOUNT_B}
GATE = {"kind": "request-gate", "expiresAt": "2026-12-24T12:15:00Z"}
CENTRAL = {"kind": "admin", "scope": "central", "role": "user-support", "expiresAt": "2026-12-24T12:20:00Z"}
LEGACY = {**CENTRAL, "scope": "standalone", "role": "read-only"}
SUCCESS_DTOS = {
    "accountChoices": "AccountChoices", "adminSwitch": "AdminSession",
    "decideRequest": "RequestOperationResult", "readRequestOperation": "RequestOperationResult",
    "requestGate": "RequestGateStatus", "requestsPage": "RequestsPage",
    "subscriberMetadata": "SubscriberMetadata", "subscriberProfile": "SubscriberProfile",
    "switchAccount": "SubscriberSession", "usersPage": "UsersPage",
}


@FORMATS.checks("date-time", raises=ValueError)
def check_calendar(value):
    if isinstance(value, str):
        datetime.strptime(value[:19], "%Y-%m-%dT%H:%M:%S")
    return True


def unique_object(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError(f"duplicate member: {key}")
        result[key] = value
    return result


def reject_constant(value):
    raise ValueError(f"not a JSON value: {value}")


def load(name):
    return json.loads(
        (V1 / name).read_text(encoding="utf-8"),
        object_pairs_hook=unique_object, parse_constant=reject_constant,
    )


class OfflineResolver(RefResolver):
    def resolve_remote(self, uri):
        raise ValueError(f"schema not registered for offline use: {uri}")


class TCContractTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.schema = load("tc/cabinet.schema.json")
        cls.common = load("common.schema.json")
        cls.codes = load("errors.json")
        bundle = load("tc/fixtures/golden.json")
        cls.version = bundle["contractVersion"]
        cls.responses = bundle["responses"]
        cls.outcomes = bundle["outcomes"]
        cls.decisions = bundle["decisions"]
        cls.operation_responses = bundle["operationResponses"]
        cls.exchange = load("tc/fixtures/exchange.json")
        cls.finance = load("tc/fixtures/finance-boundary.json")

    def check(self, name):
        resolver = OfflineResolver.from_schema(self.schema, store={self.common["$id"]: self.common})
        return Draft202012Validator(
            {"$ref": f"{CATALOG_ID}#/$defs/{name}"}, resolver=resolver, format_checker=FORMATS,
        )

    def reply(self, case):
        return self.responses[case["response"]]

    def expect(self, case, status, schema, body=None):
        reply = self.reply(case)
        self.assertEqual((reply["httpStatus"], reply["schema"]), (status, schema))
        if body is not None:
            self.assertEqual(reply["body"], body)
        return reply["body"]

    def expect_error(self, case, code):
        status = self.codes[code]
        dto = "MutationConflict" if status == 409 else "Error"
        body = self.expect(case, status, dto)
        self.assertEqual(body["code"], code)
        self.assertEqual(set(body), {"code", "message", "retryable"})

    def assert_operation_response(self, operation, case):
        reply = self.reply(case)
        status = reply["httpStatus"]
        self.assertIn(operation, self.operation_responses)
        self.assertEqual(self.operation_responses[operation].get(str(status)), reply["schema"])
        if status == 409:
            self.assertIs(case.get("authorizedWrite"), True)

    def test_conflicts_cannot_be_routed_to_reads_exchange_or_unauthorized_writes(self):
        self.assertEqual(set(self.operation_responses), set(SUCCESS_DTOS) | {"exchange"})
        self.assertEqual(self.operation_responses["decideRequest"]["409"], "MutationConflict")
        controls = {case["operation"]: case for case in self.outcomes.values()}
        controls["exchange"] = self.exchange["cases"]["verified-bound"]
        for scenario in ("request-stale", "request-idempotency-conflict"):
            case = self.outcomes[scenario]
            reply = self.reply(case)
            self.assertEqual(reply["httpStatus"], 409)
            self.assert_operation_response("decideRequest", case)
            self.assertFalse(self.check("Error").is_valid(reply["body"]))
            for operation in self.operation_responses.keys() - {"decideRequest"}:
                # Set authorization true so this fails on the operation, not on the flag.
                wrong = {**controls[operation], "response": case["response"], "authorizedWrite": True}
                with self.subTest(scenario=scenario, operation=operation), self.assertRaises(AssertionError):
                    self.assert_operation_response(operation, wrong)
            for denied in ("request-replay-denied", "request-csrf-denied"):
                wrong = {**self.outcomes[denied], "response": case["response"]}
                with self.subTest(scenario=scenario, denied=denied), self.assertRaises(AssertionError):
                    self.assert_operation_response("decideRequest", wrong)
        for name in ("invalid", "unauthenticated", "denied", "unavailable"):
            self.assertFalse(self.check("MutationConflict").is_valid(self.responses[name]["body"]))

    def test_versioned_catalog_and_every_wire_response(self):
        self.assertEqual((self.schema["$id"], self.version), (CATALOG_ID, "1.0.0"))
        Draft202012Validator.check_schema(self.schema)
        self.assertFalse(Draft202012Validator(self.schema).is_valid({}))
        roles = self.schema["$defs"]["AdminSession"]["properties"]["role"]["enum"]
        self.assertCountEqual(roles, load("scope-boundaries.json")["readChainSummary"]["allow"])
        handled = set()
        for cases in (self.outcomes, self.exchange["cases"], self.finance["currentCases"]):
            handled.update(case["response"] for case in cases.values() if "response" in case)
        handled.update(case["otherActionsResponse"] for case in self.finance["privateCases"].values())
        handled.update(case["response"] for case in self.finance["draftEditDenials"])
        self.assertEqual(handled, self.responses.keys())
        for operation, dto in {**SUCCESS_DTOS, "exchange": "TelegramExchangeResult"}.items():
            with self.subTest(operation=operation):
                self.assertEqual(self.operation_responses[operation]["200"], dto)
        for name, case in self.outcomes.items():
            with self.subTest(outcome=name):
                self.assert_operation_response(case["operation"], case)
        for name, response in self.responses.items():
            with self.subTest(wire=name):
                self.assertEqual(set(response), {"schema", "httpStatus", "body"})
                body = response["body"]
                check = self.check(response["schema"])
                check.validate(body)
                check.validate(json.loads(json.dumps(body, ensure_ascii=False, allow_nan=False)))
                if response["schema"] in ("Error", "MutationConflict"):
                    self.expect_error({"response": name}, body["code"])

    def test_init_data_fixture_inputs_are_reusable(self):
        vectors = self.exchange
        self.assertEqual(vectors["source"], "https://core.telegram.org/bots/webapps#validating-data-received-via-the-mini-app")
        self.assertIs(vectors["fixtureOnly"], True)
        self.assertEqual(len(set(vectors["testBotKeys"].values())), 2)
        pairs = {}
        check = self.check("TelegramExchangeRequest")
        for name, body in vectors["requests"].items():
            with self.subTest(input=name):
                if name == "malformed":
                    self.assertFalse(check.is_valid(body))
                    continue
                check.validate(body)
                fields = unique_object(parse_qsl(body["initData"], strict_parsing=True, errors="strict"))
                self.assertTrue(fields["query_id"].startswith("fixture-"))
                self.assertRegex(fields["hash"], r"^[0-9a-f]{64}$")
                pairs[name] = fields
        original = pairs["subscriber"]
        forged = pairs["bad-hash"]
        self.assertEqual({**forged, "hash": original["hash"]}, original)
        self.assertNotEqual(forged["hash"], original["hash"])
        self.assertNotIn("user", pairs["no-user"])
        cases = vectors["cases"]
        self.assertEqual(cases["invalid-proof"]["request"], "bad-hash")
        self.assertEqual(cases["missing-user"]["request"], "no-user")
        self.assertEqual(cases["malformed-exchange-body"]["request"], "malformed")
        valid = cases["verified-bound"]
        self.assertEqual(valid["request"], "subscriber")
        for name in ("wrong-bot", "repeated-exchange", "expired-proof"):
            self.assertEqual(cases[name]["request"], valid["request"])
        self.assertNotEqual(cases["wrong-bot"]["bot"], valid["bot"])
        self.assertEqual(cases["repeated-exchange"]["afterAcceptedCase"], "verified-bound")
        self.assertEqual(cases["repeated-exchange"]["bot"], valid["bot"])
        self.assertEqual(cases["expired-proof"]["bot"], valid["bot"])
        for name, case in cases.items():
            with self.subTest(case=name):
                self.assertIn(case["bot"], vectors["testBotKeys"])
                if case["request"] == "malformed":
                    continue
                fields = pairs[case["request"]]
                age = datetime.fromisoformat(case["now"].replace("Z", "+00:00")).timestamp() - int(fields["auth_date"])
                self.assertGreaterEqual(age, 0)
                self.assertEqual(age > vectors["freshnessWindowSeconds"], name == "expired-proof")
                if name.startswith("start-param-"):
                    self.assertEqual(fields["start_param"], f"admin_{FOREIGN_ACCOUNT}")
                if "binding" in case and case["binding"] != "unavailable":
                    binding = vectors["bindings"][case["binding"]]
                    self.assertEqual(binding["telegramUserId"], json.loads(fields["user"])["id"])
        self.assertEqual(cases["binding-unavailable"]["request"], cases["verified-unbound"]["request"])
        self.assertEqual(vectors["bindings"][cases["binding-unavailable"]["binding"]], {"state": "UNAVAILABLE"})
        self.assertEqual(vectors["bindings"][cases["verified-unbound"]["binding"]]["state"], "UNBOUND")
        self.assertEqual(vectors["bindings"][valid["binding"]]["accountId"], ACCOUNT_A)

    def assert_exchange_outcomes(self, cases):
        positive = {
            "verified-bound": SUBSCRIBER_A, "verified-unbound": GATE,
            "start-param-linked": SUBSCRIBER_A, "start-param-unbound": GATE,
        }
        negative = {
            "binding-unavailable": "UNAVAILABLE", "invalid-proof": "UNAUTHENTICATED",
            "expired-proof": "UNAUTHENTICATED", "repeated-exchange": "UNAUTHENTICATED",
            "wrong-bot": "UNAUTHENTICATED", "missing-user": "UNAUTHENTICATED",
            "malformed-exchange-body": "INVALID_SYNTAX",
        }
        self.assertEqual(set(cases), positive.keys() | negative.keys())
        for case in cases.values():
            self.assert_operation_response("exchange", case)
        for name, expected in positive.items():
            case = cases[name]
            self.assertIs(case["sessionIssued"], True, name)
            self.expect(case, 200, "TelegramExchangeResult", expected)
        for name, code in negative.items():
            case = cases[name]
            self.assertIs(case["sessionIssued"], False, name)
            self.expect_error(case, code)

    def test_every_exchange_reference_matches_exact_session_or_no_session(self):
        self.assert_exchange_outcomes(self.exchange["cases"])

    def assert_switch_outcomes(self, cases):
        for name, schema, body in (
            ("switch-own-account", "SubscriberSession", SUBSCRIBER_B),
            ("central-admin-switch", "AdminSession", CENTRAL),
            ("legacy-explicit-standalone", "AdminSession", LEGACY),
        ):
            self.expect(cases[name], 200, schema, body)

    def swapped_responses(self, cases, first, second):
        return {
            **cases,
            first: {**cases[first], "response": cases[second]["response"]},
            second: {**cases[second], "response": cases[first]["response"]},
        }

    def test_swapping_schema_valid_success_labels_is_rejected(self):
        for first, second in (("verified-bound", "verified-unbound"), ("start-param-linked", "start-param-unbound")):
            with self.subTest(pair=(first, second)), self.assertRaises(AssertionError):
                self.assert_exchange_outcomes(self.swapped_responses(self.exchange["cases"], first, second))
        with self.assertRaises(AssertionError):
            self.assert_switch_outcomes(self.swapped_responses(self.outcomes, "central-admin-switch", "legacy-explicit-standalone"))

    def test_account_admin_and_own_profile_switch_boundaries(self):
        cases = self.outcomes
        self.assert_switch_outcomes(cases)
        choices = self.expect(cases["account-choices"], 200, "AccountChoices")
        self.assertEqual(choices, {"selectedAccountId": ACCOUNT_A, "accountIds": [ACCOUNT_A, ACCOUNT_B]})
        for name, account in (("switch-own-account", ACCOUNT_B), ("switch-foreign-account", FOREIGN_ACCOUNT)):
            with self.subTest(case=name):
                self.check("AccountSwitchRequest").validate(cases[name]["body"])
                self.assertEqual(cases[name]["body"]["accountId"], account)
        self.assertNotIn(FOREIGN_ACCOUNT, choices["accountIds"])
        profile = self.expect(cases["own-profile"], 200, "SubscriberProfile")
        self.assertEqual(profile["profileId"], cases["own-profile"]["profileId"])
        self.check("SubscriberProfile/properties/profileId").validate(cases["foreign-profile"]["profileId"])
        self.assertNotEqual(cases["foreign-profile"]["profileId"], profile["profileId"])
        for name in ("switch-foreign-account", "foreign-profile", "legacy-no-central-elevation", "subscriber-not-admin", "gate-not-admin"):
            self.expect_error(cases[name], "SCOPE_DENIED")

    def test_request_gate_and_c0_session_denials(self):
        cases = self.outcomes
        for status in ("eligible", "captcha-required", "pending", "cooldown", "blocked"):
            body = {"status": status}
            if status == "cooldown":
                body["retryAt"] = "2026-12-25T10:00:00Z"
            self.expect(cases[f"gate-{status}"], 200, "RequestGateStatus", body)
        for name in ("missing-session", "expired-session", "revoked-session", "changed-binding", "gate-subject-now-bound", "stale-admin-session"):
            self.expect_error(cases[name], "UNAUTHENTICATED")
        for name in ("cross-account", "feed-not-cabinet", "local-admin-not-central", "gate-not-subscriber", "admin-not-subscriber", "gate-cross-subject"):
            self.expect_error(cases[name], "SCOPE_DENIED")
        self.expect_error(cases["gate-source-unavailable"], "UNAVAILABLE")
        c0 = {case["name"]: case["denial"] for case in load("fixtures/scopes.json")}
        self.assertCountEqual([case["c0"] for case in cases.values() if "c0" in case], (
            "cabinet-own-account", "cabinet-cross-account", "feed-bearer-not-cabinet-session", "local-admin-not-central",
        ))
        for case in cases.values():
            if "c0" in case:
                self.assertEqual(self.reply(case)["body"].get("code"), c0[case["c0"]])

    def test_t01_subscription_usage_and_route_observations(self):
        names = ("own-metadata", "own-metadata-finite", "own-metadata-disabled", "own-metadata-expired", "own-metadata-pending")
        displays = [self.expect(self.outcomes[name], 200, "SubscriberMetadata") for name in names]
        self.assertEqual(displays[0]["accountId"], ACCOUNT_A)
        self.assertEqual(len({body["accountId"] for body in displays}), len(displays))
        self.assertTrue(all(len(body["subscriptions"]) == 1 for body in displays))
        self.expect(self.outcomes["empty-metadata"], 200, "SubscriberMetadata", {
            "accountId": ACCOUNT_B, "asOf": "2026-12-24T12:04:00Z", "subscriptions": [],
        })
        subscriptions = [body["subscriptions"][0] for body in displays]
        self.assertEqual(len({s["subscriptionId"] for s in subscriptions}), len(displays))
        unlimited, finite, unknown, zero, pending = subscriptions
        self.assertEqual([s["state"] for s in subscriptions], ["ACTIVE", "ACTIVE", "DISABLED", "EXPIRED", "PENDING"])
        self.assertIsNone(unlimited["expiresAt"])
        self.assertEqual(finite["expiresAt"], "2026-12-31T12:00:00Z")
        self.assertEqual(pending["pendingDurationMs"], "86400000")
        self.assertNotIn("expiresAt", pending)
        self.assertEqual(unlimited["usage"], {"quotaBytes": None})
        self.assertEqual(finite["usage"], {"quotaBytes": "9007199254740995", "usedBytes": "9007199254740993"})
        self.assertEqual(unknown["usage"], {"quotaBytes": "100", "usedBytes": None, "reason": "SOURCE_UNAVAILABLE"})
        self.assertEqual(zero["usage"], {"quotaBytes": "0", "usedBytes": "0"})
        self.assertEqual([(s["routes"]["freshness"], s["routes"]["availableCount"], s["routes"]["publishedCount"])
                          for s in (unlimited, finite, unknown, zero, pending)],
                         [("FRESH", 1, 2), ("STALE", None, 2), ("UNKNOWN", None, None), ("FRESH", 0, 2), ("FRESH", 0, 0)])

    def test_managed_projections_reject_multiple_subscriptions(self):
        metadata = self.responses["metadata"]["body"]
        row = self.responses["users-first"]["body"]["items"][0]
        first = metadata["subscriptions"][0]
        second = {**first, "subscriptionId": "d0000000-0000-4000-8000-000000000099"}
        for dto, example in (("SubscriberMetadata", metadata), ("UserSummary", row)):
            check = self.check(dto)
            for subscriptions in ([], [first]):
                check.validate({**example, "subscriptions": subscriptions})
            with self.subTest(dto=dto):
                self.assertFalse(check.is_valid({**example, "subscriptions": [first, second]}))

    def test_managed_projections_require_exactly_one_valid_ce_expiry_form(self):
        metadata = self.responses["metadata"]["body"]
        row = self.responses["users-first"]["body"]["items"][0]
        subscription = {key: value for key, value in metadata["subscriptions"][0].items() if key != "expiresAt"}
        for dto, example in (("SubscriberMetadata", metadata), ("UserSummary", row)):
            check = self.check(dto)
            for valid in ({"expiresAt": None}, {"expiresAt": "2026-12-31T12:00:00Z"}, {"pendingDurationMs": "86400000"}):
                with self.subTest(dto=dto, valid=valid):
                    self.assertTrue(check.is_valid({**example, "subscriptions": [{**subscription, **valid}]}))
            for invalid in ({}, {"expiresAt": None, "pendingDurationMs": "1"},
                            {"expiresAt": "2026-12-31T12:00:00Z", "pendingDurationMs": "1"},
                            {"expiresAt": "2026-12-31T12:00:00+00:00"}, {"expiresAt": "2026-02-29T12:00:00Z"},
                            *({"pendingDurationMs": value} for value in ("0", "-1", "01", "1\n", 1, None))):
                with self.subTest(dto=dto, invalid=invalid):
                    self.assertFalse(check.is_valid({**example, "subscriptions": [{**subscription, **invalid}]}))

    def test_t02_pages_and_cursor_scope(self):
        cases = self.outcomes
        first_case = cases["users-page-first"]
        first = self.expect(first_case, 200, "UsersPage")
        last_case = cases["users-page-terminal"]
        last = self.expect(last_case, 200, "UsersPage")
        self.assertIsNone(first_case["cursor"])
        self.assertEqual(first["nextCursor"], last_case["cursor"])
        self.assertIsNone(last["nextCursor"])
        self.assertEqual((first["asOf"], first["revision"]), (last["asOf"], last["revision"]))
        # Both views must agree on every display case, including all CE expiry forms.
        expected = [self.reply(cases[name])["body"] for name in (
            "own-metadata", "empty-metadata", "own-metadata-finite", "own-metadata-disabled",
            "own-metadata-expired", "own-metadata-pending",
        )]
        self.assertEqual(first["items"] + last["items"], [
            {key: display[key] for key in ("accountId", "subscriptions")} for display in expected
        ])
        for case_name, boundary, code in (
            ("users-page-foreign-cursor", "authority", "SCOPE_DENIED"),
            ("users-page-query-cursor", "query", "INVALID_SYNTAX"),
            ("users-page-wire-cursor", "wireVersion", "INVALID_SYNTAX"),
        ):
            with self.subTest(case=case_name):
                case = cases[case_name]
                self.assertEqual(case["cursor"], last_case["cursor"])
                self.assertEqual({key for key in ("authority", "query", "wireVersion") if case[key] != last_case[key]}, {boundary})
                self.expect_error(case, code)
        for key in ("authority", "query", "wireVersion"):
            self.assertEqual(first_case[key], last_case[key])
        requests = self.expect(cases["requests-page-terminal"], 200, "RequestsPage")
        self.assertIsNone(requests["nextCursor"])
        self.assertEqual(requests["items"][0]["status"], "PENDING")
        self.assertEqual(requests["items"][0]["requestId"], self.decisions["approve"]["requestId"])
        self.expect_error(cases["finance-not-support-users"], "SCOPE_DENIED")

    def test_t02_cursor_cannot_cross_endpoint_with_same_scope_query_and_version(self):
        terminal = self.outcomes["users-page-terminal"]
        self.assertIn("requests-page-users-cursor", self.outcomes)
        cross = self.outcomes["requests-page-users-cursor"]
        requests = self.outcomes["requests-page-terminal"]
        self.assertEqual((terminal["operation"], cross["operation"]), ("usersPage", "requestsPage"))
        self.assertEqual(requests["operation"], cross["operation"])
        self.assertIsNone(requests["cursor"])
        for key in ("authority", "query", "wireVersion", "cursor"):
            self.assertEqual(terminal[key], cross[key])
            if key != "cursor":
                self.assertEqual(requests[key], cross[key])
        self.assertEqual(cross["cursor"], self.reply(self.outcomes["users-page-first"])["body"]["nextCursor"])
        self.expect_error(cross, "INVALID_SYNTAX")

    def test_t02_operation_outcomes_replay_stale_and_redaction(self):
        cases = self.outcomes
        approve, replay = (cases[name] for name in ("request-approve-pending", "request-approve-replay"))
        pending = self.expect(approve, 202, "RequestOperationResult")
        self.expect(replay, 202, "RequestOperationResult", pending)
        self.assertEqual((pending["status"], pending["effect"]), ("PENDING", "PENDING"))
        self.assertEqual((approve["request"], replay["request"]), ("approve", "approve"))
        approved_input = self.decisions[approve["request"]]
        self.assertEqual(approved_input["headers"]["If-Match"], approve["currentETag"])
        self.assertNotEqual(approve["currentETag"], replay["currentETag"])
        partial = self.expect(cases["request-approve-partial"], 200, "RequestOperationResult")
        self.assertEqual(partial, {**pending, "status": "FAILED", "effect": "PARTIAL"})
        self.assertEqual(cases["request-approve-partial"]["operationId"], pending["operationId"])
        complete = self.expect(cases["request-reject-complete"], 200, "RequestOperationResult")
        self.assertEqual((complete["status"], complete["effect"]), ("SUCCEEDED", "COMPLETE"))
        self.assertNotEqual(complete["operationId"], pending["operationId"])
        stale = self.decisions[cases["request-stale"]["request"]]
        conflict = self.decisions[cases["request-idempotency-conflict"]["request"]]
        self.assertEqual(stale["requestId"], conflict["requestId"])
        self.assertEqual(stale["requestId"], approved_input["requestId"])
        self.assertEqual(stale["body"], approved_input["body"])
        self.assertNotEqual(stale["headers"]["Idempotency-Key"], approved_input["headers"]["Idempotency-Key"])
        self.assertNotEqual(stale["headers"]["If-Match"], cases["request-stale"]["currentETag"])
        self.assertEqual(conflict["headers"], approved_input["headers"])
        self.assertNotEqual(conflict["body"], approved_input["body"])
        self.expect_error(cases["request-stale"], "STALE_REVISION")
        self.expect_error(cases["request-idempotency-conflict"], "IDEMPOTENCY_CONFLICT")
        for name in ("request-replay-denied", "request-csrf-denied", "request-operation-denied"):
            self.expect_error(cases[name], "SCOPE_DENIED")
        self.assertEqual(cases["request-replay-denied"]["request"], approve["request"])
        self.assertNotEqual(cases["request-replay-denied"]["authority"], approve["authority"])
        self.assertEqual(cases["request-operation-denied"]["operationId"], pending["operationId"])
        for decision in self.decisions.values():
            for field, dto in (("requestId", "RequestId"), ("headers", "ExistingMutationHeaders"), ("body", "RequestDecision")):
                self.check(dto).validate(decision[field])

    def test_fc_current_reference_and_independent_finance_grants(self):
        fc = self.finance
        self.assertEqual(fc["reviewedSource"], "306cb116")
        self.assertEqual(fc["currentDefinition"],
                         "https://schemas.sane-3x-ui.invalid/fleet/contracts/v1/fc/finance.schema.json#/$defs/CurrentFinance")
        self.assertEqual(fc["fcWireFixtures"], "fleet/contracts/v1/fc/fixtures/wire.json")
        current = fc["currentCases"]
        self.assertEqual({name: row["fcWire"] for name, row in current.items() if "fcWire" in row},
                         {"linked-published": "underfunded", "linked-missing": "unpublished"})
        for name in ("linked-published", "linked-missing"):
            self.assertEqual(current[name]["authority"], "linked-subscriber")
            self.assertNotIn("body", current[name])
            self.assertNotIn("response", current[name])
        for name in ("page-bearer-not-cabinet", "unbound-not-linked", "support-not-subscriber"):
            self.expect_error(current[name], "SCOPE_DENIED")
        self.expect_error(current["anonymous"], "UNAUTHENTICATED")
        self.assertCountEqual(fc["privateActions"], ("ledger", "audit", "draft", "edit", "preview", "publish", "unpublish"))
        granted = {"explicit-ledger-and-preview-grants": ["ledger", "preview"],
                   "explicit-publication-grants": ["publish", "unpublish"], "explicit-audit-grant": ["audit"]}
        self.assertCountEqual(fc["privateCases"], [*granted, "linked-subscriber", "support-only", "page-bearer-only",
                                                   "legacy-mapped-standalone", "central-role-without-finance-grant"])
        for name, case in fc["privateCases"].items():
            self.assertCountEqual(case["ownerAuthorized"], granted.get(name, []))
            self.expect_error({"response": case["otherActionsResponse"]}, "SCOPE_DENIED")

    def test_fc_explicit_draft_and_edit_denials(self):
        self.assertIn("draftEditDenials", self.finance)
        cases = self.finance["draftEditDenials"]
        self.assertCountEqual([(case["authority"], case["action"]) for case in cases],
                              [(role, action) for role in ("linked-subscriber", "support-only") for action in ("draft", "edit")])
        for case in cases:
            self.assertNotIn(case["action"], self.finance["privateCases"][case["authority"]]["ownerAuthorized"])
            self.expect_error(case, "SCOPE_DENIED")

    def test_closed_wire_and_no_secret_or_leakage_fields(self):
        metadata = self.responses["metadata"]["body"]
        subscription = metadata["subscriptions"][0]
        route_stale = self.responses["metadata-finite"]["body"]["subscriptions"][0]["routes"]
        route_unknown = self.responses["metadata-disabled"]["body"]["subscriptions"][0]["routes"]
        profile = self.responses["owned-profile"]["body"]
        user_page = self.responses["users-first"]["body"]
        pending_operation = self.responses["operation-pending"]["body"]
        negatives = {
            "TelegramExchangeRequest": [{}, {"initData": ""}, {"initData": {"user": "untrusted"}},
                                        {"initData": "fixture", "role": "operator"}, {"initData": "fixture", "initDataUnsafe": {}},
                                        {"initData": "fixture", "start_param": "admin"}, {"initData": "fixture", "accountId": ACCOUNT_A}],
            "TelegramExchangeResult": [CENTRAL, {**GATE, "accountId": ACCOUNT_A}, {**SUBSCRIBER_A, "role": "operator"},
                                       {**SUBSCRIBER_A, "sessionToken": "fixture-only"}, {**SUBSCRIBER_A, "expiresAt": None},
                                       {**SUBSCRIBER_A, "expiresAt": "2026-02-29T12:00:00Z"}],
            "AdminSession": [SUBSCRIBER_A, GATE, {**CENTRAL, "role": "finance-editor"}, {**CENTRAL, "scope": "public"}],
            "AccountSwitchRequest": [{"accountId": ACCOUNT_B, "role": "operator"}],
            "RequestGateStatus": [{"status": "cooldown"}, {"status": "pending", "retryAt": "2026-12-25T10:00:00Z"}],
            "SubscriberMetadata": [{**metadata, field: "fixture-only"} for field in ("subId", "subscriptionUrl", "telegramId", "finance", "feed")],
            "SubscriptionSummary": [{**subscription, "subscriptionId": "fixture-public-bearer"},
                                    {**subscription, "state": "unknown"}, {**subscription, "privateKey": "fixture-only"}],
            "SubscriberProfile": [{**profile, field: "fixture-only"} for field in ("config", "ticket", "peerKey", "endpoint", "feedUrl")],
            "UsageSummary": [{"quotaBytes": None, "usedBytes": "0"}, {"quotaBytes": 1, "usedBytes": "0"},
                             {"quotaBytes": "100", "usedBytes": None}, {"quotaBytes": "100", "usedBytes": 0}],
            "RouteSummary": [{**route_stale, "availableCount": 0}, {**route_unknown, "publishedCount": 0},
                             {**subscription["routes"], "publishedCount": -1}],
            "UsersPage": [{**user_page, "items": [self.responses["requests-last"]["body"]["items"][0]]},
                          {**user_page, "revision": 9}, {**user_page, "cursorAuthority": "fixture-only"},
                          {key: value for key, value in user_page.items() if key != "nextCursor"}],
            "ExistingMutationHeaders": [{**self.decisions["approve"]["headers"], "If-Match": '\"2\"'},
                                        {"Idempotency-Key": self.decisions["approve"]["headers"]["Idempotency-Key"]}],
            "RequestOperationResult": [{**pending_operation, "effect": "COMPLETE"}, {**pending_operation, "status": "DENIED"}],
        }
        for name in ("unauthenticated", "denied", "stale", "idempotency-conflict", "unavailable"):
            response = self.responses[name]
            body = response["body"]
            negatives.setdefault(response["schema"], []).extend(({**body, "currentRevision": "2"},
                {**body, "operationId": pending_operation["operationId"]}, {**body, "accountId": ACCOUNT_A},
                {**body, "fieldErrors": []}, {**body, "retryable": not body["retryable"]}))
        for dto, bodies in negatives.items():
            for i, body in enumerate(bodies):
                with self.subTest(dto=dto, case=i):
                    self.assertFalse(self.check(dto).is_valid(body))
