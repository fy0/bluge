"""Validate holdout JSONL reports and write aggregate and per-query CSV."""

import argparse
import csv
import glob
import json
import math
import re
import sys
from collections import defaultdict
from pathlib import Path
from statistics import mean

LAYOUTS = ("even", "skew", "deleted")
CASES = tuple(f"{q}/{s}" for q in "miss tail random cluster ties or min2 and filter weighted".split()
              for s in ("score", "score+id"))
METRICS = ("mean_ms", "p50_ms", "p95_ms", "p99_ms", "qps", "bytes_per_op", "allocs_per_op")


def require(ok, message):
    if not ok:
        raise ValueError(message)


def rank(times, p):
    return times[(len(times) * p - 1) // 100]


def verify(row, facts, cases):
    """Check invariants shared by all modes, processes and worker counts."""
    layout = row["layout"]
    require(layout in LAYOUTS, "unexpected layout")
    lengths = row["segment_lengths"]
    require(len(lengths) == 8 and all(type(x) is int and x > 0 for x in lengths), "bad segments")
    total = sum(lengths)
    require(total == facts.setdefault("docs", total), "document count mismatch")
    live = total - len(range(3, total, 13)) if layout == "deleted" else total
    require(row["live"] == live, f"{layout}: incorrect live count")
    index = row["index_sha256"]
    require(re.fullmatch("[0-9a-f]{64}", index), "bad index SHA-256")
    require((index, lengths) == facts.setdefault(layout, (index, lengths)), f"{layout}: index mismatch")
    env = row["go"], row["gomaxprocs"]
    require(env == facts.setdefault("environment", env), "Go or GOMAXPROCS mismatch")
    require(tuple(c["name"] for c in row["cases"]) == cases, f"{layout}: missing or reordered cases")
    for c in row["cases"]:
        key = layout, c["name"]
        signature = c["total"], c["digest"]
        require(0 <= c["total"] <= live and re.fullmatch("[0-9a-f]{64}", c["digest"]), f"{key}: bad result")
        require(signature == facts.setdefault(key, signature), f"{key}: total or digest mismatch")
        times = sorted(c["times_ns"])
        require(times and all(type(t) is int and t > 0 for t in times), f"{key}: invalid time")
        require(len(times) == facts.setdefault("rounds", len(times)), f"{key}: sample count mismatch")
        require(rank(times, 50) == c["p50_ns"] and rank(times, 95) == c["p95_ns"], f"{key}: percentile mismatch")
        for name in ("raw_postings", "raw_scored", "partitions"):
            require(type(c[name]) is int and c[name] >= 0, f"{key}: invalid {name}")
    expected = len(cases) * facts["rounds"] * 1e9 / row["elapsed_ns"]
    require(expected > 0 and math.isclose(expected, row["qps"], rel_tol=1e-8), "QPS mismatch")
    for name in ("bytes_per_op", "allocs_per_op"):
        require(math.isfinite(row[name]) and row[name] >= 0, f"invalid {name}")


def load(args, cases):
    reports = defaultdict(list)
    runs = defaultdict(set)
    parallel = {}
    facts = {} if args.rounds is None else {"rounds": args.rounds}
    for pattern in args.files:
        files = sorted(glob.glob(pattern))
        require(files, f"no files matching {pattern}")
        for file in files:
            path = Path(file)
            match = re.fullmatch(r"([\w.-]+?)(?:-(\d+))?\.jsonl", path.name)
            require(match, f"invalid report name {path.name}")
            mode, run = match.groups()
            run = int(run or 1)
            require(run not in runs[mode], f"duplicate run {mode}-{run}")
            runs[mode].add(run)
            seen = set()
            with path.open(encoding="utf-8-sig") as stream:
                for line, text in enumerate(stream, 1):
                    try:
                        row = json.loads(text)
                        verify(row, facts, cases)
                        workers = row["workers"]
                        if workers != 1:
                            require(workers > 1 and workers == facts.setdefault("workers", workers), "worker mismatch")
                        p = row["parallel"]
                        require(p >= 1 and p == parallel.setdefault(mode, p), "parallelism mismatch within mode")
                        key = row["layout"], workers
                        require(key not in seen, f"duplicate {key}")
                        seen.add(key)
                        reports[mode, workers].append(row)
                    except (KeyError, TypeError, ValueError, ArithmeticError) as exc:
                        raise ValueError(f"{path.name} line {line}: {exc}") from exc
            require(len(seen) == 6, f"{path.name}: expected three layouts and two worker counts")
    require(args.baseline in runs, f"missing baseline {args.baseline}")
    count = len(runs[args.baseline])
    require(args.runs is None or args.runs == count, f"expected {args.runs} runs, got {count}")
    require(all(ids == runs[args.baseline] for ids in runs.values()), f"unmatched runs {dict(runs)}")
    print(f"verified {len(runs)} modes x {count} runs x 6 rows x {len(cases)} cases x {facts['rounds']} samples",
          file=sys.stderr)
    return reports, parallel, count


def metrics(rows, case):
    cases = [c for r in rows for c in r["cases"] if case == "all" or c["name"] == case]
    times = sorted(t for c in cases for t in c["times_ns"])
    values = [mean(times) / 1e6] + [rank(times, p) / 1e6 for p in (50, 95, 99)]
    if case == "all":
        # Each row has the same number of samples, confirmed in verify().
        values += [len(times) * 1e9 / sum(r["elapsed_ns"] for r in rows),
                   mean(r["bytes_per_op"] for r in rows), mean(r["allocs_per_op"] for r in rows)]
    else:
        values += [None] * 3
    warmup = [len(cases), sum(c["partitions"] > 1 for c in cases)]
    warmup += [mean(c[k] for c in cases) for k in ("partitions", "raw_postings", "raw_scored")]
    return len(times), values, warmup


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("files", nargs="+", help="mode-N.jsonl paths or glob patterns")
    parser.add_argument("--baseline", default="before", help="reference mode for percentage changes")
    parser.add_argument("--runs", type=int, help="expected number of process runs per mode")
    parser.add_argument("--rounds", type=int, help="expected timed samples per case in each process")
    parser.add_argument("--without-ties", action="store_true", help="require the 18 cases excluding the two tag queries")
    args = parser.parse_args()
    cases = tuple(c for c in CASES if not args.without_ties or not c.startswith("ties/"))
    try:
        reports, parallel, runs = load(args, cases)
    except (OSError, ValueError) as exc:
        parser.error(str(exc))
    csvout = csv.writer(sys.stdout, lineterminator="\n")
    csvout.writerow(["mode", "parallel", "workers", "layout", "case", "runs", "samples", *METRICS,
                     "baseline", *(m + "_change_pct" for m in METRICS), "warmups", "parallel_warmups",
                     "mean_partitions", "mean_raw_postings", "mean_raw_scored"])
    for workers in sorted({w for _, w in reports}):
        for layout in ("all", *LAYOUTS):
            groups = {mode: [r for r in reports[mode, workers] if layout == "all" or layout == r["layout"]]
                      for mode in parallel}
            for case in ("all", *cases):
                _, baseline, _ = metrics(groups[args.baseline], case)
                for mode, rows in groups.items():
                    n, values, warmup = metrics(rows, case)
                    changes = [100 * (value / ref - 1) if ref else None for value, ref in zip(values, baseline)]
                    row = [mode, parallel[mode], workers, layout, case, runs, n, *values, args.baseline, *changes, *warmup]
                    csvout.writerow(round(x, 6) if isinstance(x, float) else x for x in row)


if __name__ == "__main__":
    main()
