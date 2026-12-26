#!/usr/bin/env bash
# Qualification only; never called by application startup. No push or deployment.
set -euo pipefail
umask 077
[[ "${SOURCE_SHA:-}" =~ ^[0-9a-f]{40}$ ]]
test "$(git rev-parse HEAD)" = "$SOURCE_SHA"
test -z "$(git status --porcelain --untracked-files=no)"
recipe=docker/Dockerfile.app.knowhub-release
echo '5f8ec2998cb89ae6d8b6b5f9960fbd9153269ac73c55eb741d8e8edd142cedf4  docker/Dockerfile.app.knowhub-release' | sha256sum -c --strict
bash scripts/ci/prb_manifest_pull_pg.sh
work="$(mktemp -d "${RUNNER_TEMP:?}/prb-manifest.XXXXXXXX")"
pg_name="prb-pg-${GITHUB_RUN_ID:?}-${GITHUB_RUN_ATTEMPT:?}"
test_image="prb-manifest:${GITHUB_RUN_ID}-${GITHUB_RUN_ATTEMPT}"
cleanup() {
  docker rm -fv "$pg_name" >/dev/null 2>&1 || true
  docker image rm "$test_image" >/dev/null 2>&1 || true
  rm -rf -- "$work"
}
trap cleanup EXIT
mkdir -p prb-evidence
git rev-parse HEAD > prb-evidence/source-sha.txt
git rev-parse 'HEAD^{tree}' > prb-evidence/source-tree.txt
git rev-parse HEAD^ > prb-evidence/source-parent.txt
sha256sum "$recipe" > prb-evidence/native-recipe.sha256
printf '%s\n' "$PRB_PG_IMAGE" > prb-evidence/pg-image.txt

# Passwords never appear in command arguments, GITHUB_ENV, logs or artifacts.
admin_password="$(openssl rand -hex 24)"
printf '::add-mask::%s\n' "$admin_password"
fixture_password="$(openssl rand -hex 24)"
printf '::add-mask::%s\n' "$fixture_password"
db_name="prb_${GITHUB_RUN_ID}_${GITHUB_RUN_ATTEMPT}_test"
[[ "$db_name" =~ ^prb_[0-9]+_[0-9]+_test$ ]]
printf 'POSTGRES_USER=prb_bootstrap\nPOSTGRES_PASSWORD=%s\nPOSTGRES_DB=%s\n' "$admin_password" "$db_name" > "$work/pg.env"
docker run --pull=never -d --name "$pg_name" --env-file "$work/pg.env" --shm-size=256m \
  --cpus=2 --memory=2g -p 127.0.0.1::5432 "$PRB_PG_IMAGE" > /dev/null
ready=false
for ((attempt=0; attempt<30; attempt++)); do
  if docker exec "$pg_name" pg_isready -h 127.0.0.1 -U prb_bootstrap -d "$db_name" >/dev/null 2>&1; then ready=true; break; fi
  sleep 1
done
test "$ready" = true
printf "CREATE ROLE prb_fixture LOGIN PASSWORD '%s' NOSUPERUSER NOCREATEDB NOCREATEROLE;\nGRANT CONNECT, CREATE ON DATABASE %s TO prb_fixture;\nGRANT USAGE ON SCHEMA public TO prb_fixture;\n" "$fixture_password" "$db_name" > "$work/bootstrap.sql"
docker exec -i "$pg_name" psql -v ON_ERROR_STOP=1 -U prb_bootstrap -d "$db_name" < "$work/bootstrap.sql" > /dev/null
port="$(docker port "$pg_name" 5432/tcp)"
[[ "$port" =~ ^127\.0\.0\.1:([0-9]+)$ ]]
dsn="postgres://prb_fixture:${fixture_password}@127.0.0.1:${BASH_REMATCH[1]}/${db_name}?sslmode=disable&connect_timeout=5"
printf '::add-mask::%s\n' "$dsn"
printf 'PRB_MANIFEST_TEST_POSTGRES_DSN=%s\n' "$dsn" > "$work/test.env"
unset dsn admin_password fixture_password

# Same source/native contract as the existing release builder; test-only stage.
cat "$recipe" > "$work/Dockerfile"
cat >> "$work/Dockerfile" <<'DOCKERFILE'

