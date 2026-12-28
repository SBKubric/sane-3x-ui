#!/usr/bin/env python3
"""Check sanitized W08A evidence from stdin without accessing the lab."""

import json
import re
import sys


MAX_BYTES = 256 * 1024
MAX_INT = (1 << 63) - 1
ROLES = ("edge", "bridge", "real")
CHAINS = ("A", "B")


class Invalid(ValueError):
    """An invalid bundle; messages must not contain input values."""


def require(condition, where, reason):
    if not condition:
        raise Invalid(f"{where}: {reason}")


def fields(value, where, *names):
    require(isinstance(value, dict) and value.keys() == set(names), where, "wrong fields")


def alias(value, kind, where):
    require(isinstance(value, str) and re.fullmatch(kind + r"-[1-9][0-9]{0,8}", value),
            where, f"invalid {kind} alias")


def integer(value, where, minimum=0):
    require(type(value) is int and minimum <= value <= MAX_INT, where, "expected bounded integer")
    return value


def unique(seen, value, where, reason):
    require(value not in seen, where, reason)
    seen.add(value)


class Bundle:
    def __init__(self, value):
        fields(value, "bundle", "schema", "origin", "run", "clock", "candidate", "subject",
               "method", "sources", "plan", "paths", "rounds")
        require(value["schema"] == "w08a-v1", "bundle.schema", "unsupported schema")
        require(value["origin"] in ("lab", "synthetic"), "bundle.origin", "unknown origin")
        for key in ("run", "clock", "candidate", "subject", "method"):
            alias(value[key], key, f"bundle.{key}")
        self.value = value
        self.records = set()
        self.attempts = set()
        self.refresh = {}
        self.sources = value["sources"]
        fields(self.sources, "sources", "topology", "fault", "probe")
        for role, name in self.sources.items():
            alias(name, "source", f"sources.{role}")
        require(len(set(self.sources.values())) == len(self.sources), "sources", "shared source alias")
        self.paths = value["paths"]
        self.check_paths()
        plan = value["plan"]
        fields(plan, "plan", "at_ms", "max_gap_ms", "evidence")
        self.receipt(plan["evidence"], "topology", "plan.evidence")
        self.max_gap_ms = integer(plan["max_gap_ms"], "plan.max_gap_ms", minimum=1)
        self.latest_end = integer(plan["at_ms"], "plan.at_ms")
        self.earliest_end = None  # The first baseline may follow any amount of setup time.

    def check_paths(self):
        fields(self.paths, "paths", *CHAINS)
        nodes, domains, clients, profiles = set(), set(), set(), set()
        for chain in CHAINS:
            path = self.paths[chain]
            where = f"paths.{chain}"
            fields(path, where, *ROLES, "domain", "client", "profile")
            for role in ROLES:
                alias(path[role], "node", f"{where}.{role}")
                unique(nodes, path[role], "paths", "repeated data-plane node")
            for kind, seen in (("domain", domains), ("client", clients), ("profile", profiles)):
                alias(path[kind], kind, f"{where}.{kind}")
                reason = "shared failure domain" if kind == "domain" else f"shared {kind} alias"
                unique(seen, path[kind], "paths", reason)

    def receipt(self, evidence, role, where):
        fields(evidence, where, "source", "record", "run", "clock", "origin")
        require(evidence["source"] == self.sources[role]
                and all(evidence[k] == self.value[k] for k in ("run", "clock", "origin")),
                where, "wrong run, clock, origin or source")
        alias(evidence["record"], "record", f"{where}.record")
        unique(self.records, evidence["record"], where, "duplicate evidence record")

    def advance(self, start, earliest_end, latest_end, where):
        require(start > self.latest_end, where, "timestamps overlap or are out of order")
        anchor = start if self.earliest_end is None else self.earliest_end
        require(latest_end - anchor <= self.max_gap_ms, where, "sampling gap exceeds planned limit")
        self.earliest_end, self.latest_end = earliest_end, latest_end

    def probe(self, record, chain, state, where):
        fields(record, where, "start_ms", "end_ms", "attempt", "subject", "client", "profile",
               "method", "refresh_count", "state", "nodes", "evidence")
        self.receipt(record["evidence"], "probe", f"{where}.evidence")
        alias(record["attempt"], "attempt", f"{where}.attempt")
        unique(self.attempts, record["attempt"], where, "duplicate attempt")
        path = self.paths[chain]
        identity = (self.value["subject"], path["client"], path["profile"], self.value["method"])
        require(tuple(record[k] for k in ("subject", "client", "profile", "method")) == identity,
                where, "identity, profile or method changed")
        refresh = integer(record["refresh_count"], f"{where}.refresh_count")
        require(refresh == self.refresh.setdefault(chain, refresh), where, "profile refresh counter changed")
        require(record["state"] == state, where, "unexpected probe state")
        nodes = [path[role] for role in (ROLES if state == "up" else ("edge",))]
        require(record["nodes"] == nodes, where, "wrong observed path")
        start = integer(record["start_ms"], f"{where}.start_ms")
        end = integer(record["end_ms"], f"{where}.end_ms")
        require(start < end, where, "invalid attempt interval")
        return start, end

    def pair(self, samples, where, affected=None):
        fields(samples, where, *CHAINS)
        intervals = {chain: self.probe(samples[chain], chain, "down" if chain == affected else "up",
                                       f"{where}.{chain}") for chain in CHAINS}
        starts, ends = zip(*intervals.values())
        require(max(starts) < min(ends), where, "paired attempts do not overlap")
        self.advance(min(starts), min(ends), max(ends), where)
        return {chain: interval[1] for chain, interval in intervals.items()}

    def marker(self, event, chain, link_state, where):
        fields(event, where, "at_ms", "chain", "edge", "bridge", "link_state", "evidence")
        self.receipt(event["evidence"], "fault", f"{where}.evidence")
        path = self.paths[chain]
        observed = tuple(event[k] for k in ("chain", "edge", "bridge", "link_state"))
        require(observed == (chain, path["edge"], path["bridge"], link_state),
                where, "wrong fault target or link state")
        at = integer(event["at_ms"], f"{where}.at_ms")
        self.advance(at, at, at, where)
        return at

    def check_rounds(self):
        rounds = self.value["rounds"]
        require(type(rounds) is list and len(rounds) == 2, "rounds", "expected exactly two rounds")
        recovery = {}
        for index, (chain, round_data) in enumerate(zip(CHAINS, rounds)):
            where = f"rounds[{index}]"
            fields(round_data, where, "baseline", "apply", "during", "restore", "recovery")
            self.pair(round_data["baseline"], f"{where}.baseline")
            self.marker(round_data["apply"], chain, "down", f"{where}.apply")
            during = round_data["during"]
            require(type(during) is list and len(during) >= 2, f"{where}.during",
                    "expected at least two paired observations")
            for i, samples in enumerate(during):
                self.pair(samples, f"{where}.during[{i}]", affected=chain)
            restored = self.marker(round_data["restore"], chain, "up", f"{where}.restore")
            finished = self.pair(round_data["recovery"], f"{where}.recovery")
            recovery[chain] = finished[chain] - restored
        return recovery


