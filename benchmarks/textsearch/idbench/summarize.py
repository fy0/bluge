"""Check the same snapshots and results across idbench runs; emit summary CSV."""

import argparse
import csv
import glob
import json
import math
import re
import sys
from collections import defaultdict
from pathlib import Path
from statistics import mean, median

LAYOUTS = {"ordered": [100], "permuted": [9, 32, 13, 29, 17], "prefix": [11, 5, 23, 2, 17, 36, 6]}
MIX_LAYOUTS = {"short": [31, 17, 24, 28], "long": [12, 7, 19, 41, 13, 8], "churn": [12, 7, 19, 41, 13, 8]}
TIES = tuple(f"{query}/{order}" for order in ("asc", "desc") for query in ("tie", "sparse", "tier", "page"))
CONTROLS = ("tie/score", "miss", "rare", "or", "min2", "weighted", "filter")
CASES = TIES + CONTROLS
DENSE = tuple(f"{q}/{order}" for q in ("union", "pair", "quorum", "intersect", "nested")
              for order in ("score", "asc", "desc"))
MIX = tuple(f"{q}/{order}" for q in ("wide", "six", "two", "and", "weighted", "mixed", "sparse", "common", "tail")
            for order in ("score", "asc"))
COUNTERS = ("raw_postings", "raw_scored", "partitions", "id_comparisons", "id_blocks_skipped", "id_values_loaded")


def require(ok, message):
    if not ok:
        raise ValueError(message)


