"""Measure Windows amd64 executables with unchanged entry points across revisions."""

import csv
import hashlib
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import zipfile


ROOT = Path(__file__).resolve().parents[2]
ENV = dict(os.environ, CGO_ENABLED="0", GOOS="windows", GOARCH="amd64",
           GOAMD64="v1", GOFLAGS="", GOWORK="off")
REVISIONS = ("1df08ad", "eac0628", "1a3b608", "019ad28")


def scalar_overlay(source):
    # Disable only Bluge's own AVX2 kernel. A purego tag also affects dependencies.
    package = source / "internal/zapxtext"
    stub = source / "_scalar.go"
    go = (package / "posting_fast_generic.go").read_text(encoding="utf-8")
    stub.write_text(go[go.index("package zap"):], encoding="utf-8")
    overlay = source / "scalar.json"
    overlay.write_text(json.dumps({"Replace": {
        str(package / "posting_simd_amd64.go"): str(stub),
        str(package / "posting_simd_amd64.s"): "",
    }}), encoding="utf-8")
    return "-overlay=" + str(overlay)


def measure(output, rev, source):
    archive = subprocess.check_output(["git", "archive", "--format=zip", rev], cwd=ROOT)
    with zipfile.ZipFile(io.BytesIO(archive)) as z:
        z.extractall(source)
    # Preserve the archived CRLF bytes so the old executable hash is reproducible.
    runner = subprocess.check_output(
        ["git", "show", "019ad28:docs/benchmarks/text-search-20261018/runner.go.txt"], cwd=ROOT)
    cases = {"examples/data_simplification": runner}
    if rev != "1df08ad":
        example = ROOT / "benchmarks/textsearch/zhsearch/main.go"
        cases["examples/zhsearch"] = example.read_bytes().replace(b"\r\n", b"\n")
        cases["cmd/bluge"] = None
    for target, entry in cases.items():
        if entry:
            path = source / target
            path.mkdir(parents=True, exist_ok=True)
            (path / "main.go").write_bytes(entry)
        modes = {"release": []}
        if rev == "019ad28" and entry:
            modes.update(scalar=[scalar_overlay(source)], purego=["-tags=purego"])
        for mode, flags in modes.items():
            exe = source / "result.exe"
            subprocess.run(["go", "build", "-trimpath", "-buildvcs=false", "-ldflags=-s -w",
                            *flags, "-o", str(exe), "./" + target], cwd=source, env=ENV, check=True)
            output.writerow([rev, target, mode, exe.stat().st_size, hashlib.sha256(exe.read_bytes()).hexdigest()])


if __name__ == "__main__":
    writer = csv.writer(sys.stdout, lineterminator="\n")
    writer.writerow(["revision", "target", "mode", "bytes", "sha256"])
    for revision in REVISIONS:
        with tempfile.TemporaryDirectory() as work:
            measure(writer, revision, Path(work))
