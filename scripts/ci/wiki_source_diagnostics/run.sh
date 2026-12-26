#!/usr/bin/env bash
# Controlled synthetic CI only; no production configuration or credentials.
set -euo pipefail
here="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
cd "$here/../../.."
[ "${GITHUB_ACTIONS:-}" = true ] && [ "${RUNNER_ENVIRONMENT:-}" = github-hosted ] || { echo 'GitHub-hosted synthetic CI required' >&2; exit 1; }
[[ "${WIKI_DIAG_EXPECTED_SHA:-}" =~ ^[0-9a-f]{40}$ ]] || { echo 'exact expected SHA required' >&2; exit 1; }
[ "$(git rev-parse HEAD)" = "$WIKI_DIAG_EXPECTED_SHA" ] || { echo 'checkout SHA mismatch' >&2; exit 1; }
[ "${PGHOST:-}" = 127.0.0.1 ] && [ "${PGUSER:-}" = postgres ] && [ "${PGDATABASE:-}" = wiki_source_diagnostics_test ] || { echo 'synthetic loopback database scope required' >&2; exit 1; }
[[ "${PGPORT:-}" =~ ^[0-9]{1,5}$ ]] && ((10#$PGPORT > 0 && 10#$PGPORT <= 65535)) || { echo 'invalid CI service port' >&2; exit 1; }
[[ "${PGPASSWORD:-}" =~ ^[0-9]+-[0-9]+-wiki-ci-only$ ]] || { echo 'synthetic CI credential format required' >&2; exit 1; }
: "${WIKI_DIAG_EVIDENCE_DIR:?runner temporary evidence directory required}"
case "$WIKI_DIAG_EVIDENCE_DIR" in "$RUNNER_TEMP"/*) ;; *) echo 'evidence must stay in runner temp' >&2; exit 1;; esac
mkdir -p "$WIKI_DIAG_EVIDENCE_DIR"
evidence="$WIKI_DIAG_EVIDENCE_DIR"
printf '::add-mask::%s\n' "$PGPASSWORD"
printf -v WIKI_DIAG_TEST_DSN 'postgres://%s:%s@%s:%s/%s?sslmode=disable' "$PGUSER" "$PGPASSWORD" "$PGHOST" "$PGPORT" "$PGDATABASE"
printf -v WIKI_DIAG_GUARD_NONTEST_DSN 'postgres://%s:%s@%s:%s/postgres?sslmode=disable' "$PGUSER" "$PGPASSWORD" "$PGHOST" "$PGPORT"
printf '::add-mask::%s\n' "$WIKI_DIAG_TEST_DSN" "$WIKI_DIAG_GUARD_NONTEST_DSN"
export WIKI_DIAG_TEST_DSN WIKI_DIAG_GUARD_NONTEST_DSN
unset WIKI_DIAG_POSTGRES_DSN
printf '%s\n' "$WIKI_DIAG_EXPECTED_SHA" > "$evidence/source-sha.txt"
cp "$here/required-regression-tests.json" "$evidence/required-regression-tests.json"
git diff --check
[ -z "$(git status --porcelain=v1 --untracked-files=all)" ] || { echo 'dirty checkout before gates' >&2; exit 1; }
go version > "$evidence/go-version.txt"
go build -p 1 -tags=sqlite_fts5 -o "$RUNNER_TEMP/wiki-source-diagnose" ./cmd/wiki-source-diagnose
go test -p 1 -tags=integration,sqlite_fts5 -c -o /dev/null ./internal/application/repository
run_no_skip() {
 local name="$1"; shift
 go test -p 1 -json "$@" | tee "$evidence/$name.jsonl"
 python3 -I "$here/check_go_json.py" pass "$evidence/$name.jsonl" "${packages[@]}"
}
guard_failure() {
 local name="$1" message="$2"; shift 2
 set +e
 "$@" > "$evidence/$name.jsonl" 2>&1
 local result=$?
 set -e
 [ "$result" -ne 0 ] || { echo 'negative guard unexpectedly passed' >&2; exit 1; }
 python3 -I "$here/check_go_json.py" guard "$evidence/$name.jsonl" "$message"
}
packages=(github.com/Tencent/WeKnora/internal/application/repository)
pg_args=(go test -p 1 -json -tags=integration,sqlite_fts5 ./internal/application/repository -run '^TestWikiSourceDiagnosticPostgres$' -count=1 -timeout=2m)
guard_failure pg-missing-optin 'isolated PostgreSQL test prerequisites absent or unsafe' env WIKI_DIAG_TEST_ALLOW_ISOLATED_PG=0 "${pg_args[@]}"
guard_failure pg-empty-dsn 'isolated PostgreSQL test prerequisites absent or unsafe' env WIKI_DIAG_TEST_ALLOW_ISOLATED_PG=1 WIKI_DIAG_TEST_DSN='' "${pg_args[@]}"
guard_failure pg-operator-dsn 'isolated PostgreSQL test prerequisites absent or unsafe' env WIKI_DIAG_TEST_ALLOW_ISOLATED_PG=1 WIKI_DIAG_POSTGRES_DSN="$WIKI_DIAG_TEST_DSN" "${pg_args[@]}"
guard_failure pg-nontest-name 'database must end in _test' env WIKI_DIAG_TEST_ALLOW_ISOLATED_PG=1 WIKI_DIAG_TEST_DSN="$WIKI_DIAG_GUARD_NONTEST_DSN" "${pg_args[@]}"
export WIKI_DIAG_TEST_ALLOW_ISOLATED_PG=1
run_no_skip pg-positive -tags=integration,sqlite_fts5 ./internal/application/repository -run '^TestWikiSourceDiagnosticPostgres$' -count=1 -timeout=2m
export SYNC_EXECUTION_POSTGRES_DSN="$WIKI_DIAG_TEST_DSN"
export REQUIRE_SYNC_EXECUTION_POSTGRES=1
packages=(github.com/Tencent/WeKnora/internal/application/repository github.com/Tencent/WeKnora/internal/application/service github.com/Tencent/WeKnora/cmd/wiki-source-diagnose)
run_no_skip diagnostics-race -tags=sqlite_fts5 -race ./internal/application/repository ./internal/application/service ./cmd/wiki-source-diagnose -run '^TestWiki(SourceDiagnostic|PhaseDiagnostic)' -count=1 -timeout=5m
pattern="$(python3 -I "$here/check_go_json.py" pattern)"
go test -p 1 -json -tags=sqlite_fts5 ./internal/application/service -run "$pattern" -count=1 -timeout=10m | tee "$evidence/original-wiki-regression.jsonl"
python3 -I "$here/check_go_json.py" regression "$evidence/original-wiki-regression.jsonl" github.com/Tencent/WeKnora/internal/application/service
go test -p 1 -tags=sqlite_fts5 ./internal/application/service -run '^$' -bench '^BenchmarkWikiPhaseDiagnostic' -benchmem -benchtime=1s -count=1 | tee "$evidence/benchmarks.log"
[ "$(grep -c '^BenchmarkWikiPhaseDiagnostic' "$evidence/benchmarks.log")" -eq 5 ] || { echo 'missing or unexpected OFF/ON benchmarks' >&2; exit 1; }
[ -z "$(git status --porcelain=v1 --untracked-files=all)" ] || { echo 'dirty checkout after gates' >&2; exit 1; }
printf 'all-gates-passed\n' > "$evidence/result.txt"
