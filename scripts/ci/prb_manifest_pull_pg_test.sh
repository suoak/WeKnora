#!/usr/bin/env bash
# Offline only. Refuse to run the helper unless the child inherited the stub.
set -euo pipefail
approved='docker.io/library/postgres:17@sha256:00bac32e99d4924150fa2a55aa5ae7ef0cea493b04f9484af55219ca20152a57'
export calls
calls="$(mktemp)"
trap 'rm -f "$calls"' EXIT
docker() {
  printf '%s %s\n' "$1" "${!#}" >> "$calls"
  case "$1" in
    pull) return "$pull_rc" ;;
    image) printf '%s\n' "$repo_digest"; return "$inspect_rc" ;;
    *) return 99 ;;
  esac
}
export -f docker
check() {
  local expected="$1" status=0
  : > "$calls"
  PRB_PG_IMAGE="$2" pull_rc="$3" inspect_rc="$4" repo_digest="$5" \
    bash -c '[[ "$(type -t docker)" == function ]] || exit 99; source scripts/ci/prb_manifest_pull_pg.sh' 2>/dev/null || status=$?
  [[ "$status" == "$expected" && "$(cat "$calls")" == "$6" ]]
}
for invalid in '' postgres:17 docker.io/library/postgres:17 "${approved%?}0" "${approved/:17/:latest}" "paradedb/paradedb@${approved##*@}" "$approved "; do
  check 1 "$invalid" 0 0 '' ''
done
both="$(printf 'pull %s\nimage %s' "$approved" "$approved")"
check 7 "$approved" 7 0 '' "pull $approved"
check 8 "$approved" 0 8 '' "$both"
check 1 "$approved" 0 0 'postgres@sha256:wrong' "$both"
check 1 "$approved" 0 0 "other@${approved##*@}" "$both"
check 0 "$approved" 0 0 "postgres@${approved##*@}" "$both"
check 0 "$approved" 0 0 "docker.io/library/postgres@${approved##*@}" "$both"
grep -Fq 'bash scripts/ci/prb_manifest_pull_pg.sh' scripts/ci/prb_manifest_run.sh
grep -Fq 'docker run --pull=never -d --name "$pg_name"' scripts/ci/prb_manifest_run.sh
echo 'PG image offline checks passed'
