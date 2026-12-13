"""Exploratory v3 sensitivity check on the existing Chinese snapshots."""
import csv
import json
from pathlib import Path
import sys
import tempfile

from coverage import instrument, measure
from run import BENCH, check, rotate
from summarize import latency


def run(work, tmp):
    root = work / "v3"
    src = root / "index/posting_stream.go"
    content = src.read_text(encoding="utf8")
    if content.count("r.Count()*8 < docs") != 1:
        raise ValueError("unknown density guard")
    limits = [8, 16, 64]
    suites = ("notes", "scale")
    counts = {}
    for d in limits:
        file = tmp / "policy.go"
        file.write_text(content.replace("r.Count()*8", f"r.Count()*{d}"), encoding="utf8")
        overlay = {str(src): str(file)}
        probe = instrument(root, tmp, overlay)
        for suite in suites:
            counts[suite, d] = measure(work, probe, suite, suite)[5:]
        config = tmp / "threshold.json"
        config.write_text(json.dumps({"Replace": overlay}), encoding="utf8")
        check(["go", "build", "-overlay=" + str(config), "-modfile=" + str(root / "bench.mod"),
               "-trimpath", "-buildvcs=false", "-ldflags=-s -w", "-o", tmp / f"{d}.exe", "./idbench"], BENCH)
    writer = csv.writer(sys.stdout, lineterminator="\n")
    writer.writerow("suite denominator run order workers with_stream streams requests p50_ns p95_ns "
                    "p99_ns elapsed_ns bytes_per_op".split())
    for suite in suites:
        path = work / ("run-" + suite)
        with (path / "raw.jsonl").open() as ref:
            baseline = next(r for r in map(json.loads, ref) if r["mode"] == "v3")
        for i in range(len(limits)):
            for j, d in enumerate(rotate(limits, i)):
                p = check([tmp / f"{d}.exe", "-index", path / "v30", "-text", suite,
                           "-rounds", "8" if suite == "notes" else "3", "-workers", "8"], capture_output=True)
                for line in p.stdout.splitlines():
                    row = json.loads(line)
                    if row["index_sha256"] != baseline["index_sha256"] or [
                        c["digest"] for c in row["cases"]] != [c["digest"] for c in baseline["cases"]]:
                        raise ValueError("snapshot or result changed")
                    writer.writerow([suite, d, i, j, row["workers"], *counts[suite, d], *latency(row["cases"]),
                                     row["elapsed_ns"], round(row["bytes_per_op"])])
                sys.stdout.flush()


if __name__ == "__main__":
    with tempfile.TemporaryDirectory() as tmp:
        run(Path(sys.argv[1]).resolve(), Path(tmp))
