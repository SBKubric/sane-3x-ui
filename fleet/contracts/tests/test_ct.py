"""Offline CT conformance oracles, not a catalog, agent or saga runtime."""

from functools import lru_cache
from pathlib import Path
import unittest

from jsonschema import Draft202012Validator, RefResolver

from test_c0 import FORMATS, canonical, reject_remote_schema, strict_json

V1 = Path(__file__).resolve().parents[1] / "v1"
CATALOGS = {name: f"ct/{name}.schema.json" for name in ("topology", "agent", "operation")}


def load(name):
    return strict_json((V1 / name).read_bytes())


@lru_cache(maxsize=None)
def offline_validator(name):
    catalog, definition = name.split("/")
    schemas = {
        key: load(path)
        for key, path in {"common": "common.schema.json", **CATALOGS}.items()
    }
    root = {"$ref": f"{schemas[catalog]['$id']}#/$defs/{definition}"}
    return Draft202012Validator(
        root,
        resolver=RefResolver.from_schema(
            root, store={s["$id"]: s for s in schemas.values()},
            handlers={"http": reject_remote_schema, "https": reject_remote_schema},
        ),
        format_checker=FORMATS,
    )


@lru_cache(maxsize=None)
def wire(name):
    cases = load("ct/fixtures/wire.json")["cases"]
    (case,) = [case for case in cases if case["name"] == name and "reject" not in case]
    doc = strict_json(case["wire"])
    offline_validator(case["schema"]).validate(doc)
    return doc


def error(code):
    return {"code": code}


def graph_result(data, case):
    chain = wire(case.get("chain", "draft-chain"))
    desired = chain["desired"] | case.get("desiredOverrides", {})
    legacy = chain["topologyMode"] == "LEGACY_ADOPTED"
    definition = "DesiredFields" if legacy else "NewDesired"
    invalid = error("INVALID_GRAPH")
    if not offline_validator(f"topology/{definition}").is_valid(desired):
        return invalid
    real, bridges = desired["realNodeId"], desired["bridgeNodeIds"]
    active, standbys = desired["activeEdgeNodeId"], desired["standbyEdgeNodeIds"]
    edges = ([active] if active else []) + standbys
    nodes = [real, *bridges, *edges]
    if len(set(nodes)) != len(nodes) or (not active and standbys):
        return invalid
    if "pendingNode" in case:
        node = wire(case["pendingNode"])
        if node["nodeId"] in nodes and node["status"] in (None, "PENDING_APPROVAL"):
            return error("CONFLICT")

    # Registry inputs are independently observed, not part of the desired payload.
    rows = data["assignments"]
    registered = {row["nodeId"] for row in rows} - {case.get("unknownNode")}
    omitted = {*case.get("omitNodes", []), case.get("omitNode")}
    overrides = {row["nodeId"]: row["fields"] for row in case.get("assignmentOverrides", [])}
    assignments = [row | overrides.get(row["nodeId"], {}) for row in rows if row["nodeId"] not in omitted]
    if "extraAssignment" in case:
        assignments.append(case["extraAssignment"])
    for row in assignments:
        offline_validator("topology/Assignment").validate(row)
    if "otherAssignment" in case:
        other = case["otherAssignment"]
        offline_validator("topology/Assignment").validate(other)
        if case["otherEffective"] and other["nodeId"] in nodes:
            return invalid
    if (
        set(nodes) - registered
        or sorted(row["nodeId"] for row in assignments) != sorted(nodes)
        or len({row["assignmentId"] for row in assignments}) != len(assignments)
        or any(row["chainId"] != chain["chainId"] for row in assignments)
    ):
        return invalid

    core = [*bridges, real]
    expected = {real: ("REAL", None, None, None)}
    expected.update({node: ("BRIDGE", None, i, core[i + 1]) for i, node in enumerate(bridges)})
    expected.update({node: ("EDGE", "ACTIVE" if node == active else "STANDBY", None, core[0]) for node in edges})
    actual = {row["nodeId"]: tuple(row[key] for key in ("role", "activation", "position", "nextHop")) for row in assignments}
    # Equality to the unique canonical path rejects cycles and foreign/sidelink hops.
    if actual != expected:
        return invalid
    return {"activePath": ([active] if active else []) + core, "standbyPaths": [[node, *core] for node in standbys]}


