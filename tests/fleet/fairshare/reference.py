"""Synthetic E06 rate-policy oracle. Not a shaper or a CE wire contract."""

from collections import defaultdict, deque
from collections.abc import Iterable, Mapping
from dataclasses import dataclass

TICK_NS = 1_000_000_000
WINDOW_TICKS = 5
ENTRY_PERCENT, ENTRY_TICKS = 90, 3
EXIT_PERCENT, EXIT_TICKS = 70, 5
PROTOCOLS = frozenset({"VLESS", "AWG", "WG"})


def _nonnegative_int(value):
    return type(value) is int and value >= 0


def max_min(budget_Bps: int, demand_Bps: Mapping[str, int]) -> dict[str, int]:
    """Integer water filling; ties for leftover units go by canonical ID."""
    if not _nonnegative_int(budget_Bps) or not all(
        isinstance(sub, str) and sub and _nonnegative_int(demand)
        for sub, demand in demand_Bps.items()
    ):
        raise ValueError("max-min requires nonnegative integer rates and canonical IDs")

    ordered = sorted(demand_Bps, key=lambda sub: (demand_Bps[sub], sub))
    rates = {}
    remaining = budget_Bps
    for i, sub in enumerate(ordered):
        share, extra = divmod(remaining, len(ordered) - i)
        if demand_Bps[sub] <= share:
            rates[sub] = demand_Bps[sub]
            remaining -= rates[sub]
        else:
            # All remaining demands are >= share + 1, so at most one
            # extra unit each spends the exact remainder without overshoot.
            for j, unsatisfied in enumerate(sorted(ordered[i:])):
                rates[unsatisfied] = share + (j < extra)
            break
    return {sub: rates[sub] for sub in sorted(demand_Bps)}


@dataclass(frozen=True)
class Binding:
    protocol: str
    alias: str
    subscription: str | None  # None marks a trusted technical binding.


@dataclass(frozen=True)
class DirectionConfig:
    chain: str
    direction: str
    real: str
    capacity_Bps: int
    bindings: tuple[Binding, ...]


@dataclass(frozen=True)
class AliasRead:
    protocol: str
    alias: str
    offered_B: int
    achieved_B: int
    backlog_B: int
    queued: bool


@dataclass(frozen=True)
class Frame:
    chain: str
    direction: str
    real: str
    end_ns: int
    reads: tuple[AliasRead, ...]
    complete: bool = True


@dataclass(frozen=True)
class Policy:
    mode: str  # "unshaped" is an explicit confirmed absence of artificial caps.
    budget_Bps: int
    rates_Bps: tuple[tuple[str, int], ...]


@dataclass(frozen=True)
class Decision:
    health: str
    reason: str | None
    policy: Policy | None  # None is unknown, never an instruction to unshape/deny.


class FairShare:
    """Independent decision state per (chain, direction) on the assigned real."""

    def __init__(self, configs: Iterable[DirectionConfig]):
        self._states = {}
        reals = {}
        for config in configs:
            key = (config.chain, config.direction)
            if (not config.chain or not config.real or config.direction not in ("up", "down")
                    or not _nonnegative_int(config.capacity_Bps) or not config.capacity_Bps):
                raise ValueError("invalid chain/direction/real or capacity")
            if key in self._states or reals.setdefault(config.chain, config.real) != config.real:
                raise ValueError("one assigned real per chain and one config per direction")
            self._states[key] = _DirectionState(config)

    def step(self, chain: str, direction: str, tick_ns: int, frame: Frame | None = None) -> Decision:
        """Evaluate one scheduled tick; pass None when that scope has no frame."""
        return self._states[chain, direction].step(tick_ns, frame)


