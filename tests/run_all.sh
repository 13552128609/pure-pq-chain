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
ran=0
expected=$(ls tests/[0-9][0-9]_*.sh | wc -l)
for t in tests/[0-9][0-9]_*.sh; do
  name=$(basename "$t" .sh)
  [ -n "${ONLY:-}" ] && [[ "$name" != *"$ONLY"* ]] && continue
  echo "=== $name"
  start=$(date +%s)
  "$t" > /dev/null 2>&1; rc=$?
  dur=$(( $(date +%s) - start ))
  passes=$(grep -c ' PASS: ' "$PQ_EVIDENCE/$name.log" 2>/dev/null || true); passes=${passes:-0}
  fails=$(grep -c ' FAIL: ' "$PQ_EVIDENCE/$name.log" 2>/dev/null || true); fails=${fails:-0}
  ran=$((ran+1))
  res=PASS
  # A test passes only with exit 0, zero FAIL lines, at least one PASS and a PASSED result line.
  if [ "$rc" -ne 0 ] || [ "$fails" -ne 0 ] || [ "$passes" -eq 0 ] || ! grep -q "RESULT: $name PASSED" "$PQ_EVIDENCE/$name.log"; then
    res="**FAIL**"; total_fail=$((total_fail+1))
  fi
  echo "$res ($dur s, $passes passed, $fails failed)"
  echo "| $name | $res | ${dur}s | $passes / $((passes+fails)) | [$name.log]($name.log) |" >> "$S"
done
echo >> "$S"; echo "- finished: $(date '+%Y-%m-%d %H:%M:%S %z')" >> "$S"
if [ -z "${ONLY:-}" ] && [ "$ran" -ne "$expected" ]; then
  echo "- overall: **INCOMPLETE** - only $ran of $expected tests ran" >> "$S"; total_fail=$((total_fail+1))
elif [ "$total_fail" -eq 0 ]; then
  echo "- overall: **ALL PASSED** ($ran tests)" >> "$S"
else
  echo "- overall: **$total_fail of $ran test(s) FAILED**" >> "$S"
fi
cat "$S"
exit "$total_fail"
