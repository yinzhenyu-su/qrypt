#!/usr/bin/env bash
# Fetch the complete logs of a GitHub Actions run, including the crash output
# that `gh run view --log-failed` truncates.
#
#   ./scripts/ci/fetch-run-log.sh <run-id>                 # failed jobs only
#   ./scripts/ci/fetch-run-log.sh <run-id> --all           # every job
#   ./scripts/ci/fetch-run-log.sh <run-id> --job <job-id>  # one job, by id
#   ./scripts/ci/fetch-run-log.sh <run-id> --grep 'x'      # add a line filter
#   ./scripts/ci/fetch-run-log.sh <run-id> --raw           # print the logs
#   ./scripts/ci/fetch-run-log.sh <run-id> --repo o/name   # override the repo
#
# Logs land in $QRYPT_CI_LOG_DIR or $TMPDIR/qrypt-ci-logs/<run-id>/, one file
# per job, and a compact failure summary is printed. --raw prints the whole
# sanitized log instead of the summary.
#
# Why not `gh run view --log-failed`: that path returns a short excerpt, and a
# runtime crash (fatal error, panic during panic) loses the goroutine dump
# exactly when it matters. The jobs API returns the full stream, but it carries
# terminal escapes, so the fetch needs --allow-escape-sequences and this script
# strips them. --max-lines caps the matching lines per job (default 200).
#
# Optional: QRYPT_CI_LOG_DIR, QRYPT_CI_LOG_MAX_LINES.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$ROOT"

usage() {
  sed -n '2,23p' "${BASH_SOURCE[0]}" | sed -E 's/^# ?//' >&2
}

run_id=""
job_id=""
repo="${QRYPT_CI_REPO:-}"
all_jobs=0
raw=0
max_lines="${QRYPT_CI_LOG_MAX_LINES:-200}"
extra=""

while [ $# -gt 0 ]; do
  case "$1" in
    -h | --help)
      usage
      exit 0
      ;;
    --job)
      job_id="${2:?--job needs a job id}"
      shift 2
      ;;
    --all)
      all_jobs=1
      shift
      ;;
    --raw)
      raw=1
      shift
      ;;
    --max-lines)
      max_lines="${2:?--max-lines needs a count}"
      shift 2
      ;;
    --grep)
      extra="${2:?--grep needs a regex}"
      shift 2
      ;;
    --repo)
      repo="${2:?--repo needs owner/name}"
      shift 2
      ;;
    -*)
      echo "fetch-run-log: unknown option $1" >&2
      usage
      exit 2
      ;;
    *)
      run_id="$1"
      shift
      ;;
  esac
done

if [ -z "$run_id" ]; then
  usage
  exit 2
fi
if ! command -v gh >/dev/null 2>&1; then
  echo "fetch-run-log: gh (GitHub CLI) is required" >&2
  exit 1
fi
if [ -z "$repo" ]; then
  repo="$(gh repo view --json nameWithOwner -q .nameWithOwner)"
fi

log_dir="${QRYPT_CI_LOG_DIR:-${TMPDIR:-/tmp}/qrypt-ci-logs/$run_id}"
mkdir -p "$log_dir"

esc=$'\033'
sanitize() {
  # gh prefixes each line with an RFC3339 timestamp; the API stream also
  # carries ANSI colors from the runner's log formatter.
  sed -E "s/${esc}\[[0-9;]*[A-Za-z]//g; s/^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]+Z[[:space:]]?//"
}

failure_re='^(--- FAIL|FAIL[[:space:]]|fatal error:|panic:|panic during panic|##\[error\]|Error:|Exception)'
if [ -n "$extra" ]; then
  failure_re="(${failure_re})|(${extra})"
fi

fetch_job() {
  local id="$1" name="$2" slug out err
  slug="$(printf '%s' "$name" | tr -c 'A-Za-z0-9._-' '-' | sed -E 's/^-+//; s/-+$//')"
  out="$log_dir/${slug}.log"
  err="$log_dir/${slug}.fetch.err"
  if ! gh api "repos/$repo/actions/jobs/$id/logs" --allow-escape-sequences \
    >"$out.tmp" 2>"$err"; then
    echo "fetch-run-log: job $id ($name) log fetch failed: $(tail -1 "$err")" >&2
    rm -f "$out.tmp" "$err"
    return 1
  fi
  sanitize <"$out.tmp" >"$out"
  rm -f "$out.tmp" "$err"
  printf '%s\n' "$out"
}

print_matches() {
  local file="$1" total
  if [ "$raw" -eq 1 ]; then
    cat "$file"
    return 0
  fi
  total="$(grep -cE "$failure_re" "$file" || true)"
  if [ "$total" -eq 0 ]; then
    echo "(no lines matched; use --raw for the full log)"
    return 0
  fi
  grep -E "$failure_re" "$file" | head -n "$max_lines"
  if [ "$total" -gt "$max_lines" ]; then
    echo "... $((total - max_lines)) more matching lines; use --raw for the full log"
  fi
}

if [ -n "$job_id" ]; then
  info="$(gh api "repos/$repo/actions/jobs/$job_id" --jq '[.name, .conclusion] | @tsv')"
  name="${info%%$'\t'*}"
  conclusion="${info##*$'\t'}"
  printf '== job: %s (%s)\n' "$name" "$conclusion"
  log="$(fetch_job "$job_id" "$name")"
  print_matches "$log"
  printf 'full log: %s\n' "$log"
  exit 0
fi

conclusion="$(gh api "repos/$repo/actions/runs/$run_id" --jq .conclusion)"
printf '== %s run %s: %s\n' "$repo" "$run_id" "${conclusion:-in_progress}"
printf '== log dir: %s\n' "$log_dir"

found=0
while IFS=$'\t' read -r id name job_conclusion; do
  if [ -z "$id" ]; then
    continue
  fi
  if [ "$all_jobs" -eq 0 ] && [ "$job_conclusion" != "failure" ]; then
    continue
  fi
  if [ "$job_conclusion" = "skipped" ]; then
    # Skipped jobs never upload a log stream.
    continue
  fi
  found=1
  printf '\n== job: %s (%s)\n' "$name" "${job_conclusion:-unknown}"
  if ! log="$(fetch_job "$id" "$name")"; then
    continue
  fi
  print_matches "$log"
  printf 'full log: %s\n' "$log"
done < <(gh api "repos/$repo/actions/runs/$run_id/jobs" --paginate \
  --jq '.jobs[] | [.id, .name, .conclusion] | @tsv')

if [ "$found" -eq 0 ]; then
  echo "no failed jobs in this run (use --all to fetch every job)"
fi
