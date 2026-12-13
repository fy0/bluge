"""Count successful bitmap readers on fresh probes, outside all timed processes."""
import csv
import json
from pathlib import Path
import sys
import tempfile

from run import BENCH, LAYOUTS, SUITES, check


def instrument(root, tmp, extra=None):
    main = BENCH / "idbench/main.go"
    dense = root / "search/searcher/dense_topn.go"
    edits = {
        main: [('got := run(r, p)', 'println("probe", i)\n got := run(r, p)\n println("end")')],
        dense: [('root := len(p.values) - 1', 'println("dense")\n root := len(p.values) - 1'),
                ('r.ScoringStream(&t.stream)', 'r.ScoringStream(&t.stream)\n if t.stream.Valid() {println("stream")}')],
    }
    overlay = dict(extra or {})
    for src, changes in edits.items():
        content = src.read_text(encoding="utf8")
        for old, new in changes:
            if content.count(old) != 1:
                raise ValueError("unexpected probe location")
            content = content.replace(old, new)
        dest = tmp / src.name
        dest.write_text(content, encoding="utf8")
        overlay[str(src)] = str(dest)
    config = tmp / "overlay.json"
    config.write_text(json.dumps({"Replace": overlay}), encoding="utf8")
    exe = tmp / "probe.exe"
    check(["go", "build", "-overlay=" + str(config), "-modfile=" + str(root / "bench.mod"),
           "-o", exe, "./idbench"], BENCH)
    return exe


def measure(work, exe, suite, layout):
    flags = ["-mix", "-layout", layout] if layout in LAYOUTS else ["-text", layout]
    path = work / ("run-" + suite) / "v30"
    p = check([exe, "-index", path, *flags, "-rounds", "1", "-workers", "1"], capture_output=True)
    cases = json.loads(p.stdout)["cases"]
    dense = streams = active = 0
    chunks = p.stderr.decode().split("probe ")[1:]
    if len(chunks) != len(cases):
        raise ValueError("incomplete coverage trace")
    for j, chunk in enumerate(chunks):
        lines = chunk.split("end")[0].splitlines()
        if int(lines[0]) != j:
            raise ValueError("out of order probe")
        dense += "dense" in lines
        streams += lines.count("stream")
        active += "stream" in lines
    return [suite, layout, len(cases), sum(c["raw_postings"] > 0 for c in cases), dense, active, streams]


if __name__ == "__main__":
    work = Path(sys.argv[1]).resolve()
    with tempfile.TemporaryDirectory() as tmp:
        exe = instrument(work / "v3", Path(tmp))
        writer = csv.writer(sys.stdout, lineterminator="\n")
        writer.writerow(["suite", "layout", "requests", "raw_nonzero", "dense", "with_stream", "streams"])
        for suite in ("mix", "shuffle", "articles", "notes", "scale"):
            for layout in LAYOUTS if "-mix" in SUITES[suite][1] else [suite]:
                writer.writerow(measure(work, exe, suite, layout))
