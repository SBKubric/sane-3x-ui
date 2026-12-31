"""Offline W07P evidence review aid. No runtime or collection code."""

import argparse
from collections import Counter, defaultdict
from fractions import Fraction
import hashlib
import json
from math import ceil
from pathlib import Path
import re
import stat
import sys

FILES = ("sender.json", "receiver.json", "physical.json", "limiter.json", "byte.json",
         "byte_observed.json", "review.txt")
PROTOCOLS = {"vless", "awg", "wg"}
MAX_FILE_BYTES = 16 * 1024 * 1024
NS = 10**9
PPM = 10**6
DIRECTIONS = ("up", "down")
FAULTS = {"stale", "counter_reset", "restart", "controller_down"}
FAIRNESS = {"single", "saturated", "redistribution", "uncongested", "recovery"}
PHASES = FAIRNESS | FAULTS | {"baseline", "policy_disabled", "burst", "load_removed"}
BYTE_CASES = {"exhaustion", "restart", "controller_down"}


class EvidenceError(ValueError):
    pass


def require(condition, message):
    if not condition:
        raise EvidenceError(message)


def identifier(value):
    return isinstance(value, str) and re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9_.-]{0,127}", value) is not None


def token(value, size):
    return isinstance(value, str) and re.fullmatch(rf"[0-9a-f]{{{size}}}", value) and value != "0" * size


def read_file(bundle, name):
    path = bundle / name
    require(stat.S_ISREG(path.lstat().st_mode), f"{name}: expected regular file, not a symlink")
    with path.open("rb") as handle:
        data = handle.read(MAX_FILE_BYTES + 1)
    require(0 < len(data) <= MAX_FILE_BYTES, f"{name}: empty or too large")
    return data


def unique_fields(pairs):
    result = {}
    for key, value in pairs:
        require(key not in result, "duplicate JSON key")
        result[key] = value
    return result


def invalid_constant(_):
    raise EvidenceError("non-finite JSON number")


def decode(data, name):
    try:
        result = json.loads(data.decode("utf-8"), object_pairs_hook=unique_fields, parse_constant=invalid_constant)
    except ValueError as error:
        raise EvidenceError(f"{name}: {error}") from error
    require(isinstance(result, dict), f"{name}: expected JSON object")
    return result


def index_review_bounds(data):
    text = data.decode("utf-8")
    require(text.strip(), "review.txt: empty review context")
    bounds = {}
    for line_number, line in enumerate(text.split("\n"), 1):
        if not line.startswith("BOUND "):
            continue
        ref, sep, proof = line.removeprefix("BOUND ").partition(":")
        require(sep and identifier(ref), f"review.txt:{line_number}: expected BOUND <id>: <proof>")
        require(ref not in bounds, f"review.txt: duplicate physical proof entry {ref}")
        require(proof.strip(), f"review.txt: empty physical proof entry {ref}")
        bounds[ref] = line_number
    return bounds


def load_bundle(bundle, allow_fixture):
    manifest = decode(read_file(bundle, "manifest.json"), "manifest.json")
    kind = manifest["kind"]
    require(kind in ("lab", "test_fixture"), "unknown evidence kind")
    require(kind != "test_fixture" or allow_fixture, "test_fixture is not runtime evidence")
    require(not allow_fixture or kind == "test_fixture", "--fixture requires test_fixture")
    require(manifest["stage"] == "W07P" and manifest["lab_level"] == "L0", "expected W07P/L0 evidence")
    for field in ("run", "chain", "l0_run_ref"):
        require(identifier(manifest[field]), f"invalid {field} identifier")
    for field in ("ce_commit", "s01_commit"):
        require(token(manifest[field], 40), f"{field}: expected full commit")
    artifacts = manifest["artifacts"]
    require(isinstance(artifacts, dict) and "panel" in artifacts and set(artifacts) - {"panel"}
            and set(artifacts) <= PROTOCOLS | {"panel"}, "expected panel and scoped adapter artifact pins")
    require(all(token(value, 64) for value in artifacts.values()), "invalid artifact SHA-256 pin")
    digests = manifest["digests"]
    require(isinstance(digests, dict) and set(digests) == set(FILES), "missing or unexpected bundle digests")
    records, sources = {}, set()
    for name in FILES:
        data = read_file(bundle, name)
        require(hashlib.sha256(data).hexdigest() == digests[name], f"{name}: digest mismatch")
        if name == "review.txt":
            review_bounds = index_review_bounds(data)
            continue
        record = decode(data, name)
        require(all(record[key] == manifest[key] for key in ("run", "chain")), f"{name}: different run or chain")
        source = record["source"]
        require(identifier(source), f"{name}: invalid measurement source")
        require(source not in sources, "measurement sources must be distinct")
        sources.add(source)
        records[name] = record
    return manifest, records, review_bounds


