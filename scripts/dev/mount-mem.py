#!/usr/bin/env python3
"""Measure the resident memory of an isolated mount under sustained/random reads.

Starts a disposable localfs mount (own mount point, QRYPT_HOME, and read cache)
through the same isolated-mount plumbing as `read-ab.py`, samples the mount
process group's RSS every 50 ms while reading one file, and reports peak RSS
together with throughput and the mount's read-memory diagnostics. It never
touches a configured mount or user credentials.

Use it as the memory baseline when changing the read cache, the hot-chunk
budget, or the Core data plane: the numbers below are comparable across builds
because the workload, cache size, and sampling are fixed.

Example:
  scripts/dev/mount-mem.py --mode both --size 512m --cache 512M

Example with a read cache disabled (in-memory hot chunks only):
  scripts/dev/mount-mem.py --mode seq --size 512m --cache 0

Baseline (1 GiB localfs file, 512 MiB sequential read, 512 MiB cache,
32-chunk hot budget, 2026-12-09): peak RSS 71-74 MiB sequential and 80-102 MiB
for 64 x 4 MiB random reads (the random run includes the async cache write
queue); the same workload peaked at 137-145 MiB with the old 96-chunk hot
budget. Treat those as the regression baseline, not a target for other
machines.

Requires Python 3.11+ (tomllib).
"""

from __future__ import annotations

import argparse
import json
import os
import random
import shutil
import subprocess
import sys
import tempfile
import threading
import time

from pathlib import Path

REPO = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(Path(__file__).resolve().parent))
from qrypt_ab import F_NOCACHE, Side, parse_size  # noqa: E402 - the module path is set up first

SAMPLE_INTERVAL = 0.05


def build_binary(path: Path) -> Path:
    path.parent.mkdir(parents=True, exist_ok=True)
    subprocess.run(["go", "build", "-o", str(path), "./cmd/qrypt"], cwd=REPO, check=True)
    return path


def create_file(path: Path, size: int) -> None:
    block = os.urandom(1 << 20)
    remaining = size
    with path.open("wb") as fh:
        while remaining > 0:
            chunk = min(remaining, len(block))
            fh.write(block[:chunk])
            remaining -= chunk


def group_rss_kb(pgid: int) -> int:
    try:
        out = subprocess.run(
            ["ps", "-o", "rss=", "-g", str(pgid)],
            capture_output=True,
            text=True,
            check=False,
        ).stdout
        return sum(int(part) for part in out.split())
    except (OSError, ValueError):
        return 0


def run_reads(local_path: Path, mode: str, total: int, file_size: int, reads: int, read_len: int) -> int:
    fd = os.open(local_path, os.O_RDONLY)
    try:
        try:
            import fcntl

            fcntl.fcntl(fd, F_NOCACHE, 1)
        except (ImportError, OSError):
            pass
        got = 0
        if mode == "seq":
            offset = 0
            while got < total:
                data = os.pread(fd, min(1 << 20, total - got), offset)
                if not data:
                    break
                offset += len(data)
                got += len(data)
        else:
            rnd = random.Random(7)
            for _ in range(reads):
                offset = rnd.randrange(0, max(1, file_size - read_len))
                pos = 0
                while pos < read_len:
                    data = os.pread(fd, min(1 << 20, read_len - pos), offset + pos)
                    if not data:
                        break
                    pos += len(data)
                    got += len(data)
        return got
    finally:
        os.close(fd)


def read_memory_stats(binary: Path, config: Path, home: Path) -> dict:
    env = dict(os.environ)
    env["QRYPT_HOME"] = str(home)
    query = subprocess.run(
        [str(binary), "debug", "read-memory", "-c", str(config), "--all-mounts", "--json"],
        env=env,
        capture_output=True,
        text=True,
        check=False,
    )
    if query.returncode != 0:
        return {"error": query.stderr.strip() or f"exit {query.returncode}"}
    try:
        payload = json.loads(query.stdout)
    except json.JSONDecodeError as err:
        return {"error": f"invalid JSON: {err}"}
    data = payload.get("data", payload)
    runtime = data.get("runtime") or {}
    mem = runtime.get("mem") or {}
    mounts = data.get("mounts") or []
    mount = mounts[0] if mounts else {}
    mount_runtime = mount.get("runtime") or {}
    cache = mount.get("cache") or {}
    return {
        "heap_alloc": mem.get("heap_alloc", 0),
        "hot_chunk_bytes": mount_runtime.get("hot_chunk_bytes", 0),
        "hot_chunk_limit": mount_runtime.get("hot_chunk_limit", 0),
        "cache_bytes": cache.get("bytes", 0),
        "pinned_bytes": cache.get("pinned_bytes", 0),
        "diagnostics": [item.get("code") for item in (data.get("diagnostics") or [])],
    }


