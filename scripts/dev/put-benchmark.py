#!/usr/bin/env python3
"""Benchmark `qrypt fs put` against a local mount.

The script builds (or accepts) one or two qrypt binaries, gives each its own
temporary config/work/remote tree, and performs cold-start runs of

    qrypt fs --config <cfg> put --wait-timeout <timeout>s <payload> /local/put.bin

reporting the median wall time and throughput. Pass --baseline to compare a
reference binary (for example one built from the commit before a write-path
change) with the current checkout:

    scripts/dev/put-benchmark.py --runs 5 --size-mib 8 \
        --baseline /tmp/qrypt-before --candidate /tmp/qrypt-after

Defaults: 5 runs, 8 MiB payload, localfs mount, 60s wait timeout. Sizes at or
above the 16 MiB large-upload quiet threshold wait for the pending scheduler's
60s quiet window before the upload starts, on every version; the script warns
about that but still measures end to end.

The payload is written under the system temp directory and removed afterwards
unless --keep is set. Every Core started by the benchmark is stopped again.
"""

from __future__ import annotations

import argparse
import os
import shutil
import statistics
import subprocess
import sys
import tempfile
import time
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
LARGE_UPLOAD_QUIET_THRESHOLD_MIB = 16


def build_binary(destination: Path) -> None:
    print(f"building {destination} from {ROOT}", flush=True)
    subprocess.run(
        ["go", "build", "-o", str(destination), "./cmd/qrypt"],
        cwd=ROOT,
        check=True,
    )


def write_payload(path: Path, size_mib: int) -> None:
    chunk = b"\0" * (1 << 20)
    with path.open("wb") as handle:
        for _ in range(size_mib):
            handle.write(chunk)


def write_config(base: Path, work_dir: Path, remote_dir: Path) -> Path:
    mount_point = base / "mnt"
    for directory in (mount_point, work_dir, remote_dir):
        directory.mkdir(parents=True, exist_ok=True)
    config = base / "qrypt.toml"
    config.write_text(
        "\n".join(
            [
                f'mount_point = "{mount_point}"',
                "[upload]",
                'upload_delay = "1ms"',
                'delete_delay = "1ms"',
                "",
                "[storage]",
                f'work_dir = "{work_dir}"',
                "",
                "[[mounts]]",
                'name = "local"',
                'type = "localfs"',
                "[mounts.params]",
                f'root_path = "{remote_dir}"',
                "",
            ]
        ),
        encoding="utf-8",
    )
    return config


def stop_core(binary: Path, config: Path) -> None:
    subprocess.run(
        [
            str(binary),
            "core",
            "stop",
            "--force",
            "--config",
            str(config),
        ],
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
        check=False,
    )


def measure(
    name: str,
    binary: Path,
    base: Path,
    payload: Path,
    size_mib: int,
    runs: int,
    timeout_s: int,
) -> dict[str, object]:
    config = write_config(base, base / "work", base / "remote")
    remote = base / "remote" / "put.bin"
    samples: list[float] = []
    try:
        for index in range(1, runs + 1):
            stop_core(binary, config)
            remote.unlink(missing_ok=True)
            started = time.monotonic()
            result = subprocess.run(
                [
                    str(binary),
                    "fs",
                    "--config",
                    str(config),
                    "put",
                    "--wait-timeout",
                    f"{timeout_s}s",
                    str(payload),
                    "/local/put.bin",
                ],
                capture_output=True,
                text=True,
                timeout=timeout_s + 120,
                check=False,
            )
            elapsed = time.monotonic() - started
            if result.returncode != 0:
                print(f"{name}: run {index} failed: {result.stderr.strip()}", file=sys.stderr)
                raise SystemExit(1)
            expected = size_mib << 20
            actual = remote.stat().st_size if remote.exists() else -1
            if actual != expected:
                print(
                    f"{name}: run {index} wrote {actual} bytes, want {expected}",
                    file=sys.stderr,
                )
                raise SystemExit(1)
            samples.append(elapsed)
            print(f"{name}: run {index} {elapsed:.3f}s", flush=True)
    finally:
        stop_core(binary, config)
    median = statistics.median(samples)
    return {
        "name": name,
        "binary": binary,
        "samples": samples,
        "median": median,
        "mib_per_s": (size_mib / median) if median else float("inf"),
    }


