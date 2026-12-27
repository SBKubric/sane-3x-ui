"""CF offline conformance; fixture predicates, not a feed or authorization engine."""

from copy import deepcopy
from datetime import timedelta
from pathlib import Path
import unittest
from urllib.parse import urldefrag, urljoin

from jsonschema import Draft202012Validator

from test_c0 import canonical, load, strict_json
from test_ce import allows_profile, catalog_store, instant, references, validator, wire
from test_ct import PROFILE_DESCRIPTOR, negotiate, offer_from, selection_matches_offer


CF = Path(__file__).resolve().parents[1] / "v1" / "cf"
SCOPE_FIELDS = ("subscriptionId", "chainId", "protocol", "role")
FENCE_FIELDS = {
    "assignmentId": "scopeId", "assignmentGeneration": "appliedGeneration",
    "agentIncarnation": "agentIncarnation", "operationId": "operationId", "desiredRevision": "desiredRevision",
    "documentRevision": "documentRevision", "topologyRevision": "topologyRevision",
    "profileGeneration": "appliedProfileGeneration",
}
PROTOCOLS_BY_ACTION = {"VLESS_LINK": ("VLESS",), "TUNNEL_CONFIG": ("AWG", "WG")}


def fixture(name):
    return strict_json((CF / name).read_bytes())


def golden(bundle, name):
    return strict_json(next(case["wire"] for case in bundle["cases"] if case["name"] == name))


def overlay(base, changes):
    return base | {k: (overlay(base[k], v) if isinstance(base.get(k), dict) and isinstance(v, dict) else v)
                   for k, v in changes.items()}


def utc(value):
    seconds, _, fraction = value[:-1].partition(".")
    return instant(seconds + "Z"), fraction.ljust(9, "0")


def reference_error(config_ref, current, bindings):
    binding = bindings.get(config_ref)
    if binding is None or binding["scope"] != current["scope"]:
        return "SCOPE_DENIED"
    if config_ref != current["configRef"] or binding["fence"] != current["fence"]:
        return "STALE_REVISION"
    return None


def verified_path(ack, path, now):
    probe = path["probe"]
    return (probe is not None and path["ingress"] == "VERIFIED_PUBLIC_EDGE"
            and path["effectiveRevision"] == path["publishedRevision"]
            and probe["ack"] == ack and probe["publicEntryRef"] == path["publicEntryRef"]
            and probe["publishedRevision"] == path["publishedRevision"]
            and utc(ack["verifiedAt"]) <= utc(probe["observedAt"]) <= utc(now) < utc(probe["validUntil"]))


def ct_handoff(offer_defaults, policy, producer_assignment):
    """Produce trusted test authority from CT once, separately from any ACK body."""
    offer = offer_from({"offerOverrides": offer_defaults | policy.get("offerOverrides", {})})
    # Bind the actual CT inputs before negotiation. Assignment identity comes from the producer;
    # role and status come from CT policy, not from the assignment later authenticated by CF.
    negotiated_for = deepcopy(producer_assignment or {}) | {
        "role": policy["role"], "status": policy.get("assignmentStatus"),
    }
    decision = negotiate(
        offer, negotiated_for["role"], assignment_status=negotiated_for["status"],
        descriptor_supported=policy.get("descriptorSupported", False),
        descriptor_enabled=policy.get("descriptorEnabled", False),
    )
    return {"offer": offer, "decision": decision, "selection": deepcopy(decision) if "code" not in decision else None,
            "negotiatedFor": negotiated_for}


