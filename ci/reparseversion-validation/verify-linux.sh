#!/usr/bin/env bash
# Offline validation only; runner provisioning and publication require approval.
set -euo pipefail
: "${GO126:?Existing trusted absolute Go 1.26.x executable required}"
: "${EVIDENCE_DIR:?Existing empty absolute directory outside the checkout required}"
: "${SOURCE_LABEL:?Exact reviewed source commit required}"
: "${SOURCECHECK:?Absolute reviewed verify_ci.py path required}"
: "${SOURCE_MANIFEST:?Absolute reviewed payload manifest path required}"
: "${PYTHON_EXE:?Absolute trusted Python 3 executable required}"
for name in GO126 EVIDENCE_DIR SOURCECHECK SOURCE_MANIFEST PYTHON_EXE; do
  [[ ${!name} == /* ]] || { echo "$name must be absolute" >&2; exit 2; }
done
[[ $(uname -s) == Linux ]] || { echo 'Linux required' >&2; exit 2; }
export GOTOOLCHAIN=local GOPROXY=off GOWORK=off PYTHONDONTWRITEBYTECODE=1
# Source fixtures contain only approved plain files; provenance is checked
# against the pinned manifest without embedding original Git history.
export GOFLAGS=-buildvcs=false
"$GO126" version | grep -E '^go version go1\.26\.[0-9]+ linux/'
source_root=$(pwd -P)
# Reject untracked/ignored files, changed index/modules and unsafe evidence
# directories before writing anything or invoking a module build.
source_json=$("$PYTHON_EXE" "$SOURCECHECK" preflight --source "$source_root" \
  --label "$SOURCE_LABEL" --evidence "$EVIDENCE_DIR")
printf '%s\n' "$source_json" > "$EVIDENCE_DIR/source-proof.json"
[[ $("$GO126" env GOOS) == linux && $("$GO126" env CGO_ENABLED) == 1 ]] || {
  echo 'Native Linux race requires GOOS=linux and CGO_ENABLED=1' >&2; exit 2;
}
"$GO126" version > "$EVIDENCE_DIR/toolchain.txt"
"$GO126" env GOOS GOARCH CGO_ENABLED > "$EVIDENCE_DIR/go-platform.txt"
sha256sum "$GO126" "$SOURCECHECK" "$SOURCE_MANIFEST" > "$EVIDENCE_DIR/validator-toolchain.sha256"
printf '%s\n' "github_sha=${GITHUB_SHA:-local}" "run_id=${GITHUB_RUN_ID:-local}" \
  "run_attempt=${GITHUB_RUN_ATTEMPT:-local}" "runner_os=${RUNNER_OS:-unknown}" \
  "runner_arch=${RUNNER_ARCH:-unknown}" > "$EVIDENCE_DIR/runner-context.txt"
run_check() {
  local label=$1
  shift
  printf '%q ' "$@" >> "$EVIDENCE_DIR/commands.txt"
  printf '\n' >> "$EVIDENCE_DIR/commands.txt"
  set +e
  "$@" 2>&1 | tee "$EVIDENCE_DIR/$label.log"
  local -a statuses=( "${PIPESTATUS[@]}" )
  local status=${statuses[0]}
  if (( status == 0 && statuses[1] != 0 )); then status=${statuses[1]}; fi
  set -e
  printf '%s\n' "$status" > "$EVIDENCE_DIR/$label.exit"
  return "$status"
}
run_check race "$GO126" test -json -race -count=10 -shuffle=on ./internal/reparseversion
"$PYTHON_EXE" "$SOURCECHECK" audit --manifest "$SOURCE_MANIFEST" \
  --label "$SOURCE_LABEL" --log "$EVIDENCE_DIR/race.log" > "$EVIDENCE_DIR/named-audit.json"
run_check vet "$GO126" vet ./internal/reparseversion
run_check build "$GO126" build ./internal/reparseversion
"$PYTHON_EXE" "$SOURCECHECK" source --source "$source_root" \
  --label "$SOURCE_LABEL" > "$EVIDENCE_DIR/source-proof-after.json"
cmp "$EVIDENCE_DIR/source-proof.json" "$EVIDENCE_DIR/source-proof-after.json"