def integer(row, key, minimum=0):
    value = row[key]
    require(type(value) is int and minimum <= value <= 2**63 - 1, f"{key}: invalid integer")
    return value


def windows(record, name):
    result = {}
    for row in record["windows"]:
        key = (row["phase"], row["direction"])
        require(key not in result, f"{name}: duplicate window")
        start, end = integer(row, "start_ns"), integer(row, "end_ns", 1)
        require(end > start, f"{name}: invalid monotonic window")
        result[key] = row
    require(set(result) == {(p, d) for p in PHASES for d in DIRECTIONS}, f"{name}: incomplete window matrix")
    for direction in DIRECTIONS:
        spans = sorted((row["start_ns"], row["end_ns"]) for (_, d), row in result.items() if d == direction)
        require(all(a[1] <= b[0] for a, b in zip(spans, spans[1:])), f"{name}/{direction}: overlapping windows")
    return result


def flows(row, protocols, label):
    result = {}
    for flow in row["flows"]:
        key = tuple(flow[key] for key in ("sub", "protocol", "transport", "flow"))
        sub, protocol, transport, alias = key
        require(identifier(sub) and identifier(alias) and protocol in protocols and transport in {"tcp", "udp"},
                f"{label}: invalid flow identity")
        require(key not in result, f"{label}: duplicate flow")
        result[key] = flow
    require(len({key[-1] for key in result}) == len(result), f"{label}: flow ID reused")
    return result


def max_min(demand, budget):
    target = {}
    for sub in sorted(demand, key=demand.get):
        share = min(demand[sub], Fraction(budget, len(demand) - len(target)))
        target[sub] = share
        budget -= share
    return target


def percentiles(row, prefix, active, label):
    count = integer(row, f"{prefix}_samples")
    if not active:
        require(count == 0 and all(row[f"{prefix}_{p}_ns"] is None for p in ("p95", "p99")),
                f"{label}: unexpected {prefix} samples while idle")
        return [None, None]
    p95, p99 = (integer(row, f"{prefix}_{p}_ns") for p in ("p95", "p99"))
    require(count and p95 <= p99, f"{label}: invalid {prefix} samples/percentiles")
    return [p95, p99]


def check_policy(control, label, phase, users, budget_Bps):
    caps = control["applied_Bps"]
    require(isinstance(caps, dict) and all(identifier(sub) for sub in caps), f"{label}: invalid applied cap map")
    require(sum(integer(caps, sub, 1) for sub in caps) <= budget_Bps, f"{label}: applied caps exceed shared budget")
    if phase in FAULTS:
        before = control["before_fault_Bps"]
        require(isinstance(before, dict) and set(before) == set(caps), f"{label}: no retained safe policy")
        require(control["mode"] == "hold_last_safe" and set(users) <= set(caps)
                and all(integer(before, sub, 1) == caps[sub] for sub in caps), f"{label}: no retained safe policy")
    else:
        mode = {"baseline": "no_adapter", "policy_disabled": "disabled"}.get(phase, "enabled")
        require(control["mode"] == mode, f"{label}: expected {mode} policy")
        if phase in {"baseline", "policy_disabled", "uncongested", "load_removed"}:
            require(not caps, f"{label}: artificial per-user caps")
        else:
            require(set(users) <= set(caps), f"{label}: missing effective applied caps")
    return caps


def _ratio(value):
    return {"numerator": value.numerator, "denominator": value.denominator}