def print_summary(results: list[dict[str, object]]) -> None:
    print()
    print("| binary | runs (s) | median | throughput |")
    print("| --- | --- | --- | --- |")
    for result in results:
        runs = ", ".join(f"{sample:.3f}" for sample in result["samples"])
        print(
            f"| {result['name']} | {runs} | {result['median']:.3f} s "
            f"| {result['mib_per_s']:.1f} MiB/s |"
        )
    if len(results) == 2:
        baseline, candidate = results
        ratio = candidate["median"] / baseline["median"]
        print()
        print(f"candidate / baseline = {ratio:.2f}x (lower is faster)")
        if ratio < 1:
            print(f"candidate is {(1 / ratio):.1f}x faster")


def parse_args(argv: list[str]) -> argparse.Namespace:
    parser = argparse.ArgumentParser(
        description="Benchmark qrypt fs put against a local mount.",
        formatter_class=argparse.ArgumentDefaultsHelpFormatter,
    )
    parser.add_argument("--runs", type=int, default=5, help="measured runs per binary")
    parser.add_argument("--size-mib", type=int, default=8, help="payload size in MiB")
    parser.add_argument(
        "--candidate",
        type=Path,
        help="qrypt binary to measure; built from this checkout when omitted",
    )
    parser.add_argument(
        "--baseline",
        type=Path,
        help="optional reference qrypt binary to compare against",
    )
    parser.add_argument(
        "--timeout-s",
        type=int,
        default=60,
        help="fs put --wait-timeout value in seconds",
    )
    parser.add_argument(
        "--keep",
        action="store_true",
        help="keep the temporary config/work trees for inspection",
    )
    args = parser.parse_args(argv)
    if args.runs < 1:
        parser.error("--runs must be at least 1")
    if args.size_mib < 1:
        parser.error("--size-mib must be at least 1")
    if args.baseline is not None and not args.baseline.is_file():
        parser.error(f"--baseline {args.baseline} is not a file")
    if args.candidate is not None and not args.candidate.is_file():
        parser.error(f"--candidate {args.candidate} is not a file")
    return args


def main(argv: list[str]) -> int:
    args = parse_args(argv)
    if args.size_mib >= LARGE_UPLOAD_QUIET_THRESHOLD_MIB:
        print(
            f"note: {args.size_mib} MiB is at or above the large-upload threshold; "
            "each run also waits for the 60s quiet window",
            file=sys.stderr,
        )

    # Keep the tree short: macOS limits the control socket path (unix sun_path)
    # to 104 bytes, and a long TMPDIR prefix plus work/run/control.sock can
    # exceed that before the Core even starts.
    short_root = Path("/tmp") if Path("/tmp").is_dir() else Path(tempfile.gettempdir())
    work = Path(tempfile.mkdtemp(prefix="qpb.", dir=short_root))
    try:
        candidate = args.candidate
        if candidate is None:
            candidate = work / "qrypt-candidate"
            build_binary(candidate)
        payload = work / "payload.bin"
        write_payload(payload, args.size_mib)

        binaries: list[tuple[str, Path]] = []
        if args.baseline is not None:
            binaries.append(("baseline", args.baseline))
        binaries.append(("candidate", candidate))

        results = []
        for name, binary in binaries:
            base = work / name
            base.mkdir(parents=True, exist_ok=True)
            results.append(
                measure(name, binary, base, payload, args.size_mib, args.runs, args.timeout_s)
            )
        print_summary(results)
        print(f"\nwork tree: {'kept at ' + str(work) if args.keep else '(removed)'}")
        return 0
    finally:
        if not args.keep:
            shutil.rmtree(work, ignore_errors=True)


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
