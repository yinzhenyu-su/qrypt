#!/usr/bin/env python3
"""Measure sequential cold-read throughput of the Core download path.

Streaming reads (`fs get`/`fs cat`, HTTP GET bodies, sync destinations) are the
download-shaped path: the Core streams the file for as long as the consumer
keeps reading. This script builds a client from the current worktree (or reuses
--binary), runs `qrypt fs cat` for a cloud file, reads only a bounded prefix,
and reports MiB/s. Use it as the baseline when changing bulk parts, prefetch
policy, or chunk size on the read plane.

The user's real mount is only read: the script writes nothing to the cloud and
removes its temporary home and client binary on exit. Each run gets a fresh
QRYPT_HOME, so the CLI does not join any resident Core: it starts a disposable
Core from the same binary, which then serves the read. That makes the numbers
cold and reproducible regardless of what build the user's Core runs, and the
disposable Core is killed together with the run.

Example:
  scripts/dev/read-bench.py --path /quark-download/videos/sample.mp4 \
      --bytes 256MiB --repeat 2

`policy-ab` builds the same worktree once per BulkPolicy variant, patches only
`pkg/drive/read_policy.go` in place (restored on exit, and refused when the file
is dirty), then starts a disposable Core and HTTP gateway against the user's
configured drives with a zero-byte read cache. It measures the HTTP range-read
path that streaming clients take, so the bulk window, streams and
min-parallel-size are what actually run. Each variant gets a fresh home, so
time-to-first-byte and peak RSS are cold and directly comparable:

  scripts/dev/read-bench.py policy-ab --path /cloud/videos/sample.mkv \
      --offsets 2600,3200 --bytes 32MiB --concurrency 4

Peak RSS is sampled from the Core process. Treat a variant as better only when
peak RSS drops *and* time does not rise: allocation churn, not the window size,
sets the Core's high-water mark.

Baseline (quark-download, 2026-12-09): one session measured single-stream
interactive windows at 4-6 MB/s and bulk parts at 8.8 MB/s, but a later paired
rerun on the same CDN saw no reliable gain (both 4-6 MB/s). Every run is cold
(fresh home and Core); repeat and alternate builds on the same file, and treat
the delta as CDN- and time-dependent rather than a fixed ratio.
"""

from __future__ import annotations

import argparse
import concurrent.futures
import http.client
import os
import re
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.parse
from pathlib import Path

REPO = Path(__file__).resolve().parents[2]
SUFFIXES = {"kib": 1 << 10, "mib": 1 << 20, "gib": 1 << 30}


def parse_size(raw: str) -> int:
    text = raw.strip().lower()
    for suffix, scale in SUFFIXES.items():
        if text.endswith(suffix):
            return int(float(text[: -len(suffix)]) * scale)
    if text.endswith("kb"):
        return int(float(text[:-2]) * 1000)
    if text.endswith("mb"):
        return int(float(text[:-2]) * 1000**2)
    if text.endswith("gb"):
        return int(float(text[:-2]) * 1000**3)
    return int(float(text))


def build_client(out: Path) -> Path:
    binary = out / "qrypt"
    started = time.perf_counter()
    subprocess.run(
        ["go", "build", "-buildvcs=false", "-o", str(binary), "./cmd/qrypt"],
        cwd=REPO,
        check=True,
    )
    print(f"built {binary} in {time.perf_counter() - started:.1f}s")
    return binary


def core_version(binary: Path) -> str:
    proc = subprocess.run(
        [str(binary), "version"], capture_output=True, text=True, check=False
    )
    first = proc.stdout.strip().splitlines()[:1]
    return first[0] if first else proc.stderr.strip()


def stop_core(binary: Path, env: dict[str, str]) -> None:
    """Stop the disposable Core this run started (it detaches from the client)."""
    try:
        subprocess.run(
            [str(binary), "core", "stop"],
            env=env,
            capture_output=True,
            timeout=15,
            check=False,
        )
    except (subprocess.TimeoutExpired, OSError):
        pass


