"""Measure the incremental ID sort shortcuts with temporary Go build overlays."""

import csv
import json
import os
import re
import subprocess
import sys
import tempfile
from pathlib import Path


ROOT = Path(__file__).resolve().parents[3]
RAW = ROOT / "search/searcher/raw_topn.go"
STAGES = ("ordinary_keys", "direct", "bounds", "runs")
BENCH = "^BenchmarkIDLayout$/(random|asc)/(equal|varied)/(asc|desc)/explicit"


def source(stage):
    # The last build has no replacements. Earlier builds disable only a
    # decision to use a shortcut, never the underlying comparison semantics.
    text = RAW.read_text(encoding="utf8")
    guards = ("if s.order != nil && len(s.matches) == s.size &&",
              "if s.order == nil || len(s.matches) < s.size ||",
              "if s.size <= maxTieRun &&")
    operators = ("false && ", "true || ", "false && ")
    for guard, op in list(zip(guards, operators))[stage:]:
        if text.count(guard) != 1:
            raise ValueError(f"update overlay for {guard}")
        text = text.replace(guard, "if " + op + guard[3:])
    return text


def measure(folder):
    env = dict(os.environ, GOMAXPROCS="8", GOMEMLIMIT="2GiB")
    tools = {}
    for stage, name in enumerate(STAGES):
        variant = folder / "variant.go"
        variant.write_text(source(stage), encoding="utf8")
        overlay = folder / "overlay.json"
        overlay.write_text(json.dumps({"Replace": {str(RAW): str(variant)}}), encoding="utf8")
        exe = folder / (name + ".exe")
        subprocess.run(["go", "test", "-c", "-overlay", str(overlay), "-o", str(exe), "."],
                       cwd=ROOT, env=env, check=True)
        tools[name] = exe
    writer = csv.writer(sys.stdout, lineterminator="\n")
    writer.writerow("round,stage,layout,query,direction,iterations,ns_per_op,scored,bytes_per_op,allocs_per_op".split(","))
    for i in range(len(STAGES)):
        env["BLUGE_LAYOUT_ROTATION"] = str(i)
        for stage in STAGES[i:] + STAGES[:i]:
            output = subprocess.check_output([str(tools[stage]), "-test.run=^$", "-test.bench=" + BENCH,
                                              "-test.benchtime=150ms", "-test.count=1"],
                                             cwd=ROOT, env=env, text=True)
            seen = set()
            for line in output.splitlines():
                if not line.startswith("BenchmarkIDLayout/"):
                    continue
                label, count, *metrics = line.split()
                keys = label.split("/")[1:4]
                if not re.fullmatch(r"BenchmarkIDLayout/(random|asc)/(equal|varied)/(asc|desc)/explicit-8", label):
                    raise ValueError(label)
                seen.add(label)
                values = dict(zip(metrics[1::2], metrics[::2]))
                writer.writerow([i + 1, stage, *keys, int(count)] +
                                [int(float(values[k])) for k in ("ns/op", "scored", "B/op", "allocs/op")])
            if len(seen) != 8:
                raise ValueError("incomplete benchmark")


if __name__ == "__main__":
    with tempfile.TemporaryDirectory() as tmp:
        measure(Path(tmp))