class _DirectionState:
    def __init__(self, config: DirectionConfig):
        self.scope = (config.chain, config.direction, config.real)
        self.capacity_Bps = config.capacity_Bps
        self.bindings = {}
        for binding in config.bindings:
            key = binding.protocol, binding.alias
            if (binding.protocol not in PROTOCOLS or not isinstance(binding.alias, str)
                    or not binding.alias or key in self.bindings
                    or (binding.subscription is not None
                        and not (isinstance(binding.subscription, str) and binding.subscription))):
                raise ValueError("invalid or duplicate alias binding")
            self.bindings[key] = binding.subscription
        self.highwater_ns = None
        self.aligned_tick_ns = None
        self.window = deque(maxlen=WINDOW_TICKS)
        self.streak = 0
        self.policy = None

    def _degraded(self, reason: str) -> Decision:
        health = "startup_degraded" if self.policy is None else "hold_last_safe"
        return Decision(health, reason, self.policy)

    def _fault(self, reason: str) -> Decision:
        # A hole cannot contribute a zero interval or preserve a threshold streak.
        self.window.clear()
        self.streak = 0
        return self._degraded(reason)

    def _clock_fault(self, tick_ns: int) -> str | None:
        if not _nonnegative_int(tick_ns) or tick_ns < TICK_NS:
            return "invalid_tick"
        if self.highwater_ns is not None and tick_ns <= self.highwater_ns:
            return "clock_nonmonotonic"
        self.highwater_ns = tick_ns
        if self.aligned_tick_ns is None:
            return None
        elapsed = tick_ns - self.aligned_tick_ns
        if elapsed % TICK_NS:
            return "off_grid"
        self.aligned_tick_ns = tick_ns
        return "tick_gap" if elapsed != TICK_NS else None

    def _aggregate(self, reads: tuple[AliasRead, ...]) -> tuple[dict[str, int], int, bool] | None:
        offered = defaultdict(int)
        achieved = defaultdict(int)
        seen = set()
        technical_B = 0
        queued = False
        for row in reads:
            key = row.protocol, row.alias
            if (key not in self.bindings or key in seen or type(row.queued) is not bool
                    or not all(_nonnegative_int(n) for n in (row.offered_B, row.achieved_B, row.backlog_B))):
                return None
            seen.add(key)
            subscription = self.bindings[key]
            if subscription is None:
                technical_B += row.achieved_B
                continue
            queued |= row.queued or row.backlog_B > 0
            offered[subscription] += row.offered_B + row.backlog_B
            achieved[subscription] += row.achieved_B
        if len(seen) != len(self.bindings):
            return None
        demand = {sub: max(offered[sub], achieved[sub]) for sub in offered}
        active = {sub: value for sub, value in demand.items() if value > 0}
        return active, max(0, self.capacity_Bps - technical_B), queued

    def step(self, tick_ns: int, frame: Frame | None) -> Decision:
        clock_fault = self._clock_fault(tick_ns)
        if clock_fault is not None:
            return self._fault(clock_fault)
        if frame is None:
            return self._fault("missing_frame")
        if (frame.chain, frame.direction, frame.real) != self.scope:
            return self._fault("wrong_scope")
        if not _nonnegative_int(frame.end_ns) or frame.end_ns != tick_ns:
            return self._fault("unaligned_sample")
        interval = self._aggregate(frame.reads) if frame.complete is True else None
        if interval is None:
            return self._fault("partial_frame")
        if self.aligned_tick_ns is None:
            # Only a valid frame may establish the grid; clock high-water is independent.
            self.aligned_tick_ns = tick_ns

        demand, budget, queued = interval
        self.window.append((sum(demand.values()), budget))
        if len(self.window) < WINDOW_TICKS:
            return self._degraded("warming_window")

        numerator = 100 * sum(offered for offered, _ in self.window)
        denominator = sum(usable for _, usable in self.window)
        shaped = self.policy is not None and self.policy.mode == "shaped"
        if shaped:
            vote = not queued and numerator < EXIT_PERCENT * denominator
            threshold = EXIT_TICKS
        else:
            vote = numerator > 0 and numerator >= ENTRY_PERCENT * denominator
            threshold = ENTRY_TICKS
        self.streak = self.streak + 1 if vote else 0
        if self.streak == threshold:
            shaped = not shaped
            self.streak = 0

        rates = tuple(max_min(budget, demand).items()) if shaped else ()
        self.policy = Policy("shaped" if shaped else "unshaped", budget, rates)
        return Decision("ready", None, self.policy)