def run_once(binary: Path, home: Path, args: argparse.Namespace) -> tuple[float, str]:
    shutil.rmtree(home, ignore_errors=True)
    home.mkdir(parents=True)
    env = dict(os.environ)
    env["QRYPT_HOME"] = str(home)
    cmd = [str(binary), "fs", "cat", args.path]
    if args.raw:
        cmd.append("--raw")
    proc = subprocess.Popen(
        cmd,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        env=env,
        start_new_session=True,
    )
    total = 0
    started = time.perf_counter()
    try:
        while total < args.bytes:
            chunk = proc.stdout.read(min(8 << 20, args.bytes - total))
            if not chunk:
                break
            total += len(chunk)
    finally:
        elapsed = time.perf_counter() - started
        # The CLI starts a disposable Core in its own session; kill the whole
        # group so a bounded read does not leave a server behind.
        try:
            os.killpg(os.getpgid(proc.pid), signal.SIGKILL)
        except ProcessLookupError:
            pass
        _, err = proc.communicate()
        stop_core(binary, env)
    rate = total / elapsed / 1_000_000 if elapsed > 0 else 0.0
    return rate, (f"{total / (1 << 20):.1f} MiB in {elapsed:.2f}s = {rate:.1f} MB/s"
                  if total else f"0 bytes in {elapsed:.2f}s ({err.decode()[-400:]})")


def bench_throughput(argv: list[str]) -> int:
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--path", required=True,
                    help="mount-qualified file path, e.g. /cloud/videos/x.mp4")
    ap.add_argument("--bytes", type=parse_size, default=256 << 20,
                    help="prefix to consume (default 256MiB)")
    ap.add_argument("--repeat", type=int, default=1, help="runs in order (default 1)")
    ap.add_argument("--raw", action="store_true",
                    help="pass --raw: read backend bytes without decrypt/cache transforms")
    ap.add_argument("--binary", default="",
                    help="benchmark this build (client and disposable Core) instead of building the worktree")
    ap.add_argument("--workdir", default="", help="temporary root (default mktemp -d)")
    args = ap.parse_args(argv)

    root = Path(args.workdir) if args.workdir else Path(tempfile.mkdtemp(prefix="qrypt-read-bench."))
    root.mkdir(parents=True, exist_ok=True)
    keep = bool(args.workdir)
    try:
        binary = Path(args.binary).resolve() if args.binary else build_client(root)
        print(f"client: {core_version(binary)}")
        print(f"path:   {args.path}")
        print(f"limit:  {args.bytes / (1 << 20):.1f} MiB x {args.repeat} run(s)")
        rates = []
        for index in range(args.repeat):
            rate, line = run_once(binary, root / f"home-{index}", args)
            rates.append(rate)
            print(f"run {index + 1}: {line}")
        if len(rates) > 1:
            print(f"mean: {sum(rates) / len(rates):.1f} MB/s "
                  f"(first {rates[0]:.1f}, rest {sum(rates[1:]) / len(rates[1:]):.1f})")
        return 0 if all(rates) else 1
    finally:
        if not keep:
            shutil.rmtree(root, ignore_errors=True)


# --- policy-ab: compare BulkPolicy variants on the HTTP stream path --------

POLICY_FILE = REPO / "pkg/drive/read_policy.go"
BULK_LINE = re.compile(
    r"Bulk:\s+BulkPolicy\{WindowBytes: \d+ << 20, Streams: \d+, "
    r"MinParallelBytes: \d+ << 20\},"
)


def bulk_policy_line(window_mib: int, min_parallel_mib: int, streams: int) -> str:
    return (f"Bulk:        BulkPolicy{{WindowBytes: {window_mib} << 20, "
            f"Streams: {streams}, MinParallelBytes: {min_parallel_mib} << 20}},")


def parse_variants(raw: str) -> list[tuple[str, int, int, int]]:
    variants = []
    for item in raw.split(","):
        name, _, spec = item.partition("=")
        parts = spec.split(":")
        if not name or len(parts) < 2 or len(parts) > 3:
            raise SystemExit(
                f"invalid variant {item!r}; use name=window_mib:min_parallel_mib[:streams]")
        window, parallel = int(parts[0]), int(parts[1])
        streams = int(parts[2]) if len(parts) == 3 else 4
        variants.append((name, window, parallel, streams))
    return variants


