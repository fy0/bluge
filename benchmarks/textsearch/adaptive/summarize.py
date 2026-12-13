"""Verify snapshots, counters and ordered result digests before exporting numeric CSVs."""

import argparse
from collections import defaultdict
import csv
import hashlib
import json
from pathlib import Path
import re
from statistics import mean, median

from run import CODEC, LAYOUTS, MODES, SUITES, check

MIX = ("wide", "six", "two", "and", "weighted", "mixed", "sparse", "common", "tail")
ENGLISH = ("single", "rare", "stem", "wide", "quorum", "and", "weighted", "phrase", "keyword")
NOTES = tuple(f"q{i:02d}" for i in range(1, 61))


def require(ok, message):
    if not ok:
        raise ValueError(message)


def write(path, columns, records):
    with path.open("w", newline="", encoding="utf8") as f:
        writer = csv.writer(f, lineterminator="\n")
        writer.writerow(columns.split())
        writer.writerows(records)


def verify(suite, row, known):
    n, flags = SUITES[suite]
    layout, mode = row["layout"], row["mode"]
    require(mode in MODES and layout in ([flags[1]] if "-text" in flags else LAYOUTS), (suite, layout, mode))
    require(row["workers"] in (1, 8) and row["parallel"] == 1 and row["gomaxprocs"] == 8, "workers")
    require(row["suite"] == suite and row["repeat"] in range(5) and row["order"] in range(5), "run")
    require(known.setdefault("go", row["go"]) == row["go"], "Go version changed")
    require(sum(row["segment_lengths"]) == n, "document range")
    require(row["live"] == (n - len(range(5, n, 17)) if layout == "churn" else n), "deletions")
    names = MIX if layout in LAYOUTS else NOTES
    if layout in ("lexical", "articles"):
        names = tuple(x for x in ENGLISH if layout == "articles" or x != "phrase")
    expected = [x + "/" + order for x in names for order in ("score", "asc")]
    require([c["name"] for c in row["cases"]] == expected, "query names")
    base = {"recheck": "notes", "lexical": "articles"}.get(suite, suite)
    group = layout if layout in LAYOUTS else base
    key = base, group, CODEC[mode]
    require(known.setdefault(key, row["index_sha256"]) == row["index_sha256"], "different snapshot")
    require(known.setdefault((base, group), row["segment_lengths"]) == row["segment_lengths"], "segments")
    h = hashlib.sha256()
    for c in row["cases"]:
        require(re.fullmatch("[0-9a-f]{64}", c["digest"]), "invalid digest")
        key = base, group, c["name"], "result"
        result = c["total"], c["digest"]
        require(known.setdefault(key, result) == result, ("ordered page", key))
        for value in ("raw_scored", "raw_postings", "partitions", "id_values_loaded"):
            require(known.setdefault((key, value), c[value]) == c[value], ("counter", value, key))
        require(len(c["times_ns"]) == (4 if suite == "scale" else 20) and min(c["times_ns"]) > 0, "timings")
        h.update(bytes.fromhex(c["digest"]))
    return h.hexdigest()[:16]


def latency(cases):
    times = sorted(x for c in cases for x in c["times_ns"])
    return [len(times)] + [times[(q * len(times) - 1) // 100] for q in (50, 95, 99)]


def summarize(work, out, suites):
    known, launches, totals, groups = {}, [], defaultdict(list), defaultdict(list)
    builds = []
    for suite in suites:
        target = work / ("run-" + suite)
        with (target / "build.csv").open() as f:
            for r in csv.DictReader(f):
                require(r["codec"] in CODEC.values() and r["suite"].split("/")[0] == suite, "build")
                builds.append(list(r.values()))
        with (target / "raw.jsonl").open() as f:
            for line in f:
                r = json.loads(line)
                fingerprint = verify(suite, r, known)
                key = suite, r["mode"], r["workers"]
                totals[key].append(r)
                first = r.get("first_mix_ns", r.get("first_text_ns"))
                launches.append([*key, r["layout"], r["repeat"], r["order"], first, r["elapsed_ns"],
                                 round(r["bytes_per_op"]), round(r["allocs_per_op"], 1),
                                 *latency(r["cases"]), fingerprint])
                for c in r["cases"]:
                    name, order = c["name"].split("/")
                    if name in NOTES:
                        name = "C" + str(1 + (int(name[1:]) - 1) // 12)
                    groups[(*key, name, order)].append(c)
    require(len(totals) == len(suites) * len(MODES) * 2, "incomplete matrix")
    summary = []
    for key, rows in sorted(totals.items()):
        expected = 3 if key[0] in ("mix", "shuffle") else 1
        require(len(rows) == expected * 5 and len({(r["layout"], r["repeat"]) for r in rows}) == len(rows),
                ("expected five full rotations", key))
        cases = [c for r in rows for c in r["cases"]]
        times = latency(cases)
        summary.append([*key, *times, round(times[0] * 1e9 / sum(r["elapsed_ns"] for r in rows), 1),
                        round(mean(r["bytes_per_op"] for r in rows)), round(mean(r["allocs_per_op"] for r in rows), 1),
                        round(median(r.get("first_mix_ns", r.get("first_text_ns")) for r in rows))])
    detail = []
    for key, cases in sorted(groups.items()):
        detail.append([*key, *latency(cases), *(round(mean(c[k] for c in cases), 1)
                                                for k in ("total", "raw_postings", "raw_scored", "id_values_loaded"))])
    out.mkdir(parents=True, exist_ok=True)
    write(out / "build.csv", "suite round order codec elapsed_ns bytes segments", builds)
    write(out / "runs.csv", "suite mode workers layout run order first_ns elapsed_ns bytes_per_op allocs_per_op "
          "requests p50_ns p95_ns p99_ns result_sha256_prefix", launches)
    write(out / "summary.csv", "suite mode workers requests p50_ns p95_ns p99_ns qps bytes_per_op allocs_per_op "
          "first_median_ns", summary)
    write(out / "classes.csv", "suite mode workers class sort requests p50_ns p95_ns p99_ns mean_hits "
          "mean_raw_postings mean_raw_scored mean_id_loads", detail)
    (out / "binary.csv").write_bytes((work / "binary.csv").read_bytes())


def postings(work, out):
    # Reuse the layout benchmark only for byte accounting. The subtest
    # named v3 uses the checkout's actual writer, including its patch.
    sizes = defaultdict(dict)
    for mode in ("v3", "word", "bits"):
        raw = check(["go", "test", "-run=^$", "-bench=^BenchmarkPostingLayout$/./^all$/^v3$",
                     "-benchtime=1x", "./internal/zapxtext"], work / mode, capture_output=True)
        for line in raw.stdout.decode().splitlines():
            match = re.search(r"BenchmarkPostingLayout/(\w+)/all/v3.*?([0-9]+) encoded-B", line)
            if match:
                sizes[match[1]][mode] = int(match[2])
    require(len(sizes) == 6 and all(len(x) == 3 for x in sizes.values()), "missing byte totals")
    write(out / "postings.csv", "profile v3 word bits", [[k, *v.values()] for k, v in sizes.items()])


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("work", type=Path)
    parser.add_argument("out", type=Path)
    parser.add_argument("--suites", nargs="+", choices=list(SUITES), default=list(SUITES))
    parser.add_argument("--no-micro", action="store_true")
    args = parser.parse_args()
    summarize(args.work.resolve(), args.out, args.suites)
    if not args.no_micro:
        postings(args.work.resolve(), args.out)
