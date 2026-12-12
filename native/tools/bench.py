#!/usr/bin/env python3
"""Measure native release workloads in isolated processes on Linux or macOS."""

import argparse
from contextlib import ExitStack
import filecmp
import json
import os
from pathlib import Path
import re
import statistics
import subprocess
import sys
import tempfile
import time

ROOT = Path(__file__).resolve().parents[1]
GROUPS = ("perf_", "memory_", "large_library")


# Every sample must satisfy these budgets. Keep timing gates out of
# shared-runner CI. The two Linux RSS ceilings allow for launcher variance.
BUDGETS = {
    "perf_cover_scroll": dict(requests=32, disk_bytes=48_000, response_bytes=48_000),
    "perf_playlist_revisit": dict(response_bytes=500),
    "perf_favorites": dict(response_bytes=3_400_000),
    "perf_favorite_add": dict(response_bytes=1024),
    "perf_library_play_all": dict(requests=20),
    "perf_library_ready": dict(requests=0, response_bytes=0),
    "perf_file_seeks": dict(requests=2),
    "perf_hls_seeks": dict(requests=7, response_bytes=1_600_000),
    "perf_audio_start_and_mix": dict(requests=1),
    "perf_activity_updates": dict(socket_bytes=1_600_000),
}
if sys.platform == "linux":
    BUDGETS.update(perf_download=dict(peak_bytes=64 << 20),
                   perf_playlist_edits=dict(peak_bytes=72 << 20),
                   perf_idle_pools=dict(pool_threads=0))
if os.getenv("LUMEN_BENCH_PORT"):
    BUDGETS["live_library"] = dict(revisit_bytes=4096, library_requests=20)


def build(root, debug, alsa):
    cmd = ["cargo", "test", "--locked", "--bin", "lumen",
           "--no-run", "--message-format=json-render-diagnostics"]
    if not debug:
        cmd.append("--release")
    if alsa:
        cmd += ["--features", "alsa"]
    # Cargo can give two source trees the same executable name. Never
    # share the output directory between revisions, even for warm builds.
    if root != ROOT:
        cmd += ["--target-dir", ROOT / "target/bench-original"]
    output = subprocess.check_output(cmd, cwd=root, text=True)
    for line in output.splitlines():
        item = json.loads(line)
        if item.get("executable") and item["target"]["name"] == "lumen" and item["profile"]["test"]:
            return Path(item["executable"])
    raise RuntimeError("cargo did not report a lumen test executable")


def workloads(binary, pattern):
    listing = subprocess.check_output([binary, "--list", "--ignored"], cwd=ROOT, text=True)
    groups = GROUPS + (("live_library",) if os.getenv("LUMEN_BENCH_PORT") else ())
    return [name for name in re.findall(r"^(.+): test$", listing, re.M)
            if name.split("::")[-1].startswith(groups) and pattern in name]


def run(binary, name):
    with tempfile.TemporaryDirectory() as data_dir, tempfile.TemporaryFile() as log:
        env = dict(os.environ, LUMEN_NO_DISK_CACHE="1", LUMEN_DATA_DIR=data_dir)
        if name.endswith("perf_idle_output"):
            config = Path(data_dir) / "alsa.conf"
            config.write_text("# Lumen test without an output device\n")
            env["ALSA_CONFIG_PATH"] = str(config)
        cmd = [binary, "--ignored", "--exact", name, "--nocapture"]
        # On Linux wait4 includes the Python parent's RSS at fork, even for
        # tiny tests. Measure the executable from a fresh, small launcher.
        if sys.platform == "linux":
            cmd = ["/usr/bin/time", "-f", "peak_kib=%M", *cmd]
        start = time.monotonic_ns()
        with subprocess.Popen(cmd, cwd=ROOT, env=env, stdout=log, stderr=log) as proc:
            _, status, usage = os.wait4(proc.pid, 0)
            proc.returncode = os.waitstatus_to_exitcode(status)
        wall = time.monotonic_ns() - start
        log.seek(0)
        output = log.read().decode()
        if proc.returncode or "1 passed;" not in output:
            raise RuntimeError(f"{name} failed\n{output}")
    result = dict(wall_ns=wall, cpu_ns=round((usage.ru_utime + usage.ru_stime) * 1e9),
                  peak_bytes=usage.ru_maxrss * (1 if sys.platform == "darwin" else 1024))
    for key, value in re.findall(r"\b(\w+)=(\d+)\b", output):
        result[key] = int(value)
    if "peak_kib" in result:
        result["peak_bytes"] = result.pop("peak_kib") * 1024
    if name.endswith("large_library"):
        for key, value, unit in re.findall(r"^(?!test )(.+?)\s+([\d.]+)([nµm]?s)$", output, re.M):
            result[key + "_ns"] = round(float(value) * {"s": 1e9, "ms": 1e6, "µs": 1e3, "ns": 1}[unit])
    return result


def medians(samples):
    return {key: statistics.median(sample[key] for sample in samples) for key in samples[0]}