def ensure_policy_clean() -> None:
    proc = subprocess.run(
        ["git", "status", "--porcelain", "--", "pkg/drive/read_policy.go"],
        cwd=REPO, capture_output=True, text=True, check=True,
    )
    if proc.stdout.strip():
        raise SystemExit(
            "refusing to run: pkg/drive/read_policy.go has local changes; "
            "commit or stash them before policy-ab")


def write_policy(base_text: str, window: int, parallel: int, streams: int) -> None:
    patched, count = BULK_LINE.subn(bulk_policy_line(window, parallel, streams), base_text, count=1)
    if count != 1:
        raise SystemExit("could not find the DefaultReadPolicy Bulk line to patch")
    POLICY_FILE.write_text(patched)


def build_variant(root: Path, name: str) -> Path:
    binary = root / f"qrypt-{name}"
    subprocess.run(
        ["go", "build", "-buildvcs=false", "-o", str(binary), "./cmd/qrypt"],
        cwd=REPO, check=True,
    )
    return binary


def free_port() -> int:
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


def isolated_config(source: Path, root: Path) -> Path:
    """Point work_dir and read cache at root and force a zero-byte read cache."""
    out, in_cache, work_dir_done, cache_dir_done, forced = [], False, False, False, False
    for line in source.read_text().splitlines():
        stripped = line.strip()
        if stripped.startswith("[") and stripped.endswith("]"):
            in_cache = stripped == "[read_cache]"
            out.append(line)
            continue
        if in_cache and stripped.startswith("max_size"):
            forced = True
            out.append('max_size = "0"')
        elif stripped.startswith("work_dir") and not work_dir_done:
            work_dir_done = True
            out.append(f'work_dir = "{root / "work"}"')
        elif stripped.startswith("read_cache_dir") and not cache_dir_done:
            cache_dir_done = True
            out.append(f'read_cache_dir = "{root / "cache"}"')
        else:
            out.append(line)
    if not forced:
        print("warning: config has no [read_cache].max_size; measurements may "
              "hit the durable cache", file=sys.stderr)
    target = root / "qrypt.toml"
    target.write_text("\n".join(out) + "\n")
    return target


class RSSSampler:
    """Sample the Core's resident set while reads run, keeping peak and last."""

    def __init__(self, pid: int, interval: float = 0.25):
        self.pid, self.interval = pid, interval
        self.peak = self.last = 0
        self._stop = threading.Event()
        self._thread = threading.Thread(target=self._run, daemon=True)

    def _rss(self) -> int:
        proc = subprocess.run(
            ["ps", "-o", "rss=", "-p", str(self.pid)],
            capture_output=True, text=True, check=False,
        )
        try:
            return int(proc.stdout.strip() or 0)
        except ValueError:
            return 0

    def _run(self) -> None:
        while not self._stop.wait(self.interval):
            rss = self._rss()
            if rss:
                self.last = rss
                self.peak = max(self.peak, rss)

    def start(self) -> "RSSSampler":
        self.last = self._rss()
        self.peak = self.last
        self._thread.start()
        return self

    def stop(self) -> None:
        self._stop.set()
        self._thread.join(timeout=2)


def wait_core(binary: Path, env: dict[str, str], config: Path, log_path: Path,
              timeout: float = 60.0) -> int:
    deadline = time.time() + timeout
    while time.time() < deadline:
        proc = subprocess.run(
            [str(binary), "core", "status", "--config", str(config)],
            env=env, capture_output=True, text=True, check=False,
        )
        state = re.search(r"^state:\s*(\S+)", proc.stdout, re.MULTILINE)
        pid = re.search(r"^pid:\s*(\d+)", proc.stdout, re.MULTILINE)
        if state and state.group(1) == "running" and pid:
            return int(pid.group(1))
        time.sleep(0.5)
    tail = log_path.read_text(errors="replace")[-2000:]
    raise SystemExit(f"disposable Core did not become ready:\n{tail}")


