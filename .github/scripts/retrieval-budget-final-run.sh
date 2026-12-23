#!/usr/bin/env bash
set -u
name="$1"
shift
mkdir -p retrieval-budget-evidence
set +e
"$@" > "retrieval-budget-evidence/$name.log" 2>&1
code=$?
printf '%s\n' "$code" > "retrieval-budget-evidence/$name.exit"
cat "retrieval-budget-evidence/$name.log"
printf 'gate_exit[%s]=%s\n' "$name" "$code"
exit "$code"
