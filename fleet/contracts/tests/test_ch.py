"""Offline conformance vectors for the E00 / CH draft (not an adapter)."""

import unittest

from jsonschema import Draft202012Validator, RefResolver

from test_c0 import FORMATS, V1, canonical, load, reject_remote_schema, strict_json


def ch_validator(schema, definition):
    dependencies = [load(path) for path in (
        "common.schema.json", "ct/agent.schema.json", "ct/topology.schema.json",
    )]
    return Draft202012Validator(
        {"$ref": f"{schema['$id']}#/$defs/{definition}"},
        resolver=RefResolver.from_schema(
            schema,
            store={item["$id"]: item for item in dependencies},
            handlers={"http": reject_remote_schema, "https": reject_remote_schema},
        ),
        format_checker=FORMATS,
    )


class CHWireTests(unittest.TestCase):
    def test_health_wire_golden(self):
        self.check_wire("HealthPage", "health")

    def test_effective_route_required_for_active_edge_and_observations(self):
        check = ch_validator(load("ch/ch.schema.json"), "HealthSummary")
        bundle = load("ch/fixtures/effective-health.json")
        self.assertEqual("1.0.0", bundle["contractVersion"])
        base = bundle["withoutEffectiveRevision"]
        check.validate(base)
        check.validate(bundle["withEffectiveRevision"])
        for case in bundle["oneFieldPoisons"]:
            with self.subTest(case=case["name"]):
                # The replacement is otherwise valid in isolation, including its value/time pair.
                row = {**base, case["field"]: case["value"]}
                check.validate({**row, "effectiveRevision": "7"})
                errors = list(check.iter_errors(row))
                self.assertIn(case["errorPath"], [list(error.absolute_path) for error in errors])

    def test_capability_offer_wire_golden(self):
        self.check_wire("CapabilityOffer", "capability")

    def test_ct_owns_the_capability_offer_definition(self):
        schema = load("ch/ch.schema.json")
        self.assertEqual(
            schema["$defs"]["CapabilityOffer"],
            {"$ref": "../ct/agent.schema.json#/$defs/CapabilityOffer"},
        )

    def test_selected_protocol_is_c0_not_monitor_contract(self):
        self.check_wire("SelectedProtocol", "selected-protocol")

    def test_assigned_heartbeat_does_not_assert_route_health(self):
        self.check_wire("HeartbeatTelemetry", "heartbeat")

    def test_heartbeat_request_shapes_are_closed(self):
        ch = load("ch/ch.schema.json")
        bundle = load("ch/fixtures/heartbeat-requests.json")
        self.assertEqual("1.0.0", bundle["contractVersion"])
        pending, assigned = "PendingHeartbeatRequest", "AssignedHeartbeatRequest"
        self.assertIn(pending, ch["$defs"])
        self.assertIn(assigned, ch["$defs"])
        checks = {name: ch_validator(ch, name) for name in (pending, assigned)}
        valid = {name: strict_json(case["wire"]) for name, case in bundle["valid"].items()}
        self.assertEqual(set(valid), set(checks))
        for name, request in valid.items():
            checks[name].validate(request)
            self.assertEqual(canonical(request), bundle["valid"][name]["wire"])
            for field in request:
                with self.subTest(schema=name, missing=field):
                    self.assertFalse(checks[name].is_valid({k: v for k, v in request.items() if k != field}))
        self.assertFalse(checks[pending].is_valid(valid[assigned]))
        self.assertFalse(checks[assigned].is_valid(valid[pending]))
        for case in bundle["invalid"]:
            with self.subTest(case=case["name"]):
                name = case["schema"]
                request = {**valid[name], case["field"]: case["value"]}
                self.assertFalse(checks[name].is_valid(request), canonical(request))

    def test_shared_offer_roundtrip_from_ct_enrollment_to_ch_heartbeat(self):
        ct = load("ct/agent.schema.json")
        ch = load("ch/ch.schema.json")
        enroll = ch_validator(ct, "EnrollRequest")
        offers = {case["name"]: case for case in load("ch/fixtures/capability.json")["cases"]}
        shared = load("ch/fixtures/heartbeat-requests.json")["valid"]
        for name, case in shared.items():
            with self.subTest(schema=name):
                heartbeat = strict_json(case["wire"])
                offer = offers[case["offerCase"]]
                self.assertNotIn("reject", offer)
                request = strict_json(canonical({
                    "nodeId": heartbeat["nodeId"],
                    "inviteToken": "fixture-only-not-a-credential",
                    "csr": "fixture CSR placeholder",
                    "offer": strict_json(offer["wire"]),
                }))
                enroll.validate(request)
                serialized = canonical(request["offer"])
                self.assertEqual(serialized, canonical(heartbeat["offer"]))
                heartbeat["offer"] = strict_json(serialized)
                ch_validator(ch, name).validate(heartbeat)
                self.assertEqual(canonical(heartbeat), case["wire"])

    def check_wire(self, definition, fixture):
        self.assertTrue((V1 / "ch/ch.schema.json").is_file(), "CH catalog is missing")
        schema = load("ch/ch.schema.json")
        self.assertIn(definition, schema["$defs"])
        Draft202012Validator.check_schema(schema)
        self.assertFalse(Draft202012Validator(schema).is_valid({}))
        self.assertTrue(schema["$id"].endswith("/v1/ch/ch.schema.json"))
        check = ch_validator(schema, definition)
        bundle = load(f"ch/fixtures/{fixture}.json")
        self.assertEqual(bundle["contractVersion"], "1.0.0")
        self.assertEqual(bundle["schema"], definition)
        seen = set()
        for case in bundle["cases"]:
            with self.subTest(case=case["name"]):
                self.assertNotIn(case["name"], seen)
                seen.add(case["name"])
                if case.get("reject") == "json":
                    with self.assertRaises(ValueError):
                        strict_json(case["wire"].encode("utf-8"))
                    continue
                instance = strict_json(case["wire"].encode("utf-8"))
                if case.get("reject") == "schema":
                    self.assertFalse(check.is_valid(instance), f"accepted invalid wire: {case['wire']}")
                    continue
                if "reject" in case:
                    errors = list(check.iter_errors(instance))
                    self.assertIn(
                        (case["reject"], case["path"]),
                        [(error.validator, list(error.absolute_path)) for error in errors],
                    )
                    continue
                check.validate(instance)
                self.assertEqual(canonical(instance), case["wire"])
        self.assertTrue(any("reject" in case for case in bundle["cases"]))
        self.assertTrue(any("reject" not in case for case in bundle["cases"]))