KNOWN_CAPABILITIES = (
    "ROLE_REAL", "ROLE_BRIDGE", "ROLE_EDGE", "SCOPED_DESIRED", "APPLIED_ACK", "GENERATION_FENCE",
)
PROFILE_DESCRIPTOR = "PROFILE_DESCRIPTOR_V1"


def offer_from(case):
    offer = wire("enroll-with-offer")["offer"] | case.get("offerOverrides", {})
    offline_validator("agent/CapabilityOffer").validate(offer)
    return offer


def selection_matches_offer(offer, selection):
    # Shape plus cross-document membership: neither is assignment authorization.
    return (
        offline_validator("agent/CapabilitySelection").is_valid(selection)
        and selection["protocolVersion"] in offer["protocolVersions"]
        and set(selection["capabilities"]).issubset(offer["capabilities"])
        and set(selection["protocols"]).issubset(offer["protocols"])
    )


def negotiate(offer, role, *, assignment_status=None, descriptor_supported=False, descriptor_enabled=False):
    major = "1"
    if major not in offer["protocolVersions"]:
        return error("UNSUPPORTED_PROTOCOL")
    capabilities = [token for token in KNOWN_CAPABILITIES if token in offer["capabilities"]]
    if role and (
        not {f"ROLE_{role}", "SCOPED_DESIRED", "APPLIED_ACK", "GENERATION_FENCE"}.issubset(capabilities)
        or not set(wire("new-chain-desired")["protocols"]).issubset(offer["protocols"])
    ):
        return error("ROLE_CAPABILITY_REQUIRED")
    # Optional representation only. Role, assignment status and enablement are trusted policy inputs.
    if (
        role == "REAL" and assignment_status == "ASSIGNED"
        and descriptor_supported is True and descriptor_enabled is True
        and PROFILE_DESCRIPTOR in offer["capabilities"]
    ):
        capabilities.append(PROFILE_DESCRIPTOR)
    return {"protocolVersion": major, "capabilities": capabilities, "protocols": offer["protocols"]}


def assignment_scope(doc):
    return doc["nodeId"], doc["chainId"], doc["assignment"]["assignmentId"]


def agent_fence(doc):
    return doc["agentIncarnation"], doc["assignment"]["generation"]


def transport_key(doc):
    return (doc["protocolVersion"], *assignment_scope(doc), *agent_fence(doc), doc["assignment"]["documentRevision"])


