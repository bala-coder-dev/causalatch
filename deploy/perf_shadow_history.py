"""Replay the preserved PERF-GATE-01 archive independently of the legacy evaluator."""

from fractions import Fraction
from statistics import median
import zipfile

from perf_shadow import INVENTORY_SHA, decode, digest, expected_groups, file_digest, parse_log
from perf_shadow_stats import CEILING, percent_change, summary


ARCHIVE_SHA = "84f294a89be1266f507312f1659d0ef1f06550f3d099a76d4da8a61401f3ff7a"
CANDIDATE = "4780aee443fdd41e7e1f93c01c7d21d9d7949bf7"
CAMPAIGNS = (1, 2, 3)
PAIRS = (1, 2, 3, 4, 5)
SIDES = ("baseline", "candidate")
TRIALS = {(c, p, side) for c in CAMPAIGNS for p in PAIRS for side in SIDES}
FIXTURES = {
    "code1_benchmark_test.go": "59c8b0dd8ff0ffe1c38a0e7801d1fd26762f124bcf787d94729bddfe99b39492",
    "phase5_benchmark_test.go": "449f487252ae454981240e10d29ef442bf3cfad31a38178ffc16402e9e334529",
    "reconciliation_benchmark_test.go": "705e03fa182fc78926159f9b651ece54edf1d451e2cf9992f506b65a2bbb11f0",
}
SUPPORT_FILES = {"collection.json", "results.json", "benchmark-summary.md", "contention.jsonl",
                 *(f"{side}-{build}-build.log" for side in SIDES for build in ("cli", "test"))}
THRESHOLD = {"numerator": CEILING.numerator, "denominator": CEILING.denominator, "inclusive": True}


def prefix(campaign, pair, side):
    return f"campaign-{campaign}-pair-{pair}-{side}"


def read_archive(path):
    expected = SUPPORT_FILES | {prefix(*trial) + suffix for trial in TRIALS
                                for suffix in (".log", "-small.log", "-memory.txt")}
    try:
        with zipfile.ZipFile(path) as archive:
            names = archive.namelist()
            if len(names) != len(set(names)) or set(names) != expected:
                raise ValueError("missing, duplicate, or unexpected historical archive entries")
            return {name: archive.read(name) for name in sorted(expected)}
    except zipfile.BadZipFile as err:
        raise ValueError(f"invalid historical archive: {err}") from err


def read_trials(files, collection, manifest):
    if (collection["policy"] != manifest["policy_version"]
            or collection["baseline"] != manifest["revisions"]["baseline"]
            or collection["candidate"] != CANDIDATE
            or collection["fixture_sha256"] != FIXTURES or collection["gomaxprocs"] != 2
            or collection["iterations_per_sample"] != {"small_runtime": 400, "other_cases": 200}):
        raise ValueError("historical collection identity or fixture metadata mismatch")
    groups = expected_groups(manifest)
    values = {}
    for trial in collection["trials"]:
        campaign, pair, side = key = (trial["campaign"], trial["pair"], trial["revision"])
        if (type(campaign) is not int or type(pair) is not int or key not in TRIALS or key in values
                or any(type(trial[k]) is not int or trial[k] != 0 for k in ("exit", "small_exit"))):
            raise ValueError(f"invalid or duplicate historical trial: {key}")
        stem = prefix(*key)
        values[key] = (parse_log(files[stem + "-small.log"].decode("utf-8-sig"), groups["small"], 400)
                       | parse_log(files[stem + ".log"].decode("utf-8-sig"), groups["large"], 200))
    if values.keys() != TRIALS:
        raise ValueError("incomplete historical trials")
    return values


def campaign_result(trials, metric, campaign):
    matched = [(trials[(campaign, p, "baseline")][metric], trials[(campaign, p, "candidate")][metric])
               for p in PAIRS]
    a, b = map(median, zip(*matched))
    change = percent_change(a, b)
    points = [{"pair": pair, "order": "AB" if (campaign + pair) % 2 == 0 else "BA",
               "baseline_exact": str(before), "candidate_exact": str(after),
               "delta": float(after - before), "above_ceiling": after > CEILING * before,
               "delta_percent": float(percent_change(before, after)) if before else None}
              for pair, (before, after) in zip(PAIRS, matched)]
    return {"campaign": campaign, "baseline_median": float(a), "candidate_median": float(b),
            "baseline_exact": str(a), "candidate_exact": str(b),
            "change_percent": float(change) if change is not None else None,
            "point_above_ceiling": b > CEILING * a,
            "paired_delta": summary([after - before for before, after in matched]), "pairs": points}