def check_limiter(manifest, records, *, explain=False):
    role_windows = [windows(records[name], name) for name in FILES[:4]]
    protocols = set(manifest["artifacts"]) - {"panel"}
    configuration = records["limiter.json"]
    rolling = integer(configuration, "rolling_ns", 1)
    require(rolling >= integer(configuration, "tick_ns", 1), "rolling window shorter than tick")
    entry, exit_ = (integer(configuration, f"{name}_util_ppm", 1) for name in ("entry", "exit"))
    require(exit_ < entry <= PPM, "invalid saturation hysteresis")
    for name in ("entry", "exit"):
        integer(configuration, f"{name}_intervals", 1)
    tolerance = Fraction(integer(configuration, "fairness_tolerance_ppm"), PPM)
    require(tolerance < Fraction(1, 2), "fairness tolerance cannot distinguish equal share from starvation")
    result = {}
    separates_policies = {}
    for phase, direction in sorted(role_windows[0]):
        label = f"{phase}/{direction}"
        sender, receiver, physical, control = (table[phase, direction] for table in role_windows)
        require(all((row["start_ns"], row["end_ns"]) == (sender["start_ns"], sender["end_ns"])
                    for row in (receiver, physical, control)), f"{label}: unaligned windows")
        duration_ns = sender["end_ns"] - sender["start_ns"]
        duration = Fraction(duration_ns, NS)
        if phase in FAIRNESS | {"baseline", "policy_disabled"}:
            require(duration_ns >= rolling, f"{label}: short steady-state sample")
        sent, received = (flows(row, protocols, label) for row in (sender, receiver))
        require(set(sent) == set(received), f"{label}: unmatched endpoint flow coverage")
        demand, goodput, active_flows = Counter(), Counter(), Counter()
        observed_pairs, protocols_by_sub = set(), defaultdict(set)
        for key, flow in sent.items():
            endpoint = received[key]
            offered, written, delivered = (integer(flow, "offered_B", 1), integer(flow, "sent_B"),
                                           integer(endpoint, "goodput_B"))
            tx, rx = integer(flow, "packets"), integer(endpoint, "packets")
            require(delivered <= written <= offered and rx <= tx and bool(delivered) == bool(rx)
                    and bool(written) == bool(tx), f"{label}: inconsistent endpoint counters")
            sub, protocol, transport, _ = key
            demand[sub] += offered
            goodput[sub] += delivered
            if delivered:
                active_flows[sub] += 1
                observed_pairs.add((protocol, transport))
                protocols_by_sub[sub].add(protocol)

        limits = configuration["limits"][direction]
        technical_Bps = integer(limits, "technical_Bps")
        budget_Bps = integer(limits, "budget_Bps", 1) - technical_Bps
        wire_Bps = integer(limits, "wire_limit_Bps", 1)
        require(0 < budget_Bps <= wire_Bps, f"{label}: inconsistent directional capacities")
        budget = budget_Bps * duration
        require(bool(demand) == (phase != "load_removed"), f"{label}: missing load or not idle")
        caps = check_policy(control, label, phase, demand, budget_Bps)
        total, wire, tech = sum(goodput.values()), integer(physical, "wire_B"), integer(physical, "technical_B")
        measured_error = integer(limits, "measurement_error_B")
        require(total + tech <= wire + measured_error and tech <= wire, f"{label}: inconsistent physical counters")
        require(tech <= technical_Bps * duration + measured_error, f"{label}: technical load exceeds reserved capacity")
        if phase not in {"baseline", "policy_disabled"}:
            delay = Fraction(integer(limits, "apply_delay_ns"), NS)
            slack = integer(limits, "bounded_burst_B") + budget_Bps * delay + measured_error
            require(total <= budget + slack, f"{label}: aggregate payload exceeds bound")
            require(wire <= wire_Bps * (duration + delay) + integer(limits, "wire_burst_B") + measured_error,
                    f"{label}: physical load exceeds bound")
            require(all(goodput[sub] <= cap * duration + slack for sub, cap in caps.items()),
                    f"{label}: per-user applied cap exceeded")
        else:
            require(total and total >= budget * (1 - tolerance), f"{label}: baseline cannot exercise capacity")

        contended = set(control["contended_users"])
        require(contended <= demand.keys(), f"{label}: unknown backlog identity")
        if phase in {"saturated", "recovery"}:
            require(len(demand) >= 2 and contended == demand.keys() and min(demand.values()) > budget / len(demand),
                    f"{label}: missing saturated offered demand/backlog")
        if phase == "saturated":
            require(any(seen == protocols for seen in protocols_by_sub.values()),
                    f"{label}: no shared canonical sub across scoped protocols")
            require(max(active_flows.values(), default=0) >= 2 and len(set(active_flows.values())) > 1
                    and observed_pairs == {(p, t) for p in protocols for t in ("tcp", "udp")},
                    f"{label}: missing unequal alias counts or scoped TCP/UDP coverage")
        if phase == "single":
            require(len(demand) == 1 and sum(demand.values()) > budget and contended == demand.keys(),
                    f"{label}: missing single-user saturation")
        if phase == "redistribution":
            require(len(demand) >= 2 and 0 < min(demand.values()) < budget / len(demand)
                    and sum(demand.values()) > budget and bool(contended), f"{label}: missing asymmetric demand")
        if phase == "uncongested":
            require(sum(demand.values()) < budget and not contended, f"{label}: not uncongested")
        if phase == "burst":
            require(duration_ns < rolling and sum(demand.values()) > budget and total > 0, f"{label}: missing short burst")
        user_targets = per_flow_by_user = None
        if phase in FAIRNESS:
            user_targets = max_min(demand, budget)
            for sub, target in user_targets.items():
                deviation = abs(goodput[sub] - target)
                allowed = tolerance * target
                require(goodput[sub] > 0 and deviation - measured_error <= allowed,
                        f"{label}: max-min goodput mismatch")
                require(deviation + measured_error <= allowed,
                        f"{label}: max-min evidence inconclusive at declared measurement error")
            if phase == "saturated":
                # Model the alternative on offered demand, not on observed goodput.
                flow_targets = max_min({key: flow["offered_B"] for key, flow in sent.items()}, budget)
                per_flow_by_user = Counter()
                for key, target in flow_targets.items():
                    per_flow_by_user[key[0]] += target
                separates_policies[direction] = any(
                    abs(per_flow_by_user[sub] - target) > tolerance * target + measured_error
                    for sub, target in user_targets.items()
                )
        packets, lost = integer(physical, "packets"), integer(physical, "lost_packets")
        require(lost <= packets and (not demand or packets > 0), f"{label}: invalid independent loss counters")
        stabilization = None if phase == "load_removed" else integer(control, "stabilization_ns")
        require(stabilization is None or stabilization <= duration_ns, f"{label}: stabilization outside measured window")
        result[label] = {"duration_ns": duration_ns, "offered_B": dict(demand), "goodput_B": dict(goodput),
                         "wire_B": wire, "technical_B": tech, "packets": packets, "lost_packets": lost,
                         "latency_p95_p99_ns": percentiles(receiver, "latency", bool(total), label),
                         "queue_p95_p99_ns": percentiles(control, "queue", bool(demand), label),
                         "cpu_ns": integer(control, "cpu_ns"), "rss_bytes": integer(control, "rss_bytes", 1),
                         "disconnects": integer(control, "disconnects"), "stabilization_ns": stabilization}
        if explain:
            comparison = {"budget_B": _ratio(budget), "applied_Bps": dict(caps)}
            if user_targets is not None:
                comparison["canonical_B"] = {sub: _ratio(target) for sub, target in user_targets.items()}
            if per_flow_by_user is not None:
                comparison["per_flow_B"] = {sub: _ratio(target) for sub, target in per_flow_by_user.items()}
            result[label]["comparison"] = comparison
    for direction in DIRECTIONS:
        require(separates_policies[direction], f"saturated/{direction}: max-min evidence inconclusive: "
                "cannot distinguish equal-per-flow from canonical-user fairness at declared tolerance and measurement error")
    return result