def ack_result(data, case, evidence=None):
    # Test-only accepted and verified identities; neither comes from a request or cache.
    if evidence is None:
        evidence = {}
    base = wire(case["desired"])
    route = base["assignment"] | case.get("desiredAssignmentOverrides", {})
    desired = base | case.get("desiredOverrides", {}) | {"assignment": route}
    offline_validator("agent/TopologyDesired").validate(desired)
    revision = desired["desiredRevision"]
    state = data["initial"] | case.get("before", {})
    event = case["event"]
    issued_operation = case.get("issuedOperationId", data["issuedOperationId"])
    if event in ("conditional", "ack"):
        if not case.get("credentialValid", True):
            return state | error("UNAUTHENTICATED")
        # Bound by authentication, independently of the request body and cache cursor.
        bound = wire(case["principal"])
        principal = bound | case.get("principalOverrides", {}) | {
            "assignment": bound["assignment"] | case.get("principalAssignmentOverrides", {})
        }
        if assignment_scope(principal) != assignment_scope(desired):
            return state | error("SCOPE_DENIED")
        if event == "ack":
            baseline = wire("local-applied-not-publish")
            ack = baseline | case.get("ackOverrides", {})
            offline_validator("agent/TopologyAck").validate(ack)
            if ack["scopeId"] != route["assignmentId"] or ack["operationId"] != issued_operation:
                return state | error("SCOPE_DENIED")
        if agent_fence(principal) != agent_fence(desired):
            return state | error("STALE_REVISION")

    if event == "conditional":
        if case.get("cursorPresented"):
            prior = wire(case["cache"])
            cached = prior | case.get("cacheOverrides", {}) | {
                "assignment": prior["assignment"] | case.get("cacheAssignmentOverrides", {})
            }
            if transport_key(desired) == transport_key(cached):
                return state | {"transport": 304}
        if case.get("delivered"):
            state["received"] = route["documentRevision"]
        return state | {"transport": 200}
    if event == "failedApply":
        if case.get("persisted"):
            state["persisted"] = state["received"]
        return state | {"retryDocument": state["received"] != data["initialAppliedDocumentRevision"]}
    if event == "ack":
        if (
            (ack["agentIncarnation"], ack["desiredGeneration"]) != agent_fence(principal)
            or ack["appliedGeneration"] != route["generation"]
            or ack["topologyRevision"] != revision
            or ack["documentRevision"] != route["documentRevision"]
        ):
            return state | error("STALE_REVISION")
        if not case.get("runtimeApplied", True) or ack["runtimeDigest"] != data["expectedRuntimeDigest"]:
            return state | error("UNTRUSTED_SNAPSHOT")
        evidence["accepted"] = (
            assignment_scope(principal), ack["agentIncarnation"], ack["desiredGeneration"], ack["appliedGeneration"],
            ack["operationId"], ack["topologyRevision"], ack["documentRevision"],
        )
        return state | {"applied": revision}
    probe_key = ("probe", case.get("probeRef"))
    if event == "probe-complete":
        # A trusted test probe reports against the target pinned when it started,
        # even if it completes after the accepted ACK or desired document changes.
        pinned = evidence.get(probe_key)
        succeeded = case.get("probeSucceeded")
        if pinned is None or pinned[1] is not None or not isinstance(succeeded, bool):
            return state | error("CONFLICT")
        evidence[probe_key] = (pinned[0], succeeded)
        return state
    assert event in ("probe-start", "verify", "publish")
    current = (
        assignment_scope(desired), desired["agentIncarnation"], route["generation"], route["generation"],
        issued_operation, revision, route["documentRevision"],
    )
    accepted = evidence.get("accepted")
    if accepted is None:
        return state | error("CONFLICT")
    if accepted != current or state["applied"] != revision:
        return state | error("STALE_REVISION")
    if event == "probe-start":
        if not case.get("probeRef") or probe_key in evidence:
            return state | error("CONFLICT")
        evidence[probe_key] = (accepted, None)
        return state
    if event == "verify":
        result = evidence.get(probe_key)
        if result is None or result[1] is None:
            return state | error("CONFLICT")
        target, succeeded = result
        if target != accepted:
            return state | error("STALE_REVISION")
        if not succeeded:
            return state | error("CONFLICT")
        evidence["verified"] = target
        return state | {"verified": revision}
    verified = evidence.get("verified")
    if verified is None:
        return state | error("CONFLICT")
    if verified != accepted or state["verified"] != revision:
        return state | error("STALE_REVISION")
    return state | {"published": revision}


def move_request(data, case):
    if not (case.get("sourceAuthorized", True) and case.get("targetAuthorized", True)):
        return error("SCOPE_DENIED")
    move = wire("move-edge-to-standby") | case.get("bodyOverrides", {})
    if case.get("withoutReplacement"):
        move.pop("sourceReplacementNodeId")
    headers = data["headers"] | case.get("headerOverrides", {})
    if not all((
        offline_validator("operation/MoveRequest").is_valid(move),
        offline_validator("common/IfMatch").is_valid(headers.get("If-Match")),
        offline_validator("common/IdempotencyKey").is_valid(headers.get("Idempotency-Key")),
    )):
        return error("INVALID_SYNTAX")
    cached = case.get("cached")
    if cached and cached["scope"] == data["scope"] and cached["headers"]["Idempotency-Key"] == headers["Idempotency-Key"]:
        if cached["fingerprint"] != data["fingerprint"]:
            return error("IDEMPOTENCY_CONFLICT")
        durable = wire(cached["operation"])
        return {key: durable[key] for key in ("operationId", "phase")} | {"newOperation": False}
    revisions = case.get("currentRevisions", data["currentRevisions"])
    if (
        headers["If-Match"] != case.get("currentETag", data["headers"]["If-Match"])
        or move["expectedSourceRevision"] != revisions["source"]
        or move["expectedTargetRevision"] != revisions["target"]
    ):
        return error("STALE_REVISION")
    source = wire("source-edge-assignment")
    if source["chainId"] == move["targetChainId"]:
        return error("INVALID_GRAPH")
    if not case.get("targetAvailable", True):
        return error("UNAVAILABLE")
    if not case.get("sourceTrusted", True):
        return error("UNTRUSTED_SNAPSHOT")
    if case.get("sourceActivation", source["activation"]) == "ACTIVE" and move.get("sourceReplacementNodeId") not in wire("new-chain-desired")["standbyEdgeNodeIds"]:
        return error("CONFLICT")
    if case.get("preview"):
        return {"phase": "PLAN", "newOperation": False}
    return {
        # Fixed test allocation; no production IDs, hashing, storage or mutation.
        "operationId": wire("move-failed-after-fence")["operationId"],
        "phase": "PLAN",
        "newOperation": True,
    }


