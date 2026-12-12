#!/usr/bin/env python3
"""Identify Rune's adapter and time real desktop scenes in a fresh offscreen renderer."""

import argparse
from contextlib import contextmanager
import hashlib
import http.client
import json
import os
from pathlib import Path
import re
import socket
import statistics
import subprocess
import sys
import tempfile
import time

ROOT = Path(__file__).resolve().parents[1]
SCENES = {"home": None, "library": "content-scroll-600", "library-search": "content-scroll-600",
          "playlist-owned": "content-scroll-600", "favorites": "favorites-menu-many"}


def reset_mock(port, large_search=False):
    client = http.client.HTTPConnection("127.0.0.1", port, timeout=3)
    try:
        client.request("GET", "/__mock/session?signed_in=true" + ("&large_search=true" if large_search else ""))
        response = client.getresponse()
        if response.status != 204:
            raise SystemExit("Expected Lumen's test API on --mock-port")
        if large_search and response.getheader("X-Lumen-Search-Cards") != "500":
            raise SystemExit("Restart the test API with the current tools/mock-server.ts for large search")
    finally:
        client.close()


@contextmanager
def mock_api(args):
    if args.probe or args.mock_port:
        yield args.mock_port
        return
    cli = ROOT.parent / "frontend/node_modules/jiti/lib/jiti-cli.mjs"
    if not cli.exists():
        raise SystemExit("Install frontend dependencies, use --mock-port, or use --probe for a standalone adapter check")
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
    server = subprocess.Popen(["node", cli, ROOT / "tools/mock-server.ts", "--port", str(port)],
                              stdout=subprocess.DEVNULL, cwd=ROOT)
    try:
        for _ in range(150):
            if server.poll() is not None:
                raise SystemExit("Mock API exited during startup")
            try:
                reset_mock(port)
                break
            except ConnectionRefusedError:
                time.sleep(0.1)
        else:
            raise SystemExit("Timed out starting mock API")
        yield port
    finally:
        server.terminate()
        server.wait()