def index_trials(record):
    result = {}
    for trial in record["trials"]:
        case = trial["case"]
        require(case in BYTE_CASES and case not in result, "unknown or duplicate byte trial")
        result[case] = trial
    require(set(result) == BYTE_CASES, "missing required byte trial")
    return result


def reservation(row, label, grant):
    before, after = row["span_B"], row["span_after_B"]
    require(all(isinstance(span, list) and len(span) == 2 and all(type(n) is int for n in span)
                for span in (before, after)), f"{label}: invalid byte reservation interval")
    lo, hi = before
    require(0 <= lo < hi <= grant, f"{label}: reservation outside grant")
    require(before == after, f"{label}: reservation altered after stop/fault")
    return lo, hi


def check_hard_trace(trace, label, capacity, before, trigger):
    emit_ns, persisted, emitted = -1, 0, 0
    previous_persist_ns = -1
    exhausted_ns = None
    for row in trace:
        p_ns, e_ns = integer(row, "persist_ns"), integer(row, "emit_ns")
        p, e = integer(row, "persisted_B", 1), integer(row, "emitted_B", 1)
        require(previous_persist_ns <= p_ns < e_ns and emit_ns < e_ns <= trigger
                and persisted <= p <= capacity and emitted < e <= p
                and (p == persisted or p_ns > previous_persist_ns),
                f"{label}: emission without prior persistent debit")
        if persisted < capacity == p:
            exhausted_ns = p_ns
        previous_persist_ns, emit_ns, persisted, emitted = p_ns, e_ns, p, e
    require(persisted == capacity and emitted == before, f"{label}: hard trace does not reconcile with independent bytes")
    return exhausted_ns