MOVE_STEPS = {
    "reserve": ("PLAN", "RESERVED", {"cas", "currentScope"}, None),
    "stage": ("RESERVED", "STAGED", {"targetStaged", "targetNoListener"}, None),
    "replace": ("STAGED", "SOURCE_REPLACED", {"replacementApplied", "replacementProbed"}, None),
    "stop": ("SOURCE_REPLACED", "SOURCE_STOPPED", {"sourceStopped"}, "UNTRUSTED_SNAPSHOT"),
    "fence": ("SOURCE_STOPPED", "SOURCE_FENCED", {"sourceRevoked", "sourceRestartBlocked", "revocationVerified"}, "UNTRUSTED_SNAPSHOT"),
    "apply": ("SOURCE_FENCED", "TARGET_APPLIED", {"targetAppliedAck"}, "UNAVAILABLE"),
    "verify": ("TARGET_APPLIED", "TARGET_VERIFIED", {"independentTargetProbes", "targetEgressVerified"}, "UNTRUSTED_SNAPSHOT"),
    "commit": ("TARGET_VERIFIED", "COMMITTED", {"cas", "currentScope"}, None),
}
PRE_STOP = {"PLAN", "RESERVED", "STAGED", "SOURCE_REPLACED"}
POST_FENCE = {"SOURCE_FENCED", "TARGET_APPLIED", "TARGET_VERIFIED", "COMMITTED"}


def fresh_generation(data, generation):
    return (
        offline_validator("common/Generation").is_valid(generation)
        and int(generation) > max(map(int, data["issuedGenerations"]))
    )


def fresh_credential_ref(data, ref):
    return bool(ref) and ref not in data["priorCredentialRefs"]


def valid_reservation(data, changes):
    if changes is None or changes.get("credential", {}) is None:
        return False
    base = data["reservationCandidate"]
    generation = changes.get("generation", base["generation"])
    credential = base["credential"] | changes.get("credential", {})
    # Match the issuer's binding to independently planned scope, not to the receipt alone.
    return (
        fresh_generation(data, generation)
        and fresh_credential_ref(data, credential["ref"])
        and credential["nodeId"] == wire("source-edge-assignment")["nodeId"]
        and credential["chainId"] == wire("move-edge-to-standby")["targetChainId"]
        and credential["assignmentId"] == data["targetAssignmentId"]
        and credential["generation"] == generation
    )


