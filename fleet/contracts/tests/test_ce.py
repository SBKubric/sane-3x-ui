"""Offline CE conformance: literal DTOs and cross-document expectations, no service."""

from copy import deepcopy
from datetime import datetime, timedelta, timezone
from pathlib import Path
import unittest
from urllib.parse import urldefrag, urljoin

from jsonschema import Draft202012Validator, RefResolver

from test_c0 import FORMATS, canonical, load, reject_remote_schema, strict_json

CE = Path(__file__).resolve().parents[1] / "v1" / "ce"
BASE = "https://schemas.sane-3x-ui.invalid/fleet/contracts/v1/ce/"


def fixture(name):
    return strict_json((CE / name).read_bytes())


def validator(schema, name, store):
    root = {"$ref": f"{schema['$id']}#/$defs/{name}"}
    return Draft202012Validator(
        root,
        resolver=RefResolver.from_schema(
            root, store=store,
            handlers={"http": reject_remote_schema, "https": reject_remote_schema},
        ),
        format_checker=FORMATS,
    )


def references(value):
    if isinstance(value, dict):
        if "$ref" in value:
            yield value["$ref"]
        for child in value.values():
            yield from references(child)
    elif isinstance(value, list):
        for child in value:
            yield from references(child)


class WireTests(unittest.TestCase):
    def catalog(self, name):
        schema = fixture(f"{name}.schema.json")
        self.assertEqual(schema["$id"], f"{BASE}{name}.schema.json")
        Draft202012Validator.check_schema(schema)
        return schema

    def check_bundle(self, name, store):
        schema = self.catalog(name)
        store = {**store, schema["$id"]: schema}
        bundle = fixture(f"{name}.golden.json")
        self.assertEqual(bundle["contractVersion"], "1.0.0")
        self.assertFalse(Draft202012Validator(schema).is_valid({}))
        self.assertCountEqual([c["name"] for c in bundle["cases"]],
                              {c["name"] for c in bundle["cases"]})
        for ref in references(schema):
            identifier, fragment = urldefrag(urljoin(schema["$id"], ref))
            self.assertTrue(fragment.startswith("/$defs/"), ref)
            self.assertIn(fragment.split("/")[2], store[identifier]["$defs"], ref)
        covered = set()
        for case in bundle["cases"]:
            with self.subTest(case=case["name"]):
                check = validator(schema, case["schema"], store)
                raw = case["wire"].encode("utf-8")
                value = strict_json(raw)
                self.assertEqual(raw, canonical(value).encode("utf-8"))
                check.validate(value)
                check.validate(strict_json(canonical(value)))
                covered.add(case["schema"])
                for negative in case.get("reject", []):
                    with self.subTest(reject=negative["name"]):
                        bad = deepcopy(value)
                        target = bad
                        for segment in negative.get("at", []):
                            target = target[segment]
                        for key in negative.get("remove", []):
                            del target[key]
                        target.update(negative.get("set", {}))
                        errors = list(check.iter_errors(bad))
                        self.assertTrue(errors, bad)
                        self.assertIn(negative["keyword"], {e.validator for e in errors})
        self.assertEqual(covered, set(bundle["publicDefs"]))

    def test_entitlement_golden(self):
        self.check_bundle("entitlement", catalog_store())

    def test_accounting_golden(self):
        self.check_bundle("accounting", catalog_store())

    def test_ct_topology_ack_stays_closed(self):
        store = catalog_store()
        ct = load("ct/agent.schema.json")
        profile = wire("entitlement", "real-profile-ack")
        core = {key: profile[key] for key in ct["$defs"]["AckCore"]["required"]}
        topology = validator(ct, "TopologyAck", store)
        topology.validate(core)
        self.assertFalse(topology.is_valid(profile))
        self.assertFalse(topology.is_valid(core | {"profileDescriptor": {}}))


def catalog_store():
    catalogs = [load(p) for p in ("common.schema.json", "ct/agent.schema.json", "ct/topology.schema.json")]
    catalogs.extend(fixture(f"{name}.schema.json") for name in ("entitlement", "accounting"))
    return {schema["$id"]: schema for schema in catalogs}