FROM builder AS prb-manifest-validation
COPY --from=builder /app/yanyiwu/ /go/pkg/mod/github.com/yanyiwu/
RUN mkdir /prb-tests && \
    CGO_ENABLED=1 go test -buildvcs=false -p 2 -race -tags anydoc,sqlite_fts5,prb_manifest_postgres -c -o /prb-tests/access ./internal/application/access && \
    CGO_ENABLED=1 go test -buildvcs=false -p 2 -race -tags anydoc,sqlite_fts5,prb_manifest_postgres -c -o /prb-tests/repository ./internal/application/repository && \
    CGO_ENABLED=1 go test -buildvcs=false -p 2 -race -tags anydoc,sqlite_fts5,prb_manifest_postgres -c -o /prb-tests/postgres ./internal/application/repository/retriever/postgres && \
    CGO_ENABLED=1 go test -buildvcs=false -p 2 -race -tags anydoc,sqlite_fts5,prb_manifest_postgres -c -o /prb-tests/service ./internal/application/service && \
    CGO_ENABLED=1 go test -buildvcs=false -p 2 -race -tags anydoc,sqlite_fts5,prb_manifest_postgres -c -o /prb-tests/router ./internal/router && \
    CGO_ENABLED=1 go test -buildvcs=false -p 2 -race -tags anydoc,sqlite_fts5,prb_manifest_postgres -c -o /prb-tests/config ./internal/config && \
    CGO_ENABLED=1 go test -buildvcs=false -p 2 -race -tags anydoc,sqlite_fts5,prb_manifest_postgres -c -o /prb-tests/types ./internal/types && \
    CGO_ENABLED=1 go test -buildvcs=false -p 2 -race -tags anydoc,sqlite_fts5,prb_manifest_postgres -c -o /prb-tests/guard ./internal/testutil/prbmanifest
RUN sha256sum /prb-tests/* > /prb-tests/SHA256SUMS && useradd -m -u 10001 prbtest
ENV HOME=/home/prbtest
USER prbtest
DOCKERFILE
docker build --platform linux/amd64 --target prb-manifest-validation -f "$work/Dockerfile" -t "$test_image" . > "$work/build.log" 2>&1
docker run --rm "$test_image" cat /prb-tests/SHA256SUMS > prb-evidence/test-binaries.sha256
docker image inspect --format '{{.Id}}' "$test_image" > prb-evidence/test-image.txt
failed=0
run_suite() {
  local suite=$1 binary=$2 pattern=$3
  local -a mounts=()
  # .dockerignore excludes .github. The contract test reads this exact file.
  if [[ "$binary" == guard ]]; then
    mounts+=(--mount "type=bind,src=$PWD/.github/workflows/prb-manifest-isolated.yml,dst=/app/.github/workflows/prb-manifest-isolated.yml,readonly")
  fi
  if ! docker run --rm --network host --cpus=2 --memory=2g "${mounts[@]}" --env-file "$work/test.env" "$test_image" \
    go tool test2json -t -p "$suite" "/prb-tests/$binary" -test.v -test.count=1 -test.timeout=10m -test.run "$pattern" > "$work/$suite.jsonl" 2> "$work/$suite.stderr"; then failed=1; fi
}
# Native PG17 and offline checks must produce evidence even without extensions.
run_suite repository repository '^TestPortalManifest|^TestPRBManifestPostgres(ResourceContract|BoundaryDifferential|PagingAndMatches|IntegrityAndOrdinaryNegatives|FreshFinalCommitBarrier)$'
run_suite router_native router '^TestPRBManifestPostgresNativeHTTPAndRace$'
for suite in access postgres service config types guard; do
  run_suite "$suite" "$suite" 'TestPortalManifest|TestPRBManifest|TestPersonalMCPManifest'
done
# A failed bootstrap leaves both mandatory extension streams missing. Always
# collect the native evidence below, but never report a native-only success.
if docker exec -i "$pg_name" psql -X -v ON_ERROR_STOP=1 -U prb_bootstrap -d "$db_name" > "$work/extensions.log" 2>&1 <<'SQL'
CREATE EXTENSION IF NOT EXISTS vector;
CREATE EXTENSION IF NOT EXISTS pg_search;
GRANT USAGE ON SCHEMA paradedb TO prb_fixture;
SQL
then
  echo READY > prb-evidence/extension-bootstrap.txt
  run_suite repository_extensions repository '^TestPRBManifestPostgresOrdinaryPreTopK$'
  run_suite router router '^TestPRBManifestPostgresAuthenticatedHTTPAndRace$'
else
  echo FAILED > prb-evidence/extension-bootstrap.txt
  echo 'Required PG17 vector and pg_search bootstrap failed. Full qualification failed.' >&2
  failed=1
fi
# Drop ALL arbitrary test Output before publishing; only source/test/action/time
# fields are allowed. Even failing connection errors cannot expose a DSN.
python3 scripts/ci/prb_manifest_evidence.py "$SOURCE_SHA" "$work" prb-evidence || failed=1
test "$failed" = 0