def transition(data, case):
    action, phase, evidence = case["action"], case["phase"], set(case["evidence"])
    conflict = error("CONFLICT")
    state = case.get("state", "RUNNING")

    def quarantine(code):
        return {"phase": phase, "status": "QUARANTINED", "code": code}

    if action in {"reserve", "commit", "abort", "retry", "rollback"}:
        if "currentScope" not in evidence:
            return error("SCOPE_DENIED")
        if "cas" not in evidence:
            return error("STALE_REVISION")
    if action == "rollback":
        if phase not in POST_FENCE or state not in {"PAUSED", "FAILED", "QUARANTINED", "SUCCEEDED"}:
            return conflict
        if not {"priorOperationQuiesced", "targetStoppedOrNeverStarted", "targetRevoked", "targetRestartBlocked"}.issubset(evidence):
            if phase == "COMMITTED":
                return error("UNTRUSTED_SNAPSHOT")  # Do not rewrite the completed operation.
            return quarantine("UNTRUSTED_SNAPSHOT")
        candidate = case["rollback"]
        op = wire(candidate["operation"])
        previous = wire(data["moveOperation"])
        generation = candidate["generation"]
        if (
            op["operationId"] == previous["operationId"]
            or (op["kind"], op["phase"]) != ("EDGE_MOVE_ROLLBACK", "PLAN")
            or not fresh_generation(data, generation)
            or not fresh_credential_ref(data, candidate["credentialRef"])
        ):
            return conflict
        return {"operationId": op["operationId"], "phase": op["phase"], "generation": generation}
    if action == "retry":
        if state not in {"PAUSED", "FAILED"} or phase == "COMMITTED" or "resumeSafe" not in evidence:
            return conflict
        if phase in POST_FENCE and "sourceFenceStillValid" not in evidence:
            return quarantine("UNTRUSTED_SNAPSHOT")
        return {"phase": phase, "status": "RUNNING"}
    if state != "RUNNING":
        return conflict  # Recovery is explicit; replay does not run this transition again.
    if action == "abort":
        if phase not in PRE_STOP or not {"sourceStillAuthorized", "targetNoListener", "stagedCredentialRevoked"}.issubset(evidence):
            return conflict
        return {"phase": phase, "status": "CANCELLED", "targetReservationReleased": True}

    prior, next_phase, required, uncertainty = MOVE_STEPS[action]
    if action == "stop" and not case["sourceActive"]:
        prior = "STAGED"
    if phase != prior or (action == "replace" and not case["sourceActive"]):
        return conflict
    if action == "reserve" and not valid_reservation(data, case.get("reservation")):
        return conflict
    if action == "replace" and case["sourcePublished"]:
        required = required | {"sourcePublishedReplacement"}
    if not required.issubset(evidence):
        return quarantine(uncertainty) if uncertainty else conflict
    if action == "commit":
        return {"phase": next_phase, "status": "SUCCEEDED", "targetActivation": "STANDBY"}
    return {"phase": next_phase, "status": "RUNNING"}


class WireTests(unittest.TestCase):
    def test_ct_catalogs_are_offline_and_closed_at_root(self):
        for path in CATALOGS.values():
            with self.subTest(path=path):
                self.assertTrue((V1 / path).is_file(), f"missing CT catalog: {path}")
                schema = load(path)
                self.assertTrue(schema["$id"].endswith(f"/v1/{path}"))
                Draft202012Validator.check_schema(schema)
                self.assertFalse(Draft202012Validator(schema).is_valid({}))

    def test_wire_goldens(self):
        fixture = "ct/fixtures/wire.json"
        self.assertTrue((V1 / fixture).is_file(), "missing CT wire goldens")
        bundle = load(fixture)
        self.assertEqual(bundle["contractVersion"], "1.0.0")
        self.assertEqual(bundle["protocolVersion"], "1")
        names = set()
        for case in bundle["cases"]:
            with self.subTest(case=case["name"]):
                self.assertNotIn(case["name"], names)
                names.add(case["name"])
                validator = offline_validator(case["schema"])
                raw = case["wire"].encode("utf-8")
                if case.get("reject") == "json":
                    with self.assertRaises(ValueError):
                        strict_json(raw)
                    continue
                instance = strict_json(raw)
                if "reject" in case:
                    errors = [(err.validator, list(err.absolute_path)) for err in validator.iter_errors(instance)]
                    self.assertIn((case["reject"], case["path"]), errors)
                else:
                    validator.validate(instance)
                    self.assertEqual(raw, canonical(instance).encode("utf-8"))
                    validator.validate(strict_json(raw))
                    if case["schema"] == "common/Error":
                        self.assertEqual(load("errors.json")[instance["code"]], case["httpStatus"])