def ack_decision(body, authority, bindings, checks):
    ctx, current, issued = (authority[k] for k in ("context", "current", "issued"))
    if not ctx["authenticated"]:
        return "UNAUTHENTICATED"
    assignment = ctx.get("assignment")  # Authenticated current assignment, not planned role or issued intent.
    if not assignment or assignment.get("status") != "ASSIGNED" or assignment.get("role") != "REAL":
        return "SCOPE_DENIED"
    fence = current["fence"]
    if (any(assignment.get(k) != fence[k] for k in ("nodeId", "assignmentId"))
            or assignment.get("chainId") != current["scope"]["chainId"]):
        return "SCOPE_DENIED"
    trusted = authority["ct"]
    if trusted.get("negotiatedFor") != assignment:
        return "SCOPE_DENIED"  # A genuine selection for other CT inputs cannot authorize either variant.
    decision, selection = trusted["decision"], trusted["selection"]
    if "code" in decision:
        return decision["code"]  # Neither ACK schema is consulted after a negotiation error.
    if (not isinstance(selection, dict) or not selection_matches_offer(trusted["offer"], selection)
            or selection != decision):
        return "SCOPE_DENIED"
    check = checks[PROFILE_DESCRIPTOR if PROFILE_DESCRIPTOR in selection["capabilities"] else "base"]
    if not check.is_valid(body):
        return "INVALID_SYNTAX"
    descriptor = body.get("profileDescriptor")
    operation = authority["operationTargets"].get(body["operationId"])
    if (any(body[k] != issued[k] for k in ("chainId", "subscriptionId", "profileId", "scopeId"))
            or any(body[k] != current["scope"][k] for k in ("chainId", "subscriptionId", "profileId"))
            or body["scopeId"] != current["fence"]["assignmentId"]
            or authority["entitlement"]["subscriptionId"] != body["subscriptionId"]
            or operation is None or operation["scope"] != current["scope"]
            or operation["assignmentId"] != assignment["assignmentId"]
            or (descriptor and descriptor["scope"] != current["scope"])):
        return "SCOPE_DENIED"
    ref_error = reference_error(descriptor["configRef"], current, bindings) if descriptor else None
    if ref_error == "SCOPE_DENIED":
        return ref_error  # Foreign or unknown refs never receive a temporal or fence diagnostic.
    if (current["kind"] == "TOMBSTONE" and body["effectiveAccess"] == "ALLOW"
            or any(assignment.get(k) != fence[k] for k in ("assignmentGeneration", "agentIncarnation"))
            or any(body[k] != v for k, v in issued.items() if k != "effectiveAccess")
            or any(body[field] != fence[k] for k, field in FENCE_FIELDS.items())
            or current["access"] != issued["effectiveAccess"]
            or fence["revocationRevision"] != authority["issuedRevocationRevision"]
            or fence["entitlementRevision"] != authority["entitlement"]["entitlementRevision"]):
        return "STALE_REVISION"
    if (not ctx["localOutcomeVerified"] or body["effectiveAccess"] != current["access"]
            or (body["effectiveAccess"] == "ALLOW" and not allows_profile(authority["entitlement"], ctx["now"]))):
        return "CONFLICT"
    if ctx["now"] is None or not (
        utc(authority["issuedAt"]) <= utc(body["verifiedAt"]) <= utc(ctx["now"]) < utc(authority["ackValidUntil"])
    ):
        return "STALE_REVISION"
    if descriptor is None:
        return "ACK_ONLY"
    if ref_error:
        return ref_error
    accepted = {"scope": descriptor["scope"], "fence": fence, "configRef": descriptor["configRef"],
                "verifiedAt": body["verifiedAt"], "runtimeDigest": body["runtimeDigest"]}
    return "PUBLICATION_ELIGIBLE" if verified_path(accepted, authority["path"], ctx["now"]) else "ACCEPT_ACK_ONLY"


def ambiguous(entries):
    ids = [e["scope"]["profileId"] for e in entries]
    scopes = [tuple(e["scope"][k] for k in SCOPE_FIELDS) for e in entries]
    refs = [e["descriptor"]["configRef"] for e in entries if "descriptor" in e]
    return any(len(set(keys)) != len(keys) for keys in (ids, scopes, refs))