def compare_receipt(archived, metrics, collection):
    if (archived["baseline"] != collection["baseline"] or archived["candidate"] != collection["candidate"]
            or archived["policy"] != collection["policy"] or archived["ceiling_percent"] != 10):
        raise ValueError("archived verdict provenance differs from collection")
    seen = set()
    for row in archived["metrics"]:
        identity = f"{row['case']}|{row['unit']}"
        if identity not in metrics or identity in seen:
            raise ValueError(f"unexpected or duplicate archived metric: {identity}")
        seen.add(identity)
        result = metrics[identity]
        if row["pass"] is not result["historical_two_of_three"]:
            raise ValueError(f"historical metric verdict mismatch: {identity}")
        for saved, actual in zip(row["campaigns"], result["campaigns"], strict=True):
            a, b = Fraction(actual["baseline_exact"]), Fraction(actual["candidate_exact"])
            change = percent_change(a, b)
            saved_change = saved["change_pct"]
            change_matches = (saved_change == "infinite" if a == 0 and b != 0
                              else Fraction(saved_change) == round(change or Fraction(0), 4))
            if (saved["campaign"] != actual["campaign"] or Fraction(saved["baseline"]) != a
                    or Fraction(saved["candidate"]) != b or saved["pass"] is not (b <= CEILING * a)
                    or not change_matches):
                raise ValueError(f"historical campaign verdict mismatch: {identity} campaign {actual['campaign']}")
    if seen != metrics.keys():
        raise ValueError("incomplete archived metric verdicts")
    if archived["performance_pass"] is not all(row["historical_two_of_three"] for row in metrics.values()):
        raise ValueError("historical aggregate verdict mismatch")


def replay(path, manifest):
    archive_hash = file_digest(path)
    if archive_hash != ARCHIVE_SHA:
        raise ValueError("archive SHA-256 differs from the preserved PERF-GATE-01 evidence")
    files = read_archive(path)
    if file_digest(path) != archive_hash:
        raise ValueError("historical archive changed during replay")
    collection = decode(files["collection.json"].decode("utf-8-sig"))
    archived = decode(files["results.json"].decode("utf-8-sig"))
    trials = read_trials(files, collection, manifest)
    metrics = {}
    for case in manifest["cases"]:
        for metric in case["metrics"]:
            identity = metric["id"]
            campaigns = [campaign_result(trials, identity, c) for c in CAMPAIGNS]
            excursions = sum(c["point_above_ceiling"] for c in campaigns)
            metrics[identity] = {"benchmark": case["benchmark"], "unit": metric["unit"],
                                 "owner": metric["owner"], "campaigns": campaigns,
                                 "mixed_campaign_point_decisions": 0 < excursions < len(CAMPAIGNS),
                                 "historical_two_of_three": excursions <= 1}
    compare_receipt(archived, metrics, collection)
    excursions = [{"metric": identity, "campaign": c["campaign"], "change_percent": c["change_percent"]}
                  for identity, metric in sorted(metrics.items()) for c in metric["campaigns"]
                  if c["point_above_ceiling"]]
    fixture_comparison = {name: {"historical": FIXTURES.get(name), "stage1": item["sha256"]}
                          for name, item in manifest["fixtures"].items()}
    return {"method_version": "perf-gate-01-shadow-replay-v1", "production_qualification": False,
            "inventory_sha256": INVENTORY_SHA, "ceiling": THRESHOLD,
            "metric_count": len(metrics), "campaign_comparison_count": len(metrics) * len(CAMPAIGNS),
            "paired_samples": len(CAMPAIGNS) * len(PAIRS), "excursions": excursions, "metrics": metrics,
            "provenance": {"mode": "historical_replay", "archive_sha256": archive_hash,
                           "archive_entries_sha256": {name: digest(raw) for name, raw in files.items()},
                           **{k: collection[k] for k in ("policy", "baseline", "candidate", "platform",
                                                         "go", "gomaxprocs", "iterations_per_sample")}},
            "compatibility": {"controlled_compatible": False, "stage2_candidate": manifest["revisions"]["candidate"],
                              "fixture_hashes": fixture_comparison,
                              "notes": [
                                  "The archived candidate differs from the candidate pinned in Stage 1.",
                                  "The durable and reconciliation fixtures have different hashes. Additional "
                                  "frozen inputs lack historical receipts.",
                                  "The old schedule used three campaigns of five pairs. AB/BA order is "
                                  "reconstructed from the archived policy. It did not use the controlled "
                                  "24 two-pair windows or their warm-ups.",
                                  "The archive contains legacy trial receipts and raw logs. It lacks "
                                  "controlled executable hashes and per-process timing receipts.",
                              ]}}