def measure(args: argparse.Namespace, binary: Path, root: Path, config: Path) -> list[dict]:
    remote = root / "remote"
    remote.mkdir(parents=True)
    work = root / "work"
    work.mkdir()
    file_size = parse_size(args.file_size)
    total = min(parse_size(args.size), file_size)
    data_path = remote / "big.bin"
    create_file(data_path, file_size)

    side = Side("mem", binary, root / "side", "local", "/big.bin", config, cache=args.cache)
    side.start(log_level="info")
    print(f"mounted {side.mnt} (cache={args.cache})", flush=True)
    pgid = os.getpgid(side.proc.pid)
    peak = {"rss": 0}
    stop = threading.Event()

    def sample() -> None:
        while not stop.is_set():
            peak["rss"] = max(peak["rss"], group_rss_kb(pgid))
            time.sleep(args.sample_interval)

    sampler = threading.Thread(target=sample, daemon=True)
    sampler.start()
    runs: list[dict] = []
    try:
        modes = ["seq", "random"] if args.mode == "both" else [args.mode]
        for mode in modes:
            peak["rss"] = 0
            started = time.time()
            got = run_reads(
                side.local_path,
                mode,
                total,
                file_size,
                args.reads,
                parse_size(args.read_len),
            )
            elapsed = time.time() - started
            result = {
                "mode": mode,
                "bytes": got,
                "seconds": round(elapsed, 3),
                "mbps": round(got / elapsed / 1e6) if elapsed else 0,
                "peak_rss": peak["rss"] * 1024,
            }
            if args.stats:
                result["memory"] = read_memory_stats(binary, config, side.home)
            runs.append(result)
            if not args.json:
                print(format_result(result), flush=True)
    finally:
        stop.set()
        sampler.join(timeout=1)
        side.stop()
    return runs


def format_result(result: dict) -> str:
    row = (
        f"MODE={result['mode']} BYTES={result['bytes']} SECONDS={result['seconds']:.2f}"
        f" MBPS={result['mbps']} PEAK_RSS_MB={result['peak_rss'] / 1048576:.0f}"
    )
    memory = result.get("memory") or {}
    if "error" in memory:
        return f"{row} STATS_ERR={memory['error']}"
    if memory:
        row += (
            f" HEAP_ALLOC_MB={memory.get('heap_alloc', 0) / 1048576:.0f}"
            f" HOT_BYTES_MB={memory.get('hot_chunk_bytes', 0) / 1048576:.0f}"
            f" HOT_LIMIT={memory.get('hot_chunk_limit', 0)}"
            f" CACHE_BYTES_MB={memory.get('cache_bytes', 0) / 1048576:.0f}"
            f" PINNED_MB={memory.get('pinned_bytes', 0) / 1048576:.0f}"
            f" DIAG={memory.get('diagnostics') or []}"
        )
    return row


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--binary", default=str(REPO / ".cache" / "dev" / "qrypt-mount-mem"), help="qrypt binary (built on demand)")
    parser.add_argument("--mode", choices=["seq", "random", "both"], default="both")
    parser.add_argument("--file-size", default="1g", help="size of the localfs fixture file")
    parser.add_argument("--size", default="512m", help="sequential read volume; also the random total when --mode random")
    parser.add_argument("--cache", default="512M", help='isolated read cache size; "0" disables it')
    parser.add_argument("--reads", type=int, default=64, help="number of random reads")
    parser.add_argument("--read-len", default="4m", help="size of each random read")
    parser.add_argument("--sample-interval", type=float, default=SAMPLE_INTERVAL, help="RSS sampling interval in seconds")
    parser.add_argument("--stats", action="store_true", help="also print debug read-memory counters")
    parser.add_argument("--json", action="store_true", help="print one JSON object per run instead of a table")
    parser.add_argument("--keep", action="store_true", help="keep the temporary mount root")
    args = parser.parse_args(argv)

    binary = Path(args.binary)
    if not binary.exists():
        build_binary(binary)

    root = Path(tempfile.mkdtemp(prefix="qrypt-mount-mem-"))
    try:
        remote = root / "remote"
        work = root / "work"
        config = root / "qrypt.toml"
        config.write_text(
            f"""
mount_point = "{root}/mnt"
[storage]
read_cache_dir = "{work}/cache/read"
upload_dir = "{work}/upload"
state_dir = "{work}/state"
[debug]
enabled = true
[upload]
upload_delay = "10ms"
delete_delay = "10ms"
[[mounts]]
name = "local"
type = "localfs"
[mounts.params]
root_path = "{remote}"
""",
            encoding="utf-8",
        )
        runs = measure(args, binary, root, config)
        if args.json:
            for result in runs:
                print(json.dumps(result))
        return 0
    finally:
        if not args.keep:
            shutil.rmtree(root, ignore_errors=True)
        else:
            print(f"kept {root}", flush=True)


if __name__ == "__main__":
    sys.exit(main())
