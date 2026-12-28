"""Stage 2 descriptive statistics for complete AB/BA measurement windows."""

from fractions import Fraction
from math import lcm
import random
from statistics import median


BOOTSTRAP_DRAWS = 10_000
CEILING = Fraction(11, 10)
METHOD_VERSION = "window-percentile-bootstrap-v2"


def bootstrap_windows(seed, window_count, draws=BOOTSTRAP_DRAWS):
    """Each resampling unit contains the two opposite-order pairs."""
    randomizer = random.Random(f"causalatch-shadow-v1-bootstrap:{seed}")
    return [tuple(randomizer.randrange(window_count) for _ in range(window_count)) for _ in range(draws)]


def median_mad(values):
    midpoint = median(values)
    return midpoint, median(abs(value - midpoint) for value in values)


def summary(values):
    midpoint, mad = median_mad(values)
    return {"median": float(midpoint), "mad": float(mad), "min": float(min(values)), "max": float(max(values))}


def percent_change(before, after):
    return None if before == 0 else 100 * (after / before - 1)


def interval(values):
    ordered = sorted(values)
    count = len(ordered)
    # Nearest rank for 2.5% and 97.5%. Index selection is exact.
    return [ordered[(count * quantile - 1) // 1000] for quantile in (25, 975)]


def median_sum(values):
    ordered = sorted(values)
    mid = len(ordered) // 2
    return ordered[mid - 1] + ordered[mid]


def analyze_metric(pairs, draws):
    """Compute the ratio-of-medians estimand without rounding the threshold comparison."""
    before = [pair["A"] for pair in pairs]
    after = [pair["B"] for pair in pairs]
    differences = [b - a for a, b in zip(before, after)]
    pct = [percent_change(a, b) for a, b in zip(before, after)]
    midpoint, mad = median_mad(differences)
    # MAD=0 flags any deviation from the common center; flags never filter data.
    points = [dict(window=p["window"], order=p["order"], A=float(p["A"]), B=float(p["B"]),
                   A_exact=str(p["A"]), B_exact=str(p["B"]),
                   delta=float(delta), delta_percent=float(change) if change is not None else None,
                   above_ceiling=p["B"] > CEILING * p["A"],
                   outlier=abs(delta - midpoint) > 3 * mad)
              for p, delta, change in zip(pairs, differences, pct)]

    order_effect = {}
    for order in ("AB", "BA"):
        indexes = [i for i, pair in enumerate(pairs) if pair["order"] == order]
        percentages = [pct[i] for i in indexes if pct[i] is not None]
        order_effect[order] = {"pair_count": len(indexes),
                               "delta": summary([differences[i] for i in indexes]),
                               "delta_percent": summary(percentages) if percentages else None}
    order_effect["BA_minus_AB_median_delta"] = float(
        median(d for p, d in zip(pairs, differences) if p["order"] == "BA") -
        median(d for p, d in zip(pairs, differences) if p["order"] == "AB"))

    # A common integer scale keeps bootstrap arithmetic exact and avoids sorting Fractions 10,000 times.
    scale = lcm(*(value.denominator for value in before + after))
    a = [int(value * scale) for value in before]
    b = [int(value * scale) for value in after]
    changes = [candidate - baseline for baseline, candidate in zip(a, b)]
    contrasts, ratios, paired_deltas = [], [], []
    for windows in draws:
        selected = [i for window in windows for i in (2 * window, 2 * window + 1)]
        baseline = median_sum(a[i] for i in selected)
        candidate = median_sum(b[i] for i in selected)
        contrasts.append(CEILING.denominator * candidate - CEILING.numerator * baseline)
        paired_deltas.append(median_sum(changes[i] for i in selected))
        if baseline:
            ratios.append(candidate / baseline)
    lower, upper = interval(contrasts)
    status = "within_ceiling" if upper <= 0 else "above_ceiling" if lower > 0 else "inconclusive"
    baseline_median, candidate_median = median(before), median(after)
    ratio = None if baseline_median == 0 else float(candidate_median / baseline_median)
    defined_pct = [change for change in pct if change is not None]
    blocks = []
    for first in (1, 9, 17):
        indexes = [i for i, pair in enumerate(pairs) if first <= pair["window"] < first + 8]
        a_median = median(before[i] for i in indexes)
        b_median = median(after[i] for i in indexes)
        contrast = b_median - CEILING * a_median
        blocks.append({"first_window": first, "last_window": first + 7, "pairs": len(indexes),
                       "delta": summary([differences[i] for i in indexes]),
                       "ratio_of_medians": float(b_median / a_median) if a_median else None,
                       "contrast": float(contrast), "point_above_ceiling": contrast > 0})
    return {
        "baseline": summary(before), "candidate": summary(after), "paired_delta": summary(differences),
        "paired_delta_percent": summary(defined_pct) if defined_pct else None,
        "ratio_of_medians": ratio,
        "contrast": float(candidate_median - CEILING * baseline_median),
        "contrast_interval": [bound / (2 * CEILING.denominator * scale) for bound in (lower, upper)],
        "ratio_interval": interval(ratios) if len(ratios) == len(draws) else None,
        "paired_delta_interval": [bound / (2 * scale) for bound in interval(paired_deltas)],
        "point_above_ceiling": candidate_median > CEILING * baseline_median,
        "above_ceiling_pair_count": sum(p["above_ceiling"] for p in points),
        "outlier_count": sum(p["outlier"] for p in points),
        "consistency": {"blocks": blocks, "mixed_block_point_decisions": len({
            block["point_above_ceiling"] for block in blocks}) > 1},
        "order_effect": order_effect, "pairs": points, "shadow_status": status,
    }
