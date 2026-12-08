#!/usr/bin/env bash
# Run the Windows unit-test gate (ci.yaml test-windows) from WSL.
#
# The Windows child process keeps the launching directory as its working
# directory. When that directory is a WSL path the child gets a UNC cwd
# (\\wsl.localhost\...), where cwd-relative helpers such as testing.Chdir fail
# and TempDir cleanup cannot delete the current directory. This script mirrors
# the working tree onto the Windows system drive, cross-compiles the test
# binaries there, and runs every package from a drive-backed directory through
# scripts/ci/test-windows, which hands the tests an absolute argv[0] (WSL
# interop lowers argv[0] to the base name and replaces the child PATH with the
# Windows one, which breaks tests that re-exec os.Args[0]).
#
# The package list is read from .github/workflows/ci.yaml, so the local run and
# the Windows job cannot drift apart.
#
# Usage:
#   scripts/ci/test-windows.sh [--keep] [-h|--help]
#
# Environment:
#   QRYPT_WIN_TEST_TIMEOUT  per-package go test timeout (default 14m)
#
# Requires WSL with interop enabled and the Windows system drive at /mnt/c.
set -euo pipefail

ROOT="$(CDPATH='' cd -- "$(dirname -- "$0")/../.." && pwd)"
CI_FILE="$ROOT/.github/workflows/ci.yaml"

usage() {
  cat <<'EOF'
Usage: scripts/ci/test-windows.sh [--keep]

Cross-compiles the ci.yaml test-windows package list for windows/amd64, then
runs every test binary from a directory on the Windows system drive.

Options:
  --keep         keep the staged tree and binaries (prints the Windows path)
  -h, --help     show this help
EOF
}

keep=0
while [ "$#" -gt 0 ]; do
  case "$1" in
    --keep) keep=1 ;;
    -h | --help)
      usage
      exit 0
      ;;
    *)
      echo "test-windows: unknown option: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
  shift
done

timeout_per_package="${QRYPT_WIN_TEST_TIMEOUT:-14m}"

if [ ! -d /mnt/c ] || ! command -v wslpath >/dev/null 2>&1; then
  echo "test-windows: requires WSL with the Windows system drive at /mnt/c" >&2
  exit 1
fi

cmd_exe=/mnt/c/Windows/System32/cmd.exe
if [ ! -x "$cmd_exe" ]; then
  cmd_exe="$(command -v cmd.exe || true)"
fi
if [ -z "$cmd_exe" ]; then
  echo "test-windows: cannot find cmd.exe; is WSL interop enabled?" >&2
  exit 1
fi

# Resolve the staging area from a Windows working directory: a UNC cwd makes
# cmd.exe reject the launch, and %LOCALAPPDATA% always names a real drive path.
local_appdata="$(cd /mnt/c/Windows && "$cmd_exe" /c 'echo %LOCALAPPDATA%' | tr -d '\r' | tail -n 1)"
case "$local_appdata" in
  [A-Za-z]:*) ;;
  *)
    echo "test-windows: cannot resolve %LOCALAPPDATA% (got '${local_appdata:-empty}')" >&2
    exit 1
    ;;
esac
stage_root="$(wslpath -u "$local_appdata")/qrypt-win-tests"
mkdir -p "$stage_root"
run_dir="$(mktemp -d "$stage_root/run.XXXXXX")"
mirror="$run_dir/repo"
bindir="$run_dir/bin"
mkdir -p "$mirror" "$bindir"

cleanup() {
  if [ "$keep" -eq 1 ]; then
    echo "test-windows: kept $(wslpath -w "$run_dir")"
  else
    rm -rf "$run_dir"
  fi
}
trap cleanup EXIT

package_list="$(awk '
  /^  test-windows:/ { job = 1; next }
  job && /^  [A-Za-z_-]+:/ { job = 0 }
  job && /- name: Unit tests \(main module\)/ { step = 1; next }
  step && /go test -count=1 / {
    sub(/^.*go test -count=1 /, "")
    print
    exit
  }
' "$CI_FILE")"
if [ -z "$package_list" ]; then
  echo "test-windows: cannot read the package list from .github/workflows/ci.yaml" >&2
  exit 1
fi

echo "== mirror working tree to $(wslpath -w "$mirror") =="
tar -C "$ROOT" --exclude=./.git --exclude=./artifacts -cf - . | tar -C "$mirror" -xf -
cd "$mirror"
module="$(go list -m)"

echo "== build windows/amd64 test binaries =="
launcher="$bindir/launcher.exe"
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -o "$launcher" ./scripts/ci/test-windows
# shellcheck disable=SC2086 # package_list is an intentional space-separated pattern list.
packages="$(GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go list -tags nocgo $package_list)"

queue=()
skipped=0
build_failures=0
for pkg in $packages; do
  name="${pkg#"$module"/}"
  exe="$bindir/${name//\//_}.exe"
  if ! GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go test -c -tags nocgo -o "$exe" "$pkg" \
    >/dev/null 2>"$run_dir/build.log"; then
    echo "FAIL build $name" >&2
    sed -n '1,20p' "$run_dir/build.log" >&2
    build_failures=$((build_failures + 1))
    continue
  fi
  if [ -f "$exe" ]; then
    queue+=("$pkg")
  else
    skipped=$((skipped + 1))
  fi
done

pass=0
fail=0
for pkg in "${queue[@]}"; do
  name="${pkg#"$module"/}"
  exe="$bindir/${name//\//_}.exe"
  log="$run_dir/${name//\//_}.log"
  if (cd "$mirror/$name" && "$launcher" "$(wslpath -w "$exe")" -test.timeout="$timeout_per_package") \
    >"$log" 2>&1; then
    pass=$((pass + 1))
    echo "ok   $name"
  else
    fail=$((fail + 1))
    echo "FAIL $name"
    tail -n 30 "$log" | sed 's/^/     /'
  fi
done

echo "== windows tests: ${pass} passed, ${fail} failed, ${skipped} without tests, ${build_failures} build failures =="
if [ "$fail" -ne 0 ] || [ "$build_failures" -ne 0 ]; then
  exit 1
fi
