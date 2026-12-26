#!/usr/bin/env bash
set -euo pipefail
case "${1:-native}" in
  native)
    readonly approved='docker.io/library/postgres:17@sha256:00bac32e99d4924150fa2a55aa5ae7ef0cea493b04f9484af55219ca20152a57'
    readonly short=postgres ;;
  extensions)
    readonly approved='docker.io/paradedb/paradedb:v0.22.2-pg17@sha256:cb2af8cbafea8c41cde450b7be845abfd74c014cb13e35e06677aad8aed0eba0'
    readonly short=paradedb/paradedb ;;
  *) exit 1 ;;
esac
[[ "${PRB_PG_IMAGE:-}" == "$approved" ]] || { echo 'Unapproved PG image' >&2; exit 1; }
docker pull --platform linux/amd64 "$approved"
# Docker may strip the default registry and library namespace in RepoDigests.
refs="$(docker image inspect --format '{{.Os}}/{{.Architecture}}{{println}}{{range .RepoDigests}}{{println .}}{{end}}' "$approved")"
[[ "${refs%%$'\n'*}" == linux/amd64 ]] || { echo 'Expected linux/amd64 PG image' >&2; exit 1; }
while IFS= read -r ref; do
  case "$ref" in
    "$short@${approved##*@}"|"${approved%:*@*}@${approved##*@}") exit 0 ;;
  esac
done <<< "$refs"
echo 'Pulled PG image does not match the approved digest' >&2
exit 1