def time_key(timestamp):
    # C0 UTC timestamps sort by seconds, then by exactly nine fractional digits.
    seconds, _, fraction = timestamp.removesuffix("Z").partition(".")
    return seconds, fraction.ljust(9, "0")


def same_binding(keys, trusted, requested):
    return all(key in trusted and key in requested and trusted[key] is not None
               and trusted[key] == requested[key] for key in keys)


class CHBoundaryTests(unittest.TestCase):
    def vector_bundle(self, name):
        path = f"ch/fixtures/{name}.json"
        self.assertTrue((V1 / path).is_file(), f"missing CH {name} vectors")
        bundle = load(path)
        self.assertEqual("1.0.0", bundle["contractVersion"])
        names = [case["name"] for case in bundle["cases"]]
        self.assertTrue(names)
        self.assertEqual(len(names), len(set(names)))
        return bundle

    def test_scoped_read_and_agent_authority(self):
        scope_rules = load("scope-boundaries.json")
        errors = load("errors.json")
        for case in self.vector_bundle("scope")["cases"]:
            with self.subTest(case=case["name"]):
                authority = case["authority"]
                rule = scope_rules[case["action"]]["allow"].get(authority)
                trusted, requested = case["bound"], case["target"]
                if authority == "unauthenticated":
                    code = "UNAUTHENTICATED"
                elif not rule or not same_binding(rule.get("match", []), trusted, requested):
                    code = "SCOPE_DENIED"
                elif any(trusted.get(key) is not True for key in rule.get("verified", [])):
                    code = "SCOPE_DENIED"
                elif not same_binding(rule.get("fence", []), trusted, requested):
                    code = "STALE_REVISION"
                else:
                    code = None
                self.assertEqual(case["code"], code)
                self.assertEqual(case["httpStatus"], errors.get(code))

    def test_heartbeat_request_binding_against_trusted_current_assignment(self):
        scope_rules = load("scope-boundaries.json")
        errors = load("errors.json")
        ch = load("ch/ch.schema.json")
        valid = load("ch/fixtures/heartbeat-requests.json")["valid"]
        bundle = self.vector_bundle("heartbeat-binding")
        for case in bundle["cases"]:
            with self.subTest(case=case["name"]):
                context = bundle["contexts"][case["context"]]
                authority = case.get("authority", context["authority"])
                action = context["action"]
                bound = {**context["credentialBinding"], **case.get("credentialChanges", {})}
                current = {**context["currentBinding"], **case.get("currentChanges", {})}
                name = context["schema"]
                request = {**strict_json(valid[name]["wire"]), **case.get("requestChanges", {})}
                ch_validator(ch, name).validate(request)  # Shape alone never confers authority.
                rule = scope_rules[action]["allow"].get(authority)
                if authority == "unauthenticated":
                    code = "UNAUTHENTICATED"
                elif not rule or not all(
                    same_binding(rule.get("match", []), side, current) for side in (bound, request)
                ):
                    code = "SCOPE_DENIED"
                elif not all(
                    same_binding(rule.get("fence", []), side, current) for side in (bound, request)
                ):
                    code = "STALE_REVISION"
                else:
                    code = None
                self.assertEqual(case["code"], code)
                self.assertEqual(case["httpStatus"], errors.get(code))

    def test_negotiation_vectors(self):
        supported = load("common.schema.json")["$defs"]["ProtocolVersion"]["const"]
        errors = load("errors.json")
        check_offer = ch_validator(load("ch/ch.schema.json"), "CapabilityOffer")
        for case in self.vector_bundle("negotiation")["cases"]:
            with self.subTest(case=case["name"]):
                check_offer.validate(case["offer"])
                if not case["authorized"]:
                    selected, code = None, "SCOPE_DENIED"
                elif supported not in case["offer"]["protocolVersions"]:
                    selected, code = None, "UNSUPPORTED_PROTOCOL"
                elif not (
                    set(case["requiredCapabilities"]).issubset(case["offer"]["capabilities"])
                    and set(case["requiredProtocols"]).issubset(case["offer"]["protocols"])
                ):
                    selected, code = supported, "ROLE_CAPABILITY_REQUIRED"
                else:
                    selected, code = supported, None
                self.assertEqual(case["protocolVersion"], selected)
                self.assertEqual(case["code"], code)
                self.assertEqual(case["httpStatus"], errors.get(code))

    def test_authoritative_evidence_is_scoped_to_chain_and_effective_revision(self):
        bundle = self.vector_bundle("evidence")
        as_of, cutoff = time_key(bundle["asOf"]), time_key(bundle["freshFrom"])
        for case in bundle["cases"]:
            with self.subTest(case=case["name"]):
                samples = [bundle["sources"][name] for name in case["evidence"]]
                matching = [
                    sample for sample in samples
                    if sample["chainId"] == case["chainId"]
                    and case["effectiveRevision"] is not None
                    and sample["effectiveRevision"] == case["effectiveRevision"]
                    and sample["kind"] == "SERVICE_ROUTE"
                ]
                last = max(
                    (sample for sample in matching if sample["trusted"]
                     and time_key(sample["observedAt"]) <= as_of),
                    key=lambda sample: time_key(sample["observedAt"]), default=None,
                )
                observed_at = last["observedAt"] if last else None
                if not case["monitorAvailable"]:
                    status, reason = ("STALE" if last else "UNKNOWN"), "MONITOR_UNAVAILABLE"
                elif not last:
                    status, reason = "UNKNOWN", ("UNTRUSTED_SAMPLE" if matching else "NO_SAMPLE")
                elif time_key(observed_at) < cutoff:
                    status, reason = "STALE", "STALE_SAMPLE"
                else:
                    status, reason = last["health"], last["reason"]
                self.assertEqual(
                    case["expected"], {"health": status, "reason": reason, "observedAt": observed_at}
                )