class SemanticTests(unittest.TestCase):
    def scenarios(self, name):
        path = f"ct/fixtures/{name}.json"
        self.assertTrue((V1 / path).is_file(), f"missing CT semantic goldens: {path}")
        data = load(path)
        self.assertEqual(data["contractVersion"], "1.0.0")
        cases = data["cases"]
        self.assertTrue(cases)
        self.assertEqual(len(cases), len({case["name"] for case in cases}))
        return data, cases

    def compare(self, actual, expected):
        self.assertEqual(actual, expected)
        if isinstance(actual, dict) and "code" in actual:
            self.assertIn(actual["code"], load("errors.json"))

    def test_graph(self):
        data, cases = self.scenarios("graph")
        for case in cases:
            with self.subTest(case=case["name"]):
                self.compare(graph_result(data, case), case["expected"])

    def test_negotiation(self):
        _, cases = self.scenarios("negotiation")
        for case in cases:
            with self.subTest(case=case["name"]):
                offer = offer_from(case)
                selected = negotiate(offer, case["role"])
                self.compare(selected, case["expected"])
                if "code" not in selected:
                    self.assertTrue(selection_matches_offer(offer, selected))

    def test_selection_is_supported_subset_of_offer(self):
        data, _ = self.scenarios("negotiation")
        cases = data["selectionCases"]
        self.assertTrue(cases)
        self.assertEqual(len(cases), len({case["name"] for case in cases}))
        for case in cases:
            with self.subTest(case=case["name"]):
                offer = offer_from(case)
                selected = wire("approved-still-unassigned")["negotiated"] | case.get("selectionOverrides", {})
                self.assertEqual(selection_matches_offer(offer, selected), case["accepted"])

    def test_optional_profile_descriptor_negotiation(self):
        data, _ = self.scenarios("negotiation")
        vectors = data["descriptorCases"]
        cases = vectors["cases"]
        self.assertTrue(cases)
        self.assertEqual(len(cases), len({case["name"] for case in cases}))
        for case in cases:
            with self.subTest(case=case["name"]):
                offer = offer_from({"offerOverrides": vectors["offerOverrides"] | case.get("offerOverrides", {})})
                selected = negotiate(
                    offer, case["role"], assignment_status=case.get("assignmentStatus"),
                    descriptor_supported=case.get("descriptorSupported", False),
                    descriptor_enabled=case.get("descriptorEnabled", False),
                )
                if "code" in case:
                    self.compare(selected, error(case["code"]))
                    continue
                base_offer = offer | {"capabilities": [cap for cap in offer["capabilities"] if cap != PROFILE_DESCRIPTOR]}
                base_selection = negotiate(base_offer, case["role"])
                self.assertNotIn("code", base_selection)
                optional = [PROFILE_DESCRIPTOR] if case["selected"] else []
                self.compare(selected, base_selection | {"capabilities": base_selection["capabilities"] + optional})
                self.assertTrue(selection_matches_offer(offer, selected))

    def test_transport_and_applied_ack(self):
        data, cases = self.scenarios("ack")
        for case in cases:
            with self.subTest(case=case["name"]):
                self.compare(ack_result(data, case), case["expected"])
                if case["event"] == "conditional" and "code" in case["expected"]:
                    denied_without_cache = {k: v for k, v in case.items() if k != "cache"}
                    self.compare(ack_result(data, denied_without_cache), case["expected"])

    def test_assigned_publication_rechecks_accepted_ack(self):
        data, _ = self.scenarios("ack")
        traces = data["publication"]
        cases = traces["cases"]
        self.assertTrue(cases)
        self.assertEqual(len(cases), len({case["name"] for case in cases}))
        for case in cases:
            state = baseline = data["initial"] | traces["initial"]
            golden_state = baseline
            current = traces["current"]
            evidence = {}
            for index, entry in enumerate(case["steps"], 1):
                if isinstance(entry, str):
                    entry = {"step": entry}
                current = current | entry.get("current", {})
                step = traces["steps"][entry["step"]]
                with self.subTest(case=case["name"], index=index, step=entry["step"]):
                    before = state
                    before_evidence = evidence.copy()
                    actual = ack_result(data, current | step | {"before": before}, evidence)
                    expected = golden_state | step["expected"]
                    state = {key: actual[key] for key in baseline}
                    golden_state = {key: expected[key] for key in baseline}
                    self.compare(actual, expected)
                    if "code" in expected:
                        self.assertEqual(state, before)
                        self.assertEqual(evidence, before_evidence)

    def test_move_request_authorization_cas_and_replay(self):
        data, cases = self.scenarios("move-request")
        for case in cases:
            with self.subTest(case=case["name"]):
                self.compare(move_request(data, case), case["expected"])

    def test_fence_progress_commit_abort_and_rollback(self):
        data, cases = self.scenarios("move-transition")
        for case in cases:
            with self.subTest(case=case["name"]):
                self.compare(transition(data, case), case["expected"])