def eligible_entry(entry, evidence, entitlement, bindings, now):
    if (entry["availability"] != "AVAILABLE" or evidence["availability"] != "AVAILABLE"
            or entry["scope"] != evidence["scope"] or evidence["kind"] == "TOMBSTONE"
            or evidence["access"] != "ALLOW" or evidence["fence"]["entitlementRevision"]
            != entitlement["entitlementRevision"]):
        return False
    descriptor, accepted, path = entry["descriptor"], evidence["acceptedAck"], evidence["path"]
    return (accepted is not None and descriptor["scope"] == entry["scope"] == accepted["scope"]
            and descriptor["configRef"] == accepted["configRef"] and accepted["fence"] == evidence["fence"]
            and reference_error(descriptor["configRef"], evidence, bindings) is None
            and entry["publishedRevision"] == path["publishedRevision"]
            and entry["publicEntryRef"] == path["publicEntryRef"] and verified_path(accepted, path, now))


def select_entries(snapshot, state, bindings, selector=None):
    """One read/delivery oracle; callers pass fresh fixture authority, never a prior selection."""
    ctx, owner, caller, profiles = (state[k] for k in ("context", "owner", "caller", "profiles"))
    if not caller["credentialCurrent"]:
        return {"error": "UNAUTHENTICATED"}
    if selector is None and caller["kind"] != "FEED_BEARER":
        return {"error": "SCOPE_DENIED"}
    if selector is not None and (caller["kind"] != "LINKED_SUBSCRIBER" or not caller["privateDelivery"]
                                 or selector["subscriptionId"] != caller["subscriptionId"]):
        return {"error": "SCOPE_DENIED"}
    if (not ctx["sourceTrusted"] or ctx["now"] is None
            or owner["authorityWatermark"] != ctx["currentAuthorityWatermark"]):
        return {"error": "UNTRUSTED_SNAPSHOT"}
    if (owner["accountId"], owner["subscriptionId"]) != (caller["accountId"], caller["subscriptionId"]):
        return {"error": "SCOPE_DENIED"}
    entitlement, now = owner["entitlement"], ctx["now"]
    if entitlement["subscriptionId"] != owner["subscriptionId"]:
        return {"error": "UNTRUSTED_SNAPSHOT"}
    if not allows_profile(entitlement, now):
        return {"error": "SCOPE_DENIED"}
    if (any(snapshot[k] != owner[k] for k in ("subscriptionId", "revision", "header", "asOf", "validUntil"))
            or any(snapshot["header"].get(k) != entitlement.get(k)
                   for k in ("quotaBytes", "expiresAt", "pendingDurationMs"))
            or (selector is None and caller["bearerRevision"] != owner["bearerRevision"])):
        return {"error": "UNTRUSTED_SNAPSHOT"}
    as_of, cutoff = utc(snapshot["asOf"]), utc(snapshot["validUntil"])
    if not ctx["writerOnline"]:
        cutoff = min(cutoff, (as_of[0] + timedelta(minutes=30), as_of[1]))
        if not ctx["offlineEntitlementConfirmed"] or "pendingDurationMs" in entitlement:
            return {"error": "UNTRUSTED_SNAPSHOT"}
    if not as_of <= utc(now) < cutoff or ambiguous(snapshot["entries"]):
        return {"error": "UNTRUSTED_SNAPSHOT"}
    protocol = ctx["protocols"]
    exact_id = selector.get("profileId") if selector else None
    if exact_id is not None:
        protocol = PROTOCOLS_BY_ACTION[selector["kind"]]
    by_id = {p["scope"]["profileId"]: (label, p) for label, p in profiles.items()}
    if exact_id is not None:
        requested = by_id.get(exact_id)
        if (requested is None or requested[1]["scope"]["subscriptionId"] != owner["subscriptionId"]
                or requested[1]["scope"]["protocol"] not in protocol):
            return {"error": "SCOPE_DENIED"}
    found = []
    for entry in snapshot["entries"]:
        scope = entry["scope"]
        if (scope["subscriptionId"] != owner["subscriptionId"] or scope["protocol"] not in protocol
                or (exact_id is not None and scope["profileId"] != exact_id)):
            continue
        resolved = by_id.get(scope["profileId"])
        if resolved is None:
            continue
        label, evidence = resolved
        if ((ctx["country"] is None or ctx["country"] == evidence["verifiedCountry"])
                and eligible_entry(entry, evidence, entitlement, bindings, now)):
            found.append(label)
    return {"headers": [snapshot["header"]], "entries": found} if found else {"error": "UNAVAILABLE"}