def wire(bundle, name):
    examples = fixture(f"{bundle}.golden.json")["cases"]
    return strict_json(next(c["wire"] for c in examples if c["name"] == name))


def instant(value):
    # These semantic fixtures use at most millisecond precision. C0 tests wire precision separately.
    return datetime.fromisoformat(value.replace("Z", "+00:00"))


def allows_profile(entitlement, now):
    def utc_order(value):
        seconds, _, fraction = value[:-1].partition(".")
        return instant(seconds + "Z"), fraction.ljust(9, "0")

    deadline = entitlement.get("expiresAt")
    return (
        entitlement.get("enabled") is True and not entitlement["disableReasons"] and entitlement["quotaBytes"] != "0"
        and (deadline is None or (now is not None and utc_order(now) < utc_order(deadline)))
    )


class SemanticsTests(unittest.TestCase):
    """Small, isolated fixture oracles; no runtime, service, or credential verification."""

    def setUp(self):
        self.vectors = fixture("semantics.golden.json")
        self.assertEqual(self.vectors["contractVersion"], "1.0.0")
        self.codes = load("errors.json")

    def cases(self, group):
        rows = self.vectors[group]
        self.assertTrue(rows)
        self.assertEqual(len(rows), len({r["name"] for r in rows}))
        for row in rows:
            with self.subTest(group=group, case=row["name"]):
                yield row

    def check_error(self, row, code):
        self.assertEqual(row.get("error"), code, row["name"])
        if code:
            self.assertIn(self.codes[code], (403, 409, 410, 503))

    def test_explicit_adoption_and_safe_legacy_projection(self):
        for row in self.cases("adoption"):
            eligible = row["reviewed"] and not row["conflict"]
            adopted = row["managed"] and eligible
            self.check_error(row, "CONFLICT" if row["managed"] and not eligible else None)
            self.assertEqual(row["writer"], "CP" if adopted else "LOCAL")
            if adopted:
                self.assertEqual(row["adoptedSpent"], row["spent"])
                quota, expiry = row["legacyQuota"], row["legacyExpiry"]
                policy = {"quotaBytes": str(quota) if quota else None}
                if expiry < 0:
                    policy["pendingDurationMs"] = str(-expiry)
                else:
                    unix = datetime(1970, 1, 1, tzinfo=timezone.utc)
                    deadline = unix + timedelta(milliseconds=expiry)
                    policy["expiresAt"] = (deadline.isoformat(timespec="milliseconds").replace("+00:00", "Z")
                                           if expiry else None)
                self.assertEqual(row["entitlement"], policy)
            else:
                self.assertNotIn("entitlement", row)

    def test_one_deferred_start_and_explicit_renew_epoch(self):
        observed = instant("2026-12-24T11:00:00Z")
        for row in self.cases("activation"):
            expiry = row.get("previousExpiry")
            if row["pendingDurationMs"] and row["trusted"] and row["currentEpoch"] and int(row["newBytes"]) > 0:
                expiry = (observed + timedelta(milliseconds=int(row["pendingDurationMs"]))).strftime("%Y-%m-%dT%H:%M:%SZ")
            self.assertEqual(row["expiresAt"], expiry)
        for row in self.cases("renew"):
            current, request = row["currentEpoch"], row["requestEpoch"]
            reasons = row.get("reasons", [])
            code = (
                "SCOPE_DENIED" if row.get("unauthorized") else
                "IDEMPOTENCY_CONFLICT" if row.get("cached") == "MISMATCH" else
                None if row.get("cached") == "MATCH" else
                "STALE_REVISION" if current != request else
                "RETIRED" if "REVOKED" in reasons else None
            )
            self.check_error(row, code)
            if not code:
                replay = row.get("cached") == "MATCH"
                self.assertEqual(row["nextEpoch"], current if replay else str(int(current) + 1))
                remaining = reasons if replay else [r for r in reasons if r == "MANUAL" or (r == "QUOTA_EXHAUSTED" and row.get("quotaBytes") == "0")]
                renewal_deadline = row.get("requestExpiry")
                if not replay and renewal_deadline and instant(renewal_deadline) <= observed:
                    remaining.append("EXPIRED")
                self.assertEqual(row["nextReasons"], remaining)

    def test_profile_evidence_not_transport_ack(self):
        for row in self.cases("profileEvidence"):
            code = (
                "SCOPE_DENIED" if row.get("otherChain") else
                "STALE_REVISION" if row.get("oldGeneration") or row.get("oldTopology") else None
            )
            self.check_error(row, code)
            if code:
                self.assertNotIn("expected", row)
                continue
            runtime = row["runtime"]
            if row["target"] == "DENY":
                state = "REVOKED" if runtime == "DENY" else "REVOKING"
            elif runtime == "ALLOW":
                state = "PUBLISHED" if row["probe"] else "VERIFIED"
            else:
                state = "ERROR" if runtime == "ERROR" else "PENDING"
            self.assertEqual(row["expected"], state)

    def test_profile_ack_matches_current_authority_and_issued_intent(self):
        sent = wire("entitlement", "real-desired-with-business-items")
        profile_ack = wire("entitlement", "real-profile-ack")
        deny_ack = wire("entitlement", "real-tombstone-ack")
        for row in self.vectors["issuedProfileAck"]:
            desired = deepcopy(sent)
            tombstone = row.get("tombstone", False)
            item = desired["tombstones" if tombstone else "profiles"][0]
            scope = item if tombstone else item["scope"]
            if not tombstone:
                item["entitlement"].update(row.get("entitlementSet", {}))
            issued_access = "DENY" if tombstone else row.get("issuedAccess", item["desiredAccess"])
            authority = {
                "nodeId": sent["nodeId"], "chainId": sent["chainId"],
                "agentIncarnation": sent["agentIncarnation"], **sent["assignment"],
            } | row.get("authoritySet", {})
            ack = (deny_ack if tombstone else profile_ack) | row.get("ackSet", {})
            # The issued operation independently selects the subscription and profile.
            target = {"subscriptionId": scope["subscriptionId"], "profileId": scope["profileId"]} | row.get("targetSet", {})
            entitlement_id = target["subscriptionId"] if tombstone else item["entitlement"]["subscriptionId"]
            # Independently resolved current record; this can advance without any CT assignment update.
            issued = {k: item[k] for k in ("operationId", "desiredGeneration", "topologyRevision")} | {
                "desiredRevision": desired["desiredRevision"], "desiredAccess": issued_access,
                "kind": "TOMBSTONE" if tombstone else "PROFILE",
                "nodeId": desired["nodeId"], "chainId": desired["chainId"],
                "agentIncarnation": desired["agentIncarnation"],
                "assignmentId": desired["assignment"]["assignmentId"],
                "assignmentGeneration": desired["assignment"]["generation"],
                "documentRevision": desired["assignment"]["documentRevision"],
            }
            live = issued | target | row.get("currentSet", {})
            if live["kind"] == "TOMBSTONE":
                live["desiredAccess"] = "DENY"
            issued_entitlement = item.get("entitlement", {})
            live_entitlement = issued_entitlement | row.get("currentEntitlementSet", {})
            in_scope = (
                authority["role"] == "REAL" and authority["nodeId"] == issued["nodeId"] == live["nodeId"]
                and ack["chainId"] == authority["chainId"] == issued["chainId"] == live["chainId"]
                and ack["chainId"] == scope.get("chainId", issued["chainId"])
                and ack["scopeId"] == authority["assignmentId"] == issued["assignmentId"] == live["assignmentId"]
                and ack["profileId"] == scope["profileId"] == target["profileId"]
                and ack["subscriptionId"] == scope["subscriptionId"] == entitlement_id == target["subscriptionId"]
                and ack["profileId"] == live["profileId"]
                and ack["subscriptionId"] == live["subscriptionId"] == live_entitlement.get("subscriptionId", live["subscriptionId"])
            )
            matches_issue = (
                ack["agentIncarnation"] == authority["agentIncarnation"] == desired["agentIncarnation"]
                and ack["operationId"] == item["operationId"]
                and ack["desiredRevision"] == desired["desiredRevision"]
                and ack["desiredGeneration"] == ack["appliedGeneration"] == authority["generation"] == desired["assignment"]["generation"]
                and ack["desiredProfileGeneration"] == ack["appliedProfileGeneration"] == item["desiredGeneration"]
                and ack["documentRevision"] == authority["documentRevision"] == desired["assignment"]["documentRevision"]
                and ack["topologyRevision"] == item["topologyRevision"]
            )
            matches_current = (all(live[k] == v for k, v in issued.items()) and
                               live_entitlement.get("entitlementRevision") == issued_entitlement.get("entitlementRevision"))
            now = row.get("now", "2026-12-24T11:00:00Z")
            permits_access = ack["effectiveAccess"] == live["desiredAccess"] and (
                ack["effectiveAccess"] == "DENY" or
                (allows_profile(issued_entitlement, now) and allows_profile(live_entitlement, now))
            )
            code = ("SCOPE_DENIED" if not in_scope else
                    "STALE_REVISION" if not (matches_issue and matches_current) else
                    "CONFLICT" if not permits_access else None)
            self.check_error(row, code)
            # No rejected ACK advances apply; publication also needs independent probe evidence.
            self.assertEqual(row.get("applied"), None if code else ack["effectiveAccess"], row["name"])
            if "previousApplied" in row:
                applied_generation = row["previousApplied"] if code else ack["appliedProfileGeneration"]
                self.assertEqual(applied_generation, row["retainedApplied"], row["name"])

    def test_real_desired_does_not_apply_cross_scope_or_duplicate_items(self):
        sent = wire("entitlement", "real-desired-with-business-items")
        check = validator(fixture("entitlement.schema.json"), "RealDesired", catalog_store())
        for row in self.vectors["realDesiredScope"]:
            doc = deepcopy(sent)
            profile = doc["profiles"][0]
            profile["desiredAccess"] = row.get("desiredAccess", profile["desiredAccess"])
            profile["scope"].update(row.get("scopeSet", {}))
            profile["entitlement"].update(row.get("entitlementSet", {}))
            if row.get("duplicateTombstone"):
                doc["tombstones"][0]["profileId"] = profile["scope"]["profileId"]
            if row.get("duplicateProfile"):
                doc["profiles"].append(profile)
            ids = [p["scope"]["profileId"] for p in doc["profiles"]] + [t["profileId"] for t in doc["tombstones"]]
            if (row.get("role", "REAL") != "REAL"
                    or profile["scope"]["chainId"] != doc["chainId"]
                    or profile["scope"]["subscriptionId"] != profile["entitlement"]["subscriptionId"]):
                code = "SCOPE_DENIED"
            else:
                now = row.get("now", "2026-12-24T11:00:00Z")
                policy_denies = profile["desiredAccess"] == "ALLOW" and not allows_profile(profile["entitlement"], now)
                code = "CONFLICT" if len(set(ids)) != len(ids) or policy_denies else None
            check.validate(doc)  # Shape alone cannot compare scope or time.
            self.check_error(row, code)

    def test_verified_profile_projection_requires_current_applied_generation(self):
        schema = fixture("entitlement.schema.json")
        check = validator(schema, "Profile", catalog_store())
        for row in self.vectors["profileProjection"]:
            with self.subTest(case=row["name"]):
                profile = wire("entitlement", row["wire"]) | row.get("set", {})
                check.validate(profile)  # Draft 2020-12 cannot express equality between arbitrary sibling values.
                current = (profile["status"] not in {"VERIFIED", "PUBLISHED", "REVOKED"}
                           or profile["appliedGeneration"] == profile["desiredGeneration"])
                self.assertEqual(current, row["valid"])

    def test_real_conditional_transport_does_not_use_only_topology_document_revision(self):
        prior = wire("entitlement", "real-desired-with-business-items")

        def transport_key(doc):
            assignment = doc["assignment"]
            return ("CE RealDesired", doc["protocolVersion"], doc["nodeId"], doc["chainId"],
                    doc["agentIncarnation"], doc["desiredRevision"],
                    *[assignment[k] for k in ("assignmentId", "role", "generation", "documentRevision")])

        for row in self.vectors["realDesiredTransport"]:
            with self.subTest(case=row["name"], conditional=row["conditional"]):
                current = deepcopy(prior)
                current["desiredRevision"] = row.get("desiredRevision", prior["desiredRevision"])
                current["profiles"][0].update(row.get("profileSet", {}))
                match = row.get("bound", True) and transport_key(current) == transport_key(prior)
                self.assertEqual(304 if match else 200, row["http"])

    def test_usage_contiguous_replay_and_authority(self):
        original = wire("accounting", "finite-batch-and-large-cursor")
        grant = wire("accounting", "real-scoped-tranche")
        first = int(original["firstSeq"])
        for row in self.cases("usageReplay"):
            events = deepcopy(original["events"])
            if row.get("replaceSecondUp"):
                events[1]["upBytes"] = row["replaceSecondUp"]
            if row.get("secondSeq"):
                events[1]["seq"] = row["secondSeq"]
            if row.get("observedAt"):
                events[1]["observedAt"] = row["observedAt"]
            if row.get("omitGrant"):
                for event in events:
                    del event["grantId"]
            seen = {"NONE": 0, "FIRST": 1, "ALL": 2}[row["seen"]]
            cursor = first - 1 + seen - bool(row.get("earlierCursor"))
            seq = [int(event["seq"]) for event in events]
            claimed_first = int(row.get("firstSeq", first))
            fresh = events[seen:]
            delta = sum(int(e["upBytes"]) + int(e["downBytes"]) for e in fresh)
            logged_delta = sum(int(e["upBytes"]) + int(e["downBytes"]) for e in original["events"][:seen])
            valid_grants = all(("grantId" in e) != row.get("unlimited", False) for e in fresh)
            in_window = all(instant(grant["notBefore"]) <= instant(e["observedAt"]) < instant(grant["notAfter"])
                            for e in fresh)
            within_tranche = row.get("unlimited") or (in_window and delta + logged_delta <= int(grant["amount"]))
            stale = (row.get("oldIncarnation") or row.get("oldAssignment") or
                     (row.get("oldEpoch") and not row.get("historical")))
            code = (
                "SCOPE_DENIED" if row.get("role", "REAL") != "REAL" or row.get("otherChain") or row.get("otherGrantReal") else
                "STALE_REVISION" if stale else
                "CONFLICT" if (seq != list(range(claimed_first, claimed_first + len(seq))) or
                               (fresh and int(fresh[0]["seq"]) != cursor + 1) or
                               events[:seen] != original["events"][:seen] or not valid_grants or not within_tranche) else None
            )
            self.check_error(row, code)
            debit = 0 if code else delta
            historical = row.get("historical", False)
            self.assertEqual(row["newBytes"], str(0 if historical else debit))
            self.assertEqual(row.get("historicalBytes", "0"), str(debit if historical else 0))
            self.assertEqual(row.get("ackSeq"), None if code else str(max(cursor, seq[-1])))

    def test_equal_local_id_and_cursor_are_not_global_keys(self):
        for row in self.cases("identityScopes"):
            seen, credits, stream_owners = {}, {}, {}
            code = None
            for chain, real, assignment, incarnation, credential, seq, delta in row["events"]:
                owner = (real, assignment)
                stream = (chain, incarnation)
                if owner != stream_owners.setdefault(stream, owner):
                    code = "STALE_REVISION"
                    break
                key = (*stream, seq)
                if key in seen:
                    self.assertEqual(seen[key], (credential, delta))
                    continue
                seen[key] = (credential, delta)
                credits[real] = credits.get(real, 0) + int(delta)
            self.assertEqual(row["creditsByReal"], {k: str(v) for k, v in credits.items()})
            self.assertEqual(row["aggregate"], str(sum(credits.values())))
            self.check_error(row, code)

    def test_cursor_origin_and_issuing_stream_not_replacement(self):
        for row in self.cases("streamAuthority"):
            # Symbolic chain, node, assignment and incarnation; generation is separate in these vectors.
            grant_stream = tuple(row["issuer"])
            session = tuple(row["session"])
            issuing_generation = row.get("issuerGeneration", "12")
            if row["kind"] == "firstEvent":
                origin = int(row["storedCursor"]) if "storedCursor" in row else 0
                code = None if int(row["seq"]) == origin + 1 else "CONFLICT"
            elif session[:2] != grant_stream[:2]:
                code = "SCOPE_DENIED"
            elif (session != grant_stream or row.get("sessionGeneration", issuing_generation) != issuing_generation
                  or not row.get("current", True)):
                code = "STALE_REVISION"
            elif row["kind"] == "close":
                cursors = {tuple(stream): cursor for stream, cursor in row["checkpoints"]}
                code = None if cursors.get(grant_stream) == row["seq"] else "CONFLICT"
            else:
                code = None
            self.check_error(row, code)
            self.assertEqual(row["accepted"], code is None)

    def test_offline_admission_uses_local_confirmed_right_only(self):
        now = instant("2026-12-24T11:00:00Z")
        for row in self.cases("offlineAdmission"):
            expiry, quota = row.get("expiresAt"), row["quotaBytes"]
            eligible = (row["confirmed"] and not row.get("localDeny") and not row.get("pendingStart") and
                        (expiry is None or (not row.get("badClock") and now < instant(expiry))))
            if quota is not None:
                eligible = (eligible and int(quota) > 0 and row.get("hasGrant", False) and
                            int(row.get("remaining", "0")) > 0 and not any(
                                row.get(k) for k in ("badClock", "expiredGrant", "staleGrant")))
            self.assertEqual(row["admit"], eligible)

    def test_per_real_reservations_reconcile_to_global_aggregate(self):
        base = wire("accounting", "accounting-totals-are-logical-not-per-protocol")
        for row in self.cases("quotaAggregates"):
            summary = deepcopy(base) | row.get("set", {})
            reals = summary["reservationsByReal"]
            if row.get("duplicateReal"):
                reals.append(reals[0] | {"reservedBytes": "0", "quarantinedBytes": "0"})
            held = sum(int(summary[k]) for k in ("spentBytes", "reservedBytes", "quarantinedBytes"))
            valid = (
                len(reals) == len({(r["chainId"], r["nodeId"]) for r in reals}) and
                all(int(summary[key]) == sum(int(r[key]) for r in reals)
                    for key in ("reservedBytes", "quarantinedBytes")) and
                held + int(summary["availableBytes"]) == int(summary["quotaBytes"])
            )
            self.assertEqual(row["valid"], valid)

    def test_claim_and_replay_cannot_mint_twice(self):
        base = wire("accounting", "accounting-totals-are-logical-not-per-protocol")
        for row in self.cases("claim"):
            available = int(row.get("available", base["availableBytes"]))
            held = int(row["held"]) if "held" in row else int(base["reservedBytes"]) + int(base["quarantinedBytes"])
            grants = []
            for i, request in enumerate(map(int, row["requests"])):
                if row.get("stale") or row.get("offline") or row.get("unlimited"):
                    status = "STALE_REVISION" if row.get("stale") else "UNAVAILABLE" if row.get("offline") else "CONFLICT"
                    amount = 0
                elif i and row.get("replay"):
                    status = "SAME_GRANT" if request == int(row["requests"][0]) else "IDEMPOTENCY_CONFLICT"
                    amount = grants[0] if status == "SAME_GRANT" else 0
                else:
                    amount = min(request, available)
                    available -= amount
                    held += amount
                    status = "GRANTED" if amount else "RESERVED_PENDING" if held else "CONFLICT"
                grants.append(amount)
            self.assertEqual(row["granted"], list(map(str, grants)))
            self.assertEqual(row["lastStatus"], status)
            if status not in {"SAME_GRANT", "GRANTED", "RESERVED_PENDING"}:
                self.assertIn(self.codes[status], (409, 503))

    def test_close_releases_only_after_fence_and_final_checkpoint(self):
        grant = wire("accounting", "real-scoped-tranche")
        used, amount = int(grant["used"]), int(grant["amount"])
        for row in self.cases("close"):
            final = int(row["finalConsumedBytes"])
            code = "CONFLICT" if row["checkpoint"] and not used <= final <= amount else None
            self.check_error(row, code)
            remaining = amount - (final if row["checkpoint"] and not code else used)
            release = row["fenced"] and row["checkpoint"] and not code
            already_closed = row.get("alreadyClosed")
            self.assertEqual(row["availableAdded"], str(remaining if release and not already_closed else 0))
            self.assertEqual(row["quarantined"], str(0 if release or already_closed else remaining))

    def test_grant_http_replay_returns_original_result_and_never_acts_twice(self):
        claim = wire("accounting", "finite-claim-request")
        grant = wire("accounting", "new-tranche-result")
        response_headers = wire("accounting", "issued-grant-etag")
        close = wire("accounting", "close-with-final-cursor-and-proof")
        store = catalog_store()
        schema = fixture("accounting.schema.json")
        headers_schema = {action: validator(schema, f"Grant{action.title()}Headers", store) for action in ("claim", "close")}
        body_schema = {action: validator(schema, f"Grant{action.title()}", store) for action in ("claim", "close")}
        for row in self.vectors["grantHTTP"]:
            cache = {}
            receipts = {}
            for step_index, step in enumerate(row["steps"], 1):
                action = step.get("action", row["action"])
                is_claim = action == "claim"
                sub_or_grant = grant["subscriptionId" if is_claim else "grantId"]
                path = (step.get("version", "1"), action, step.get("target", sub_or_grant))
                authority = {k: grant[k] for k in ("chainId", "nodeId", "assignmentId", "assignmentGeneration", "agentIncarnation")}
                key = step.get("key", claim["idempotencyKey"])
                headers = {"Idempotency-Key": key, **({} if is_claim else {"If-Match": '"grant-r2"'})}
                headers.update(step.get("headersSet", {}))
                for field in step.get("removeHeaders", []):
                    del headers[field]
                namespace = (*authority.values(), key)
                cached = None
                effect = "NONE"
                if step.get("badCredentials"):
                    code = "UNAUTHENTICATED"
                elif step.get("crossScope"):
                    code = "SCOPE_DENIED"
                elif step.get("staleAuthority"):
                    code = "STALE_REVISION"
                else:
                    dto = (claim if is_claim else close) | step.get("bodySet", {})
                    for field in step.get("removeBody", []):
                        del dto[field]
                    if "rawBody" in step:
                        try:
                            dto = strict_json(step["rawBody"].encode("utf-8"))
                        except ValueError:
                            dto = None  # Invalid JSON cannot pass either closed request schema.
                    if (not headers_schema[action].is_valid(headers) or not body_schema[action].is_valid(dto)
                            or (is_claim and dto["idempotencyKey"] != headers["Idempotency-Key"])):
                        code = "INVALID_SYNTAX"
                    else:
                        # Structural equality is a fixture oracle, not a production hash encoding.
                        subscription = path[2] if is_claim else grant["subscriptionId"]
                        fingerprint = canonical(["POST", path, authority, subscription, headers, dto])
                        cached = cache.get(namespace)
                        if cached:
                            code = None if fingerprint == cached[0] else "IDEMPOTENCY_CONFLICT"
                        elif step.get("staleResource"):
                            code = "STALE_REVISION"
                        elif not is_claim and not step.get("verifiedClose", True):
                            code = "CONFLICT"
                        else:
                            code = None
                if code:
                    result = {"http": self.codes[code], "code": code}
                elif cached:
                    result = cached[1]
                    if result.get("result") == "GRANT":
                        self.assertEqual((result["grant"], result["headers"]), receipts[namespace])
                else:
                    if is_claim and step.get("available", True):
                        result = {"http": 200, "result": "GRANT", "grant": deepcopy(grant), "headers": deepcopy(response_headers)}
                        receipts[namespace] = (deepcopy(result["grant"]), deepcopy(result["headers"]))
                        effect = "MINT"
                    elif is_claim:
                        result = {"http": 200, "result": "RESERVED_PENDING"}
                    else:
                        result, effect = {"http": 204}, "CLOSE"
                    cache[namespace] = (fingerprint, result)
                expected = step["expected"]
                self.assertEqual({k: v for k, v in result.items() if k not in {"grant", "headers"}} | {"effect": effect},
                                 expected, f"{row['name']} step {step_index}")