def wait_port(port: int, timeout: float = 30.0) -> None:
    deadline = time.time() + timeout
    while time.time() < deadline:
        try:
            with socket.create_connection(("127.0.0.1", port), timeout=1):
                return
        except OSError:
            time.sleep(0.2)
    raise SystemExit(f"HTTP gateway did not listen on port {port}")


def http_read(port: int, token: str, path: str, offset: int,
              size: int) -> tuple[float, float, int, int]:
    """Return (ttfb, total, bytes, status) for one authenticated range read."""
    query = urllib.parse.urlencode({"path": path, "offset": offset, "size": size})
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=180)
    try:
        conn.putrequest("GET", f"/v1/fs/read?{query}")
        conn.putheader("Authorization", f"Bearer {token}")
        conn.putheader("Range", f"bytes={offset}-{offset + size - 1}")
        conn.putheader("Accept-Encoding", "identity")
        conn.endheaders()
        started = time.perf_counter()
        resp = conn.getresponse()
        ttfb, total = None, 0
        while True:
            chunk = resp.read(256 << 10)
            if not chunk:
                break
            if ttfb is None:
                ttfb = time.perf_counter() - started
            total += len(chunk)
        elapsed = time.perf_counter() - started
        return (ttfb or elapsed), elapsed, total, resp.status
    finally:
        conn.close()


def run_scenario(binary: Path, root: Path, config_source: Path, path: str,
                 offsets: list[int], size: int, streams: int, concurrency: int) -> dict:
    home = root / "home"
    shutil.rmtree(home, ignore_errors=True)
    home.mkdir(parents=True)
    config = isolated_config(config_source, root)
    env = dict(os.environ)
    env["QRYPT_HOME"] = str(home)
    core_log = (root / "core.log").open("w", encoding="utf-8")
    core = subprocess.Popen(
        [str(binary), "core", "serve", "--foreground", "--config", str(config), "--keep"],
        env=env, stdout=core_log, stderr=subprocess.STDOUT, start_new_session=True,
    )
    gateway = None
    try:
        pid = wait_core(binary, env, config, root / "core.log")
        port, token = free_port(), os.urandom(8).hex()
        gw_log = (root / "gateway.log").open("w", encoding="utf-8")
        gateway = subprocess.Popen(
            [str(binary), "http", "serve", "--listen", f"127.0.0.1:{port}",
             "--token", token, "--config", str(config)],
            env=env, stdout=gw_log, stderr=subprocess.STDOUT, start_new_session=True,
        )
        wait_port(port)
        sampler = RSSSampler(pid).start()
        started = time.perf_counter()
        if concurrency <= 1:
            reads = [http_read(port, token, path, offset, size) for offset in offsets]
        else:
            with concurrent.futures.ThreadPoolExecutor(max_workers=concurrency) as pool:
                futures = [pool.submit(http_read, port, token, path, offset, size)
                           for offset in offsets]
                reads = [future.result() for future in futures]
        wall = time.perf_counter() - started
        sampler.stop()
        return {
            "reads": list(zip(offsets, reads)),
            "peak_kb": sampler.peak,
            "end_kb": sampler.last,
            "wall": wall,
            "streams": streams,
        }
    finally:
        if gateway is not None:
            gateway.kill()
        subprocess.run([str(binary), "core", "stop"], env=env,
                       capture_output=True, timeout=20, check=False)
        if core.poll() is None:
            core.kill()
        core_log.close()