def percentile(sorted_times, percent):
    return sorted_times[(len(sorted_times) * percent - 1) // 100]


def check(row, known, names, layouts, first):
    layout, lens = row["layout"], row["segment_lengths"]
    require(layout in layouts, "unknown layout")
    require(row[first+"_ns"] > 0, "invalid first-query timing")
    n = sum(lens)
    require(n == known.setdefault("n", n), "inconsistent document count")
    weights = layouts[layout]
    expected = [n * sum(weights[:i+1]) // 100 for i in range(len(weights))]
    require(lens == [e-b for b, e in zip([0]+expected, expected)], "unexpected segment sizes")
    live = n
    if layout == "prefix":
        live -= len(range(0, n, 11))
    if layout == "churn":
        live -= len(range(5, n, 17))
    require(row["live"] == live, "unexpected live count")
    sha = row["index_sha256"]
    require(re.fullmatch("[0-9a-f]{64}", sha) and sha == known.setdefault(layout, sha), "snapshot changed")
    env = row["go"], row["gomaxprocs"]
    require(env == known.setdefault("env", env), "inconsistent runtime settings")
    require(tuple(c["name"] for c in row["cases"]) == names, "unexpected cases")
    for c in row["cases"]:
        key = layout, c["name"]
        result = c["total"], c["digest"]
        require(0 <= c["total"] <= live and re.fullmatch("[0-9a-f]{64}", c["digest"]), f"bad result {key}")
        require(result == known.setdefault(key, result), f"changed result {key}")
        times = sorted(c["times_ns"])
        require(times and times[0] > 0 and len(times) == known.setdefault("rounds", len(times)), f"bad samples {key}")
        require(all(percentile(times, p) == c[f"p{p}_ns"] for p in (50, 95)), f"bad percentile {key}")
    require(math.isclose(row["qps"], 1e9*len(names)*known["rounds"]/row["elapsed_ns"]), "bad throughput")


def load(args, names, layouts, first):
    data, runs, parallel, known = defaultdict(list), defaultdict(set), {}, {}
    if args.rounds:
        known["rounds"] = args.rounds
    for pattern in args.files:
        matches = sorted(glob.glob(pattern))
        require(matches, f"no matches for {pattern}")
        for path in map(Path, matches):
            m = re.fullmatch(r"([\w.-]+?)-(\d+)\.jsonl", path.name)
            require(m, f"expected mode-N.jsonl, got {path.name}")
            mode, run = m.groups()
            require(run not in runs[mode], "duplicate run")
            runs[mode].add(run)
            keys = set()
            with path.open(encoding="utf-8-sig") as f:
                for line in f:
                    row = json.loads(line)
                    check(row, known, names, layouts, first)
                    budget = row.get("cache_budget_bytes", 0)
                    if "cache_budget_bytes" in row or "cache_used_bytes" in row:
                        used = row.get("cache_used_bytes")
                        require(type(budget) is int and type(used) is int and 0 < budget < 2**64 and 0 <= used <= budget,
                                "invalid posting cache size or budget")
                    require(budget == known.setdefault(("cache_budget", mode), budget), "posting cache budget changed")
                    w, layout, p = row["workers"], row["layout"], row["parallel"]
                    require(w >= 1 and p == parallel.setdefault(mode, p), "inconsistent worker settings")
                    require((w, layout) not in keys, "duplicate layout or worker group")
                    keys.add((w, layout))
                    data[mode, w].append(row)
            workers = {w for w, _ in keys}
            require(1 in workers and len(workers) <= 2 and workers == known.setdefault("workers", workers)
                    and len(keys) == len(workers)*len(layouts), f"missing or incompatible groups in {path.name}")
    indices = next(iter(runs.values()))
    require(all(v == indices for v in runs.values()) and (args.runs is None or len(indices) == args.runs),
            "inconsistent run numbers")
    return data


def summarize(rows, case, names, first):
    cases = [c for r in rows for c in r["cases"] if c["name"] in names]
    times = sorted(t for c in cases for t in c["times_ns"])
    result = [len(times), mean(times)/1e6] + [percentile(times, p)/1e6 for p in (50, 95, 99)]
    if case == "all":
        result += [len(times)*1e9/sum(r["elapsed_ns"] for r in rows), mean(r["bytes_per_op"] for r in rows),
                   mean(r["allocs_per_op"] for r in rows), median(r[first+"_ns"] for r in rows)/1e6]
    else:
        result += [None]*4
    for key in COUNTERS:
        values = [c[key] for c in cases]
        result.append(None if None in values else mean(values))
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("files", nargs="+", help="mode-N.jsonl paths or glob patterns")
    parser.add_argument("--runs", type=int)
    parser.add_argument("--rounds", type=int)
    suite = parser.add_mutually_exclusive_group()
    suite.add_argument("--dense", action="store_true", help="validate the dense Boolean suite")
    suite.add_argument("--mix", action="store_true", help="validate the mixed-frequency suite")
    args = parser.parse_args()
    layouts = MIX_LAYOUTS if args.mix else LAYOUTS
    groups = {"all": CASES, "ties": TIES, "controls": CONTROLS}
    first = "first_tie_asc"
    if args.dense or args.mix:
        groups = {"all": MIX if args.mix else DENSE}
        for order in (("score", "asc") if args.mix else ("score", "asc", "desc")):
            groups[order] = tuple(q for q in groups["all"] if q.endswith("/"+order))
        first = "first_mix" if args.mix else "first_dense"
    groups.update({q: (q,) for q in groups["all"]})
    try:
        data = load(args, groups["all"], layouts, first)
    except (OSError, KeyError, ArithmeticError, TypeError, ValueError) as exc:
        parser.error(str(exc))
    writer = csv.writer(sys.stdout, lineterminator="\n")
    writer.writerow(["mode", "parallel", "workers", "layout", "case", "samples", "mean_ms", "p50_ms", "p95_ms",
                     "p99_ms", "qps", "bytes_per_op", "allocs_per_op", first+"_ms", *COUNTERS])
    for (mode, w), rows in sorted(data.items()):
        for layout in ("all", *layouts):
            group = [r for r in rows if layout == "all" or r["layout"] == layout]
            for case, names in groups.items():
                values = summarize(group, case, names, first)
                writer.writerow([mode, rows[0]["parallel"], w, layout, case] +
                                [round(x, 6) if isinstance(x, float) else x for x in values])


if __name__ == "__main__":
    main()
