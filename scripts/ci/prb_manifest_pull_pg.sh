#!/usr/bin/env bash
set -euo pipefail
readonly approved='docker.io/library/postgres:17@sha256:00bac32e99d4924150fa2a55aa5ae7ef0cea493b04f9484af55219ca20152a57'
[[ "${PRB_PG_IMAGE:-}" == "$approved" ]] || { echo 'Unapproved PG image' >&2; exit 1; }
docker pull "$approved"
# Docker may strip the default registry and library namespace in RepoDigests.
refs="$(docker image inspect --format '{{range .RepoDigests}}{{println .}}{{end}}' "$approved")"
while IFS= read -r ref; do
  case "$ref" in
    "postgres@${approved##*@}"|"docker.io/library/postgres@${approved##*@}") exit 0 ;;
  esac
done <<< "$refs"
echo 'Pulled PG image does not match the approved digest' >&2
exit 1
