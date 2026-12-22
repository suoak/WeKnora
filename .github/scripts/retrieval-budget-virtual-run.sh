#!/usr/bin/env bash
set -u
name="$1"
shift
mkdir -p .virtual-budget-evidence
set +e
"$@" > ".virtual-budget-evidence/$name.log" 2>&1
code=$?
printf '%s\n' "$code" > ".virtual-budget-evidence/$name.exit"
cat ".virtual-budget-evidence/$name.log"
exit "$code"