class CFTests(unittest.TestCase):
    def test_versioned_offline_closed_catalog(self):
        self.assertTrue((CF / "feed.schema.json").is_file(), "CF catalog not yet drafted")
        schema = fixture("feed.schema.json")
        self.assertEqual(schema["$id"],
                         "https://schemas.sane-3x-ui.invalid/fleet/contracts/v1/cf/feed.schema.json")
        Draft202012Validator.check_schema(schema)
        self.assertFalse(Draft202012Validator(schema).is_valid({}))
        store = catalog_store() | {schema["$id"]: schema}
        for ref in references(schema):
            uri, fragment = urldefrag(urljoin(schema["$id"], ref))
            self.assertTrue(fragment.startswith("/$defs/"), ref)
            self.assertIn(fragment.split("/")[2], store[uri]["$defs"], ref)

    def test_golden_wire_and_negative_mutations(self):
        schema = fixture("feed.schema.json")
        bundle = fixture("wire.golden.json")
        store = catalog_store() | {schema["$id"]: schema}
        self.assertEqual(bundle["contractVersion"], "1.0.0")
        self.assertCountEqual([c["name"] for c in bundle["cases"]],
                              {c["name"] for c in bundle["cases"]})
        covered = set()
        for case in bundle["cases"]:
            with self.subTest(case=case["name"]):
                check = validator(schema, case["schema"], store)
                value = strict_json(case["wire"])
                self.assertEqual(canonical(value), case["wire"])
                check.validate(value)
                covered.add(case["schema"])
                for negative in case.get("reject", []):
                    with self.subTest(reject=negative["name"]):
                        bad = deepcopy(value)
                        target = bad
                        for segment in negative.get("at", []):
                            target = target[segment]
                        for k in negative.get("remove", []):
                            del target[k]
                        target.update(negative.get("set", {}))
                        self.assertFalse(check.is_valid(bad), negative["name"])
        self.assertEqual(covered, {"ProtectedDescriptor", "DescriptorProfileAck",
                                   "FeedSnapshot", "CabinetDeliverySelector"})

    def test_ack_only_extends_ce_composition_and_never_opens_base_dtos(self):
        schema = fixture("feed.schema.json")
        store = catalog_store() | {schema["$id"]: schema}
        ce, ct = (load(p) for p in ("ce/entitlement.schema.json", "ct/agent.schema.json"))
        ce_check = validator(ce, "ProfileAck", store)
        ct_check = validator(ct, "TopologyAck", store)
        cf_check = validator(schema, "DescriptorProfileAck", store)
        ack = wire("entitlement", "real-profile-ack")
        descriptor = golden(fixture("wire.golden.json"), "protected-descriptor")
        extended = golden(fixture("wire.golden.json"), "extended-allow-ack")
        self.assertEqual(extended, ack | {"profileDescriptor": descriptor})
        core = {k: ack[k] for k in ct["$defs"]["AckCore"]["required"]}
        ct_check.validate(core)
        self.assertFalse(ct_check.is_valid(core | {"profileDescriptor": descriptor}))
        self.assertFalse(ct_check.is_valid(extended))
        for base in (ack, ack | {"effectiveAccess": "DENY"}):
            ce_check.validate(base)
            cf_check.validate(base)
            self.assertFalse(ce_check.is_valid(base | {"profileDescriptor": descriptor}))
        self.assertFalse(cf_check.is_valid(core | {"profileDescriptor": descriptor}))

    def ack_inputs(self):
        scenarios = fixture("scenarios.golden.json")
        self.assertEqual(scenarios["contractVersion"], "1.0.0")
        body = golden(fixture("wire.golden.json"), "extended-allow-ack")
        schema, ce = fixture("feed.schema.json"), load("ce/entitlement.schema.json")
        store = catalog_store() | {schema["$id"]: schema}
        checks = {"base": validator(ce, "ProfileAck", store),
                  PROFILE_DESCRIPTOR: validator(schema, "DescriptorProfileAck", store)}
        provider = load("ct/fixtures/negotiation.json")["descriptorCases"]
        policies = {case["name"]: case for case in provider["cases"]}
        self.assertEqual(len(policies), len(provider["cases"]))
        return scenarios, body, checks, provider["offerOverrides"], policies

    def test_ack_scope_fences_and_negotiation_are_separate_from_publication(self):
        scenarios, body, checks, offers, policies = self.ack_inputs()
        data = scenarios["ack"]
        desired = wire("entitlement", "real-desired-with-business-items")
        intent = next(p for p in desired["profiles"] if p["operationId"] == body["operationId"])
        self.assertEqual(data["current"]["scope"], intent["scope"])
        self.assertEqual(body["profileDescriptor"]["scope"], intent["scope"])
        self.assertEqual(body["desiredRevision"], desired["desiredRevision"])
        self.assertEqual(body["documentRevision"], desired["assignment"]["documentRevision"])
        self.assertEqual(data["context"]["assignment"]["nodeId"], desired["nodeId"])
        self.assertEqual(data["entitlement"], intent["entitlement"])
        self.assertEqual(data["operationTargets"][body["operationId"]],
                         {"assignmentId": desired["assignment"]["assignmentId"], "scope": intent["scope"]})
        ref_scopes_by_operation = {}
        for binding in scenarios["configBindings"].values():
            operation_id = binding["fence"]["operationId"]
            self.assertEqual(ref_scopes_by_operation.setdefault(operation_id, binding["scope"]), binding["scope"])
        for case in data["cases"]:
            with self.subTest(case=case["name"]):
                ack = overlay(body, case.get("ack", {}))
                if case.get("noDescriptor"):
                    del ack["profileDescriptor"]
                state = overlay(data, case.get("state", {}))
                policy = policies[case.get("ctCase", data["ctCase"])]
                state["ct"] = ct_handoff(offers, policy, state["context"]["assignment"])
                bindings = overlay(scenarios["configBindings"], case.get("bindings", {}))
                self.assertEqual(ack_decision(ack, state, bindings, checks), case["expect"])

    def test_ct_negotiation_to_cf_ack_for_every_descriptor_policy(self):
        scenarios, extended, checks, offers, policies = self.ack_inputs()
        data, bindings = scenarios["ack"], scenarios["configBindings"]
        rows = data["ctHandoffCases"]
        self.assertCountEqual([row["ctCase"] for row in rows], policies.keys())
        for row in rows:
            with self.subTest(case=row["ctCase"]):
                policy = policies[row["ctCase"]]
                state = overlay(data, {"context": {"assignment": row.get("assignmentSet", {})}})
                handoff = ct_handoff(offers, policy, state["context"]["assignment"])
                decision = handoff["decision"]
                if "code" in policy:
                    self.assertEqual(decision, {"code": policy["code"]})
                else:
                    self.assertTrue(selection_matches_offer(handoff["offer"], handoff["selection"]))
                    self.assertEqual(PROFILE_DESCRIPTOR in decision["capabilities"], policy["selected"])
                self.check_ack_handoff(extended, state | {"ct": handoff}, bindings, checks, row["expect"])

    def test_cf_rejects_stale_assignment_and_coerced_ct_handoff(self):
        scenarios, extended, checks, offers, policies = self.ack_inputs()
        data, bindings = scenarios["ack"], scenarios["configBindings"]
        for row in data["ctHandoffRejections"]:
            with self.subTest(case=row["name"]):
                state = overlay(data, row.get("state", {}))
                context = state["context"] if row.get("selectionBoundToCurrent") else data["context"]
                producer_assignment = overlay(context["assignment"], row.get("producerAssignmentSet", {}))
                policy = policies[row.get("ctCase", data["ctCase"])]
                handoff = ct_handoff(offers, policy, producer_assignment)
                handoff = overlay(handoff, row.get("handoffSet", {}))
                if "selectionMatchesOffer" in row:
                    self.assertEqual(selection_matches_offer(handoff["offer"], handoff["selection"]),
                                     row["selectionMatchesOffer"])
                state["ct"] = handoff
                self.check_ack_handoff(extended, state, bindings, checks, row["expect"])

    def check_ack_handoff(self, extended, state, bindings, checks, expected):
        bare = {k: v for k, v in extended.items() if k != "profileDescriptor"}
        for variant, body in (("bare", bare), ("extended", extended)):
            with self.subTest(ack=variant):
                self.assertEqual(ack_decision(body, state, bindings, checks), expected[variant])
        if expected["bare"] == expected["extended"] != "STALE_REVISION":
            # Rejected handoffs must not even inspect an ACK or select its validator. An in-scope
            # stale diagnostic is different: resolve operation and config scope first.
            with self.subTest(ack="must-not-decode"):
                self.assertEqual(ack_decision(object(), state, bindings, {}), expected["bare"])

    def check_selection_cases(self, mode):
        scenarios = fixture("scenarios.golden.json")
        bundle = fixture("wire.golden.json")
        data = scenarios["feed"]
        schema = fixture("feed.schema.json")
        store = catalog_store() | {schema["$id"]: schema}
        check = validator(schema, "FeedSnapshot", store)
        check_selector = validator(schema, "CabinetDeliverySelector", store)
        cases = data["cases"] if mode == "feed" else scenarios["cabinet"]["cases"]
        self.assertCountEqual([case["name"] for case in cases], {case["name"] for case in cases})
        for case in cases:
            with self.subTest(case=case["name"]):
                state = data
                selector = None
                if mode == "cabinet":
                    state = overlay(data, scenarios["cabinet"]["delivery"])
                    selector = overlay(golden(bundle, case.get("selector", "select-vless")), case.get("set", {}))
                    check_selector.validate(selector)
                state = overlay(state, case.get("state", {}))
                named_snapshot = golden(bundle, case.get("snapshotName", "all-available"))
                snapshot = overlay(named_snapshot, case.get("snapshot", {}))
                if "replaceHeader" in case:
                    snapshot["header"] = case["replaceHeader"]
                    state["owner"]["header"] = case["replaceHeader"]
                    del state["owner"]["entitlement"]["expiresAt"]
                for mutation in case.get("entryMutations", []):
                    i = mutation["index"]
                    snapshot["entries"][i] = overlay(snapshot["entries"][i], mutation["set"])
                check.validate(snapshot)  # malformed wire is covered separately
                bindings = overlay(scenarios["configBindings"], case.get("bindings", {}))
                result = select_entries(snapshot, state, bindings, selector)
                expected = case["expect"]
                if "error" not in expected:
                    expected = expected | {"headers": [state["owner"]["header"]]}
                self.assertEqual(result, expected)

    def test_feed_root_authority_and_independent_entries(self):
        self.check_selection_cases("feed")

    def test_a_down_preserves_header_profile_identity_and_independent_entries(self):
        bundle = fixture("wire.golden.json")
        full = golden(bundle, "all-available")
        partial = golden(bundle, "one-entry-down")
        self.assertEqual(full["header"], partial["header"])
        self.assertEqual(full["entries"][1:], partial["entries"][1:])
        self.assertEqual(full["entries"][0]["scope"], partial["entries"][0]["scope"])
        data = fixture("scenarios.golden.json")["feed"]["profiles"]
        self.assertEqual(data["A"]["localId"], data["B"]["localId"])

    def test_cabinet_rechecks_the_same_authority_and_exact_selection_at_delivery(self):
        self.check_selection_cases("cabinet")
