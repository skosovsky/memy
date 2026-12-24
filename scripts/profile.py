"""Match Go discovery to JSON events, including tagged suites and campaigns."""
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile

# Nested Make fixtures must discover their own module inventory.
for key in ("MAKEFLAGS", "MAKEOVERRIDES", "MFLAGS", "MODULES"):
    os.environ.pop(key, None)

profile = sys.argv[1]
prefixes = {"integration": "TestIntegration", "e2e": "TestE2E", "live": "TestLive",
            "bench": "Benchmark", "fuzz": "Fuzz"}
race = ["-race"] if profile in ("unit", "integration", "e2e", "live") else []
tags = ["-tags=" + profile] if profile in ("integration", "e2e", "live", "fuzz") else []


def output(*args):
    return subprocess.check_output(["go", *args], text=True).splitlines()


def check_files():
    # A file requiring multiple tags may never appear in any one go test -list.
    covered = set()
    template = ("{{range .TestGoFiles}}{{$.Dir}}/{{.}}{{println}}{{end}}"
                "{{range .XTestGoFiles}}{{$.Dir}}/{{.}}{{println}}{{end}}")
    for tag in ("unit", "integration", "e2e", "live", "fuzz", "cover"):
        options = [] if tag in ("unit", "cover") else ["-tags=" + tag]
        if tag not in ("cover", "fuzz"):
            options.append("-race")
        covered.update(Path(p).resolve() for p in output("list", *options, "-f", template, "./...") if p)
    for folder, dirs, files in os.walk("."):
        dirs[:] = [d for d in dirs if not d.startswith((".", "_")) and d not in ("vendor", "testdata")
                   and not (Path(folder) / d / "go.mod").exists()]
        for name in files:
            if name.endswith("_test.go") and not name.startswith((".", "_")):
                path = Path(folder) / name
                if path.resolve() not in covered:
                    sys.exit(f"test file outside all profiles: {path}")


def discover(options, detector=race):
    result = set()
    for package in output("list", *detector, *options, "./..."):
        for name in output("test", *detector, *options, "-list=.", package):
            if name.startswith(("Test", "Example", "Fuzz", "Benchmark")) and name.isidentifier():
                result.add((package, name))
    listed = subprocess.check_output(["go", "list", *detector, *options,
                                      "-json=Dir,ImportPath,TestGoFiles,XTestGoFiles", "./..."], text=True)
    source = Path(__file__).with_name("discovery.go")
    rows = subprocess.check_output(["go", "run", str(source)], input=listed, text=True)
    tests = {tuple(json.loads(row)) for row in rows.splitlines()}
    if {entry[:2] for entry in tests} != result or len(tests) != len(result):
        sys.exit("ambiguous or missing test declarations: " + repr(sorted(tests)) + " listed " + repr(sorted(result)))
    return tests


def run(flags, package, expected):
    done = set()
    failed = set()
    cmd = ["go", "test", "-json", "-count=1", *race, *tags, *flags, package]
    with subprocess.Popen(cmd, stdout=subprocess.PIPE, text=True) as process:
        for line in process.stdout:
            print(line, end="", flush=True)
            event = json.loads(line)
            action = event["Action"]
            if action in ("fail", "build-fail"):
                failed.add((event.get("Package", ""), event.get("Test", "")))
            if "Test" in event and (action in ("skip", "pass") or
                                    (profile == "bench" and action == "run")):
                done.add((event["Package"], event["Test"]))
        code = process.wait()
    if code:
        sys.exit(code)
    if failed:
        sys.exit("failed JSON events despite successful exit: " + repr(sorted(failed)))
    expected = {entry[:2] for entry in expected}
    if expected - done:
        sys.exit("missing results: " + repr(sorted(expected - done)))


def main():
    if profile == "unit":
        check_files()
    available = discover(tags)
    if profile == "unit":
        benchmarks = {pair for pair in available if pair[1].startswith("Benchmark")}
        fuzzers = {pair for pair in available if pair[1].startswith("Fuzz")}
        if benchmarks:
            benchmarks -= discover([], [])
        if fuzzers:
            fuzzers -= discover(["-tags=fuzz"], [])
        if benchmarks or fuzzers:
            sys.exit("race-only targets outside campaigns: " + repr(sorted(benchmarks | fuzzers)))
    ordinary = discover([]) if tags else set()
    prefix = prefixes.get(profile, ("Test", "Example", "Fuzz"))
    selected = {pair for pair in available if pair[1].startswith(prefix)}
    for pkg, name, filename in sorted(available):
        print("discovery", profile, pkg, name, filename, "selected" if (pkg, name, filename) in selected else "excluded", flush=True)
    if profile == "fuzz":
        missing = {pair for pair in ordinary - selected if pair[1].startswith("Fuzz")}
        if missing:
            sys.exit("ordinary fuzz targets outside campaigns: " + repr(sorted(missing)))
    if tags and available - ordinary - selected:
        sys.exit("tagged tests outside filter: " + repr(sorted(available - ordinary - selected)))
    print("profile", profile, "selected", len(selected), "excluded", len(available - selected), flush=True)
    if profile == "fuzz":
        for pkg, name, filename in sorted(selected):
            run(["-run=^$", "-fuzz=^" + name + "$", "-fuzztime=30s", "-timeout=90s"], pkg, {(pkg, name, filename)})
    elif profile == "cover":
        with tempfile.TemporaryDirectory() as folder:
            path = folder + "/coverage.out"
            run(["-timeout=45m", "-coverprofile=" + path], "./...", selected)
            subprocess.run(["go", "tool", "cover", "-func=" + path], check=True)
    elif profile == "bench":
        run(["-timeout=45m", "-run=^$", "-bench=.", "-benchmem"], "./...", selected)
    else:
        flags = ["-run=^" + prefix] if tags else []
        run(["-timeout=45m", *flags], "./...", selected)


try:
    main()
except subprocess.CalledProcessError as error:
    sys.exit(error.returncode)