def check_executor(policy, measurement, label, capacity, method, observation_ns, fault_ns, review_bounds):
    trigger, detect, stop, end = (integer(measurement, key)
                                  for key in ("trigger_ns", "detected_ns", "stopped_ns", "end_ns"))
    require(trigger <= detect <= stop < end and end - stop >= observation_ns,
            f"{label}: invalid or short cutoff observation interval")
    require(integer(measurement, "attempted_after_B") > 0, f"{label}: stop not challenged by demand")
    require(integer(measurement, "emitted_after_B") == 0, f"{label}: traffic escaped after stop")
    before, tail = integer(measurement, "emitted_before_B", 1), integer(measurement, "tail_B")
    margin = integer(policy, "margin_B")
    result = {}
    if method == "hard":
        require(margin == 0 and tail == 0 and before == capacity, f"{label}: hard gate not exhausted or leaked bytes")
        exhausted_ns = check_hard_trace(policy["trace"], label, capacity, before, trigger)
        require(fault_ns is None or fault_ns < exhausted_ns,
                f"{label}: fault not witnessed before hard reservation exhaustion")
        required_margin = 0
    else:
        ref = policy["bound_ref"]
        require(policy["bound_kind"] == "enforced_physical" and identifier(ref),
                f"{label}: no enforceable physical upper bound")
        require(ref in review_bounds, f"{label}: bound_ref {ref} not found in review.txt")
        result["bound_review"] = {"file": "review.txt", "line": review_bounds[ref], "ref": ref,
                                  "status": "INDEPENDENT_REVIEW_REQUIRED"}
        rate = integer(policy, "max_Bps", 1)
        detection = integer(policy, "detection_bound_ns", 1)
        stopping = integer(policy, "stop_bound_ns", 1)
        queued = integer(policy, "queued_inflight_B")
        required_margin = ceil(Fraction(rate * (detection + stopping), NS)) + queued
        require(required_margin <= margin < capacity, f"{label}: margin below conservative bound ({required_margin} B) or no usable bytes")
        require(detect - trigger <= detection and stop - detect <= stopping,
                f"{label}: observed detection or stop exceeds bound")
        require(before == capacity - margin, f"{label}: exhaustion not measured at reserved cutoff")
        observed_bound = ceil(Fraction(rate * (stop - trigger), NS)) + queued
        require(tail <= min(observed_bound, margin), f"{label}: tail exceeds physical bound or reserved margin")
    require(before + tail <= capacity, f"{label}: emitted bytes exceed reservation")
    return {**result, "emitted_B": before + tail, "reserved_margin_B": margin, "required_margin_B": required_margin,
            "detect_ns": detect - trigger, "stop_ns": stop - detect, "tail_B": tail}