def policy_ab(argv: list[str]) -> int:
    ap = argparse.ArgumentParser(
        prog="read-bench.py policy-ab",
        description="compare BulkPolicy variants on the HTTP stream path")
    ap.add_argument("--path", required=True,
                    help="mount-qualified file path, e.g. /cloud/videos/x.mkv")
    ap.add_argument("--config", default=str(Path.home() / ".qrypt" / "qrypt.toml"),
                    help="source config with the mount to read (default ~/.qrypt/qrypt.toml)")
    ap.add_argument("--bytes", type=parse_size, default=32 << 20,
                    help="range read per offset (default 32MiB)")
    ap.add_argument("--offsets", default="2600,3200,3800,4400",
                    help="offets in MiB, comma separated (default 2600,3200,3800,4400)")
    ap.add_argument("--variants", default="default=8:8:4,4mib=4:4:4,2mib=2:2:4",
                    help="name=window_mib:min_parallel_mib[:streams] list")
    ap.add_argument("--concurrency", type=int, default=4,
                    help="parallel range reads per offset (default 4; 1 = sequential)")
    ap.add_argument("--workdir", default="", help="temporary root (default mktemp -d)")
    args = ap.parse_args(argv)

    source = Path(args.config).expanduser().resolve()
    if not source.exists():
        raise SystemExit(f"config not found: {source}")
    offsets = [int(item) << 20 for item in args.offsets.split(",") if item.strip()]
    if not offsets:
        raise SystemExit("no offsets given")
    variants = parse_variants(args.variants)

    ensure_policy_clean()
    base_text = POLICY_FILE.read_text()
    root = Path(args.workdir) if args.workdir else Path(tempfile.mkdtemp(prefix="qrypt-policy-ab."))
    root.mkdir(parents=True, exist_ok=True)
    keep = bool(args.workdir)
    rows = []
    try:
        for name, window, parallel, streams in variants:
            write_policy(base_text, window, parallel, streams)
            binary = build_variant(root, name)
            variant_root = root / name
            variant_root.mkdir(parents=True, exist_ok=True)
            seq = run_scenario(binary, variant_root, source, args.path,
                               offsets, args.bytes, streams, 1)
            conc = run_scenario(binary, variant_root, source, args.path,
                                offsets, args.bytes, streams, max(1, args.concurrency))
            rows.append((name, window, parallel, streams, seq, conc))
            print(f"variant {name}: {window}MiB window, {parallel}MiB min parallel, "
                  f"{streams} streams")
            for offset, (ttfb, total, got, status) in seq["reads"]:
                print(f"  seq  off={offset >> 20:>5}MiB status={status} "
                      f"ttfb={ttfb:.2f}s total={total:.2f}s bytes={got / (1 << 20):.1f}MiB")
            print(f"  seq  peak={seq['peak_kb'] / 1024:.1f}MiB end={seq['end_kb'] / 1024:.1f}MiB")
            for offset, (ttfb, total, got, status) in conc["reads"]:
                print(f"  conc off={offset >> 20:>5}MiB status={status} "
                      f"ttfb={ttfb:.2f}s total={total:.2f}s bytes={got / (1 << 20):.1f}MiB")
            print(f"  conc peak={conc['peak_kb'] / 1024:.1f}MiB "
                  f"end={conc['end_kb'] / 1024:.1f}MiB wall={conc['wall']:.2f}s")
        print()
        print("variant          stream   seq peak  seq ttfb  seq time  conc peak  conc time")
        for name, window, parallel, streams, seq, conc in rows:
            seq_ttfb = sum(r[1][0] for r in seq["reads"]) / len(seq["reads"])
            seq_time = sum(r[1][1] for r in seq["reads"]) / len(seq["reads"])
            conc_time = max(r[1][1] for r in conc["reads"])
            print(f"{name:<16} {window:>2}MiB    {seq['peak_kb'] / 1024:>6.1f}MiB  "
                  f"{seq_ttfb:>7.2f}s  {seq_time:>7.2f}s  "
                  f"{conc['peak_kb'] / 1024:>7.1f}MiB  {conc_time:>7.2f}s")
        return 0
    finally:
        POLICY_FILE.write_text(base_text)
        if not keep:
            shutil.rmtree(root, ignore_errors=True)


if __name__ == "__main__":
    _argv = sys.argv[1:]
    if _argv and _argv[0] == "policy-ab":
        sys.exit(policy_ab(_argv[1:]))
    sys.exit(bench_throughput(_argv))
