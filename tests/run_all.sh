#!/usr/bin/env bash
# Runs every test script and writes evidence/<run>/SUMMARY.md.
#   ./tests/run_all.sh                 -> tests/evidence/latest/
#   PQ_EVIDENCE=tests/evidence/2026-12-04 RACE=1 ./tests/run_all.sh
set -uo pipefail
cd "$(dirname "$0")/.."
export PQ_EVIDENCE=${PQ_EVIDENCE:-tests/evidence/latest}
PQ_EVIDENCE=$(mkdir -p "$PQ_EVIDENCE" && cd "$PQ_EVIDENCE" && pwd); export PQ_EVIDENCE
S=$PQ_EVIDENCE/SUMMARY.md
{
  echo "# PQ-Chain test run"
  echo
  echo "- started: $(date '+%Y-%m-%d %H:%M:%S %z')"
  echo "- git: $(git rev-parse --short HEAD)$(git diff --quiet || echo ' (+ uncommitted changes)')"
  echo "- machine: $(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2 | xargs), $(nproc) CPUs, $(go version | cut -d' ' -f3)"
  echo
  echo "| test | result | duration | checks passed | evidence |"
  echo "| --- | --- | --- | --- | --- |"
} > "$S"
total_fail=0
for t in tests/[0-9][0-9]_*.sh; do
  name=$(basename "$t" .sh)
  [ -n "${ONLY:-}" ] && [[ "$name" != *"$ONLY"* ]] && continue
  echo "=== $name"
  start=$(date +%s)
  "$t" > /dev/null 2>&1; rc=$?
  dur=$(( $(date +%s) - start ))
  passes=$(grep -c ' PASS: ' "$PQ_EVIDENCE/$name.log" 2>/dev/null || echo 0)
  fails=$(grep -c ' FAIL: ' "$PQ_EVIDENCE/$name.log" 2>/dev/null || echo 0)
  res=PASS; [ "$rc" -ne 0 ] && res="**FAIL**" && total_fail=$((total_fail+1))
  echo "$res ($dur s, $passes passed, $fails failed)"
  echo "| $name | $res | ${dur}s | $passes / $((passes+fails)) | [$name.log]($name.log) |" >> "$S"
done
echo >> "$S"; echo "- finished: $(date '+%Y-%m-%d %H:%M:%S %z')" >> "$S"
[ "$total_fail" -eq 0 ] && echo "- overall: **ALL PASSED**" >> "$S" || echo "- overall: **$total_fail test(s) FAILED**" >> "$S"
cat "$S"
exit "$total_fail"