def check_bytes(manifest, state, observation, observation_ns, review_bounds):
    method = state["method"]
    if method == "pending":
        require(identifier(state["reason"]), "finite mode PENDING: missing reason code")
        raise EvidenceError(f"finite mode PENDING: {state['reason']}")
    require(method in {"hard", "measured_margin", "mixed"}, "unsupported byte enforcement method")
    trials, observed = index_trials(state), index_trials(observation)
    expected = {f"{p}/{d}" for p in set(manifest["artifacts"]) - {"panel"} for d in DIRECTIONS}
    grants = set()
    result = {}
    for case in sorted(BYTE_CASES):
        trial, obs = trials[case], observed[case]
        grant_id, grant = trial["grant"], integer(trial, "grant_B", 1)
        require(identifier(grant_id) and grant_id not in grants and grant_id == obs["grant"],
                f"{case}: invalid, reused or mismatched trial grant")
        require(identifier(trial["sub"]) and trial["sub"] == obs["sub"], f"{case}: canonical byte identity mismatch")
        grants.add(grant_id)
        require(trial["grant_after"] == grant_id and integer(trial, "newly_issued_B") == 0,
                f"{case}: grant reissued or extended")
        executors, independent = trial["executors"], obs["executors"]
        require(isinstance(executors, dict) and isinstance(independent, dict)
                and set(executors) == set(independent) == expected, f"{case}: incomplete byte executor coverage")
        fault_ns = obs["fault_ns"] if case == "exhaustion" else integer(obs, "fault_ns")
        if case == "exhaustion":
            require(fault_ns is None, "exhaustion: unexpected fault")
        else:
            require(fault_ns < min(integer(row, "trigger_ns") for row in independent.values()),
                    f"{case}: fault not witnessed before cutoff")
        spans = {key: reservation(executors[key], f"{case}/{key}", grant) for key in expected}
        ordered = sorted(spans.values())
        require(all(a[1] <= b[0] for a, b in zip(ordered, ordered[1:])), f"{case}: overlapping executor reservations")
        require(sum(hi - lo for lo, hi in ordered) == grant, f"{case}: trial did not reserve the full grant")
        metrics = {}
        for key, (lo, hi) in sorted(spans.items()):
            selected = executors[key]["method"] if method == "mixed" else method
            require(selected in {"hard", "measured_margin"}, f"{case}/{key}: unsupported executor method")
            metrics[key] = check_executor(executors[key], independent[key], f"{case}/{key}", hi - lo,
                                          selected, observation_ns, fault_ns, review_bounds)
            metrics[key]["method"] = selected
        result[case] = {"grant_B": grant, "executors": metrics,
                        **{field: sum(row[field] for row in metrics.values())
                           for field in ("emitted_B", "reserved_margin_B", "required_margin_B")}}
    require(all(len({trial["executors"][key]["method"] for trial in result.values()}) == 1 for key in expected),
            "byte method changed between trials")
    return result


def validate(bundle, allow_fixture=False, *, explain=False):
    manifest, records, review_bounds = load_bundle(bundle, allow_fixture)
    return {"verdict": "NON_RUNTIME_FIXTURE" if manifest["kind"] == "test_fixture" else "REVIEW_REQUIRED",
            "run": manifest["run"], "chain": manifest["chain"], "l0_run_ref": manifest["l0_run_ref"],
            "artifacts": manifest["artifacts"],
            "ce_commit": manifest["ce_commit"], "s01_commit": manifest["s01_commit"],
            "review_sha256": manifest["digests"]["review.txt"],
            "limiter": check_limiter(manifest, records, explain=explain),
            "byte": check_bytes(manifest, records["byte.json"], records["byte_observed.json"],
                                integer(records["limiter.json"], "rolling_ns", 1), review_bounds)}


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("bundle", type=Path)
    parser.add_argument("--fixture", action="store_true", help="allow explicit non-runtime fixtures")
    args = parser.parse_args(argv)
    try:
        print(json.dumps(validate(args.bundle, args.fixture), sort_keys=True))
    except (OSError, KeyError, TypeError, ValueError, RecursionError) as error:
        print(f"W07P NOT READY: {error}", file=sys.stderr)
        return 2
    return 0


if __name__ == "__main__":
    sys.exit(main())
