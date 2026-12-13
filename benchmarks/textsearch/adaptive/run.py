"""Build isolated checkout copies, compare complete indexes and validate every page."""
import argparse
import csv
import io
import json
import os
from pathlib import Path
import subprocess
import time
import zipfile

HERE = Path(__file__).resolve().parent
BENCH = HERE.parent
ROOT = BENCH.parents[1]
ENV = dict(os.environ, GOWORK="off", GOFLAGS="", GOMAXPROCS="8", GOMEMLIMIT="2GiB")
MODES = ("before", "v3", "batch", "word", "bits")
CODEC = dict(before="v3", v3="v3", batch="word", word="word", bits="bits")
SUITES = {"mix": (48000, ["-mix"]), "shuffle": (73513, ["-mix", "-shuffle"]),
          "scale": (1000003, ["-text", "scale"]), "lexical": (65537, ["-text", "lexical"]),
          "recheck": (100000, ["-text", "notes"]),
          "articles": (65537, ["-text", "articles"]), "notes": (100000, ["-text", "notes"])}
LAYOUTS = ["short", "long", "churn"]


def check(cmd, cwd=ROOT, **kwargs):
    return subprocess.run(cmd, cwd=cwd, check=True, env=ENV, **kwargs)


def rotate(seq, i):
    n = i % len(seq)
    return seq[n:] + seq[:n]


def build(work):
    archives = {}
    for rev in ["a71cf74", "b65bad4"]:
        archives[rev] = check(["git", "archive", "--format=zip", rev], capture_output=True).stdout
    with (work / "binary.csv").open("w", newline="") as out:
        writer = csv.writer(out, lineterminator="\n")
        writer.writerow(["mode", "bytes"])
        for mode in MODES:
            path = work / mode
            rev = "a71cf74" if mode == "before" else "b65bad4"
            with zipfile.ZipFile(io.BytesIO(archives[rev])) as archive:
                archive.extractall(path)
            if CODEC[mode] != "v3":
                # Never patch the working tree or write experimental bytes under v3.
                subprocess.run(["git", "apply", "--no-index", "--unidiff-zero", "-"], cwd=path,
                               input=(HERE / "codec.patch").read_text(encoding="utf8").encode("utf8"),
                               check=True, env=dict(ENV, GIT_CEILING_DIRECTORIES=str(work)))
                if mode == "bits":
                    src = path / "internal/zapxtext/packed_probe.go"
                    content = src.read_text(encoding="utf8")
                    assert "const bitTight = false" in content
                    src.write_text(content.replace("bitTight = false", "bitTight = true"), encoding="utf8")
                if mode == "batch":
                    # Same bytes as word, original NextBatch consumer.
                    for name in ("dense_topn.go", "dense_topn_test.go"):
                        src = Path("search/searcher") / name
                        (path / src).write_bytes((work / "before" / src).read_bytes())
            mod = path / "bench.mod"
            for ext in ("mod", "sum"):
                (path / ("bench." + ext)).write_bytes((BENCH / ("go." + ext)).read_bytes())
            check(["go", "mod", "edit", "-modfile=" + str(mod),
                   "-replace=github.com/fy0/bluge=" + str(path)], BENCH)
            for target in ("idbench", "zhsearch"):
                exe = path / (target + ".exe")
                check(["go", "build", "-modfile=" + str(mod), "-buildvcs=false",
                       "-trimpath", "-ldflags=-s -w", "-o", exe, "./" + target], BENCH)
            writer.writerow([mode, exe.stat().st_size])
            if mode in ("batch", "word", "bits"):
                check(["go", "test", "-count=1", "./internal/zapxtext", "./internal/zapxbluge",
                       "./internal/scoreblock", "./search/searcher"], path)


def sizes(path):
    return sum(f.stat().st_size for f in path.iterdir() if f.suffix in (".seg", ".snp"))


def run_suite(work, suite, repeat, rounds):
    n, args = SUITES[suite]
    target = work / ("run-" + suite)
    target.mkdir()
    text = "-text" in args
    layouts = [args[1]] if text else LAYOUTS
    reuse = {"lexical": "articles", "recheck": "notes"}
    source = work / ("run-" + reuse.get(suite, suite))
    modes = MODES[::-1] if suite == "recheck" else MODES
    known = {}
    with (target / "build.csv").open("w", newline="") as out:
        writer = csv.writer(out, lineterminator="\n")
        writer.writerow(["suite", "round", "order", "codec", "elapsed_ns", "bytes", "segments"])
        builds = 0 if suite in reuse else 1 if suite == "scale" else 3
        for i in range(builds):
            for j, mode in enumerate(rotate(["v3", "word", "bits"], i)):
                path = target / (mode + str(i))
                print("build", suite, i, mode, flush=True)
                start = time.perf_counter_ns()
                check([work / mode / "idbench.exe", "-build", "-index", path, "-docs", str(n), *args])
                elapsed = time.perf_counter_ns() - start
                for layout in layouts:
                    size = sizes(path / layout)
                    segments = len(list((path / layout).glob("*.seg")))
                    key = mode, layout
                    if known.setdefault(key, (size, segments)) != (size, segments):
                        raise ValueError(("changed size", key, known[key], size, segments))
                    writer.writerow([suite + "/" + layout, i, j, mode, elapsed, size, segments])
                out.flush()
    # Time a fixed snapshot from round zero. Each launch checks a reference
    # reader before running sequential and concurrent queries.
    with (target / "raw.jsonl").open("w", encoding="utf8") as out:
        for i in range(repeat):
            for k, layout in enumerate(rotate(layouts, i)):
                flags = args if text else ["-mix", "-layout", layout]
                for j, mode in enumerate(rotate(modes, i + k)):
                    path = source / (CODEC[mode] + "0")
                    output = check([work / mode / "idbench.exe", "-index", path, *flags,
                                    "-rounds", str(rounds), "-workers", "8"], capture_output=True)
                    for line in output.stdout.splitlines():
                        row = json.loads(line)
                        results = [(c["name"], c["total"], c["digest"]) for c in row["cases"]]
                        key = "results", layout
                        signature = row["segment_lengths"], row["live"], results
                        if sum(row["segment_lengths"]) != n or known.setdefault(key, signature) != signature:
                            raise ValueError(("page or layout mismatch", layout, mode, i))
                        key = "index", CODEC[mode], layout
                        if known.setdefault(key, row["index_sha256"]) != row["index_sha256"]:
                            raise ValueError(("changed snapshot", layout, mode, i))
                        row.update(suite=suite, mode=mode, order=j, repeat=i)
                        print(json.dumps(row, separators=(",", ":")), file=out, flush=True)
                print("checked", suite, i, layout, flush=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("work", type=Path)
    parser.add_argument("stages", nargs="+", choices=["build", *SUITES])
    args = parser.parse_args()
    work = args.work.resolve()
    for stage in args.stages:
        if stage == "build":
            work.mkdir(parents=True)
            (work / "go.mod").write_text("module isolated\n")
            build(work)
        else:
            run_suite(work, stage, 5, 4 if stage == "scale" else 20)