def no_duplicate_keys(pairs):
    result = {}
    for key, value in pairs:
        require(key not in result, "input", "duplicate JSON key")
        result[key] = value
    return result


def bad_constant(_):
    raise Invalid("input: invalid JSON")


def read_bundle():
    raw = sys.stdin.buffer.read(MAX_BYTES + 1)
    require(len(raw) <= MAX_BYTES, "input", "exceeds 256 KiB")
    try:
        return json.loads(raw.decode("utf-8"), object_pairs_hook=no_duplicate_keys,
                          parse_constant=bad_constant)
    except Invalid:
        raise
    except (ValueError, RecursionError):
        raise Invalid("input: invalid JSON") from None


def main():
    try:
        bundle = Bundle(read_bundle())
        recovery = bundle.check_rounds()
    except (Invalid, OSError) as exc:
        print(json.dumps({"verdict": "INVALID", "accepted": False,
                          "error": str(exc) if isinstance(exc, Invalid) else "input: read failed"}))
        return 2
    synthetic = bundle.value["origin"] == "synthetic"
    print(json.dumps({"verdict": "SYNTHETIC_ONLY" if synthetic else "REVIEW_REQUIRED",
                      "accepted": False, "recovery_after_restore_ms": recovery}))
    return 3 if synthetic else 4


if __name__ == "__main__":
    raise SystemExit(main())