def run(binary, scene, port, args, verify=False):
    with tempfile.TemporaryDirectory() as tmp:
        env = dict(os.environ, RUNE_GPU_LOG="1", LUMEN_DATA_DIR=tmp, LUMEN_NO_DISK_CACHE="1")
        env.pop("LUMEN_SERVER", None)
        if verify:
            env["RUNE_PARTIAL"] = "verify"
        if args.adapter:
            env["WGPU_ADAPTER_NAME"] = args.adapter
        snap = Path(tmp) / "screen.png"
        cmd = [binary, "--snap", snap, "--first-pixels", "--theme", "dark", "--size", "1280x820",
               "--scale", str(args.scale)]
        if scene != "probe":
            reset_mock(port, scene == "library-search")
            env["LUMEN_SERVER"] = f"http://127.0.0.1:{port}"
            cmd += ["--scene", scene]
            if script := SCENES[scene]:
                cmd += ["--script", ROOT / f"tools/reference/scripts/{script}.json", "--at", "1.3"]
        if sys.platform == "linux" and Path("/usr/bin/time").is_file():
            cmd = ["/usr/bin/time", "-f", "peak_kib=%M user=%U system=%S", *cmd]
        start = time.perf_counter_ns()
        proc = subprocess.run(cmd, env=env, cwd=ROOT, capture_output=True, timeout=120)
        wall = (time.perf_counter_ns() - start) / 1e6
        log = (proc.stdout + proc.stderr).decode(errors="replace")
        gpu = re.search(r"^rune: GPU (.+)$", log, re.M)
        pixels = re.search(r"^rune-first-pixels (.+)$", log, re.M)
        frames = re.search(r"rune: (\d+) frames .*frame cpu mean [\d.]+ ms p50 ([\d.]+) p95 ([\d.]+)", log)
        if proc.returncode or not all((gpu, pixels, frames)) or not snap.is_file():
            raise SystemExit(f"{binary.name} could not measure {scene}\n{log[-1800:]}")
        if args.adapter and args.adapter.lower() not in gpu[1].partition('"')[2].partition('"')[0].lower():
            raise SystemExit(f"Requested {args.adapter}, Rune reported {gpu[1]}")
        if mismatch := re.search(r"rune partial verify: \d+ px differ.*", log):
            raise SystemExit(f"{scene} failed pixel verification\n{mismatch[0]}")
        metrics = json.loads(pixels[1])
        if nodes := re.search(r"layout nodes (\d+), glyphs", log):
            metrics["layout_nodes"] = int(nodes[1])
        metrics.update(adapter=gpu[1].strip(), wall_ms=wall, frames=int(frames[1]), p50_ms=float(frames[2]),
                       p95_ms=float(frames[3]), png_sha256=hashlib.sha256(snap.read_bytes()).hexdigest())
        if usage := re.search(r"peak_kib=(\d+) user=([\d.]+) system=([\d.]+)", log):
            metrics.update(peak_bytes=int(usage[1]) * 1024, cpu_ms=round((float(usage[2]) + float(usage[3])) * 1000))
        if verify and metrics["frames"] > 1:
            metrics["verified_frames"] = log.count("rune partial verify: ok")
            if not metrics["verified_frames"]:
                raise SystemExit(f"No partial frames verified for {scene}. Use a build with headless verification enabled.")
            if scene == "library-search" and not 500 <= metrics.get("layout_nodes", 0) <= 1600:
                raise SystemExit(f"Unexpected layout size for the 500-card search: {metrics.get('layout_nodes')}")
        return metrics


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--probe", action="store_true", help="check the GPU on the welcome screen, without a server")
    parser.add_argument("--verify", action="store_true", help="compare reused pixels with full renders in a separate pass")
    parser.add_argument("--adapter", help="select an adapter by name substring for this run, e.g. 4070")
    parser.add_argument("--binary", type=Path, help="already built Lumen app, including a packaged executable")
    parser.add_argument("--before-binary", type=Path, help="compare another build and verify identical capture hashes")
    parser.add_argument("--mock-port", type=int, help="use a running tools/mock-server.ts on loopback")
    parser.add_argument("--scale", type=int, default=1, choices=(1, 2))
    parser.add_argument("--runs", type=int, help="samples per scene after warm-up (default 5)")
    parser.add_argument("--output", type=Path, help="save raw samples as JSON")
    args = parser.parse_args()
    if args.runs is not None and args.runs < 1:
        parser.error("--runs must be positive")
    if args.probe and args.verify:
        parser.error("--verify needs multi-frame scenes")
    if not args.binary:
        build = subprocess.run(["cargo", "build", "--release", "--locked", "--message-format=json-render-diagnostics"],
                               cwd=ROOT, check=True, stdout=subprocess.PIPE)
        args.binary = next(Path(m["executable"]) for m in map(json.loads, build.stdout.splitlines())
                           if m.get("executable") and m["target"]["name"] == "lumen")
    builds = [("after", args.binary.resolve())]
    if args.before_binary:
        builds.insert(0, ("before", args.before_binary.resolve()))
    results, errors = {}, []
    with mock_api(args) as port:
        for scene in (["probe"] if args.probe else SCENES):
            samples = results[scene] = {label: [] for label, _ in builds}
            verified = None
            if not args.probe:
                for label, binary in builds:
                    check = args.verify and label == "after" and bool(SCENES[scene])
                    warmup = run(binary, scene, port, args, verify=check)
                    if check:
                        verified = warmup
                        print(f"{scene} verified {verified['verified_frames']} frames against full redraws")
            for i in range(args.runs or (1 if args.probe else 5)):
                for label, binary in (reversed(builds) if i % 2 else builds):
                    samples[label].append(run(binary, scene, port, args))
            for label, rows in samples.items():
                print(f"{scene} {label}   {rows[0]['adapter']}   {rows[0]['frames']} frame(s)")
                for key in ("headless_ms", "gpu_init_ms", "p50_ms", "p95_ms", "wall_ms", "cpu_ms", "peak_bytes", "layout_nodes"):
                    if key in rows[0]:
                        print(f"  {key:16} {statistics.median(r[key] for r in rows):,.3f}")
                sys.stdout.flush()
            for key in ("adapter", "frames", "png_sha256"):
                values = {r[key] for rows in samples.values() for r in rows}
                if verified:
                    values.add(verified[key])
                if len(values) != 1:
                    errors.append(f"{scene} differs across samples in {key}")
    if args.output:
        args.output.parent.mkdir(exist_ok=True, parents=True)
        args.output.write_text(json.dumps(results, indent=2) + "\n")
    if errors:
        raise SystemExit("\n".join(errors))


if __name__ == "__main__":
    main()