def display(key, number):
    if key.endswith("_ns"):
        return f"{number / 1e6:,.4f} ms"
    return f"{number:,}"


def check(name, samples, previous, args):
    failures = []
    short = name.split("::")[-1]
    if args.check:
        for key, limit in BUDGETS.get(short, {}).items():
            actual = max(sample[key] for sample in samples)
            if actual > limit:
                failures.append(f"{short} {key} reached {actual:,} (budget {limit:,})")
    if previous:
        before = medians(previous)
        for key, value in medians(samples).items():
            if key.endswith("_hash") and ({row[key] for row in samples} != {before.get(key)}
                                          or any(row.get(key) != value for row in previous)):
                failures.append(f"{short} {key} changed")
            if not args.reference or key not in before or key == "wall_ns":
                continue
            if key.endswith("_ns") or key == "peak_bytes":
                floor = 3 << 20 if key == "peak_bytes" else 1_000_000 if key == "cpu_ns" else 250_000
                limit = before[key] + max(floor, before[key] * args.tolerance)
                if value > limit:
                    failures.append(f"{short} {key} rose from {display(key, before[key])} to {display(key, value)}")
    return failures


def save(path, results):
    path.parent.mkdir(exist_ok=True, parents=True)
    path.write_text(json.dumps(results, indent=2) + "\n")


def measure(args, parser, stack):
    binary = args.binary.resolve() if args.binary else build(ROOT, args.debug, args.alsa)
    baseline = args.before_binary.resolve() if args.before_binary else None
    if args.original:
        scratch = Path(stack.enter_context(tempfile.TemporaryDirectory()))
        subprocess.run(["bash", ROOT / "tools/bench-original.sh", scratch], check=True)
        baseline = build(scratch / "native", args.debug, args.alsa)
    names = workloads(binary, args.only)
    if not names:
        parser.error("no matching workloads")
    if baseline:
        if filecmp.cmp(binary, baseline, shallow=False):
            parser.error("before and after binaries are identical")
        if missing := set(names) - set(workloads(baseline, args.only)):
            parser.error(f"baseline lacks workloads {sorted(missing)}")
    if args.check and not args.only:
        if missing := set(BUDGETS) - {n.split("::")[-1] for n in names}:
            parser.error(f"missing budgeted workloads {sorted(missing)}")
    before = json.loads(args.reference.read_text()) if args.reference else {}
    if args.reference and (missing := set(names) - set(before)):
        parser.error(f"reference lacks workloads {sorted(missing)}")
    results, failures = {}, []
    for name in names:
        pairs = [(binary, results)]
        if baseline:
            pairs.insert(0, (baseline, before))
        for exe, data in pairs:
            run(exe, name)  # Warm up both before measuring either.
            data[name] = []
        for i in range(args.runs):
            for exe, data in (reversed(pairs) if i % 2 else pairs):
                data[name].append(run(exe, name))
        previous = before.get(name)
        failures.extend(check(name, results[name], previous, args))
        old = medians(previous) if previous else {}
        print(name)
        for key, value in medians(results[name]).items():
            original = f"{display(key, old[key]):>26}  -> " if key in old else ""
            label = key.removesuffix("_ns")
            print(f"  {label:36} {original}{display(key, value):>26}")
        sys.stdout.flush()
    if args.output:
        save(args.output, results)
        if baseline:
            save(args.output.with_suffix(".before.json"), before)
    if failures:
        raise SystemExit("\n".join(failures))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", type=Path, help="already built test executable")
    parser.add_argument("--debug", action="store_true", help="reuse the dev build for CI budgets")
    parser.add_argument("--alsa", action="store_true", help="include Linux audio-device fallback (needs libasound-dev)")
    parser.add_argument("--runs", type=int, default=7, help="samples after one warm-up per test")
    parser.add_argument("--only", default="", help="substring of the test name")
    parser.add_argument("--output", type=Path, help="save samples (and .before.json for paired builds)")
    parser.add_argument("--check", action="store_true", help="enforce request, size and worker budgets")
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--original", action="store_true", help="pair against ce6181a4 with the same workloads")
    mode.add_argument("--before-binary", type=Path, help="alternate samples with another test binary")
    mode.add_argument("--reference", type=Path, help="compare medians to a saved run on this machine")
    parser.add_argument("--tolerance", type=float, default=0.30, help="fractional tolerance for --reference")
    args = parser.parse_args()
    if args.alsa:
        if sys.platform != "linux":
            parser.error("--alsa requires Linux")
        BUDGETS["perf_idle_output"] = dict(idle_switches=2)
    if args.runs < 1 or not 0 <= args.tolerance < float("inf"):
        parser.error("--runs must be positive and --tolerance finite and nonnegative")
    if args.reference and args.output and args.reference.resolve() == args.output.resolve():
        parser.error("choose a separate --output to keep the reference intact")
    with ExitStack() as stack:
        measure(args, parser, stack)


if __name__ == "__main__":
    main()
