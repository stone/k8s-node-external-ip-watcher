#!/bin/sh
# Usage: test-summary.sh <title> <log of `go test -v`>
# Prints a Markdown report for $GITHUB_STEP_SUMMARY.
title=$1
log=$2

count() { grep -cE -- "--- $1:" "$log" || true; }
pass=$(count PASS)
fail=$(count FAIL)
skip=$(count SKIP)

echo "### $title"
echo
if grep -qE '^(FAIL|panic:)' "$log"; then
  echo "❌ **Failed**: $pass passed, $fail failed, $skip skipped"
else
  echo "✅ **Passed**: $pass passed, $skip skipped"
fi
echo

if [ "$fail" -gt 0 ] || grep -qE '^(FAIL|panic:)' "$log"; then
  echo "#### Failures"
  echo
  echo '```'
  # t.Errorf/t.Fatalf lines, build errors and panics
  grep -E '^\s+\S+_test\.go:[0-9]+:|\[build failed\]|^\S+\.go:[0-9]+:[0-9]+:|^panic:' "$log" | sed 's/^ *//' | head -50
  echo '```'
  echo
fi

if [ $((pass + fail + skip)) -gt 0 ]; then
  echo "<details><summary>All tests</summary>"
  echo
  echo "| Test | Result | Time |"
  echo "|---|---|---|"
  sed -nE 's/^ *--- (PASS|FAIL|SKIP): (\S+) \((.*)\)$/| \2 | \1 | \3 |/p' "$log" |
    sed 's/| PASS |/| ✅ |/; s/| FAIL |/| ❌ |/; s/| SKIP |/| ⏭️ |/'
  echo
  echo "</details>"
fi
